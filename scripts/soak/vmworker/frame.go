// Package main implements the BSVS0001 framed vsock transport: preface,
// DATA/FIN/ACK/CLOSE/CLOSE_ACK/ABORT frames, bounded control queue, and
// typed endpoint-abort classification.
// input: TCP stream + raw duplex transport (vsock or pipe).
// output: BSVS0001 framed relay, DONE/PROTOCOL_ERROR/STREAM_ABORT markers.
// pos: transport core for vsock-bridge guest/host framed relay.
// note: keep protocol failures distinct and synchronize module README.md.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	frameData     = 1
	frameFin      = 2
	frameAck      = 3
	frameClose    = 4
	frameCloseAck = 5
	frameAbort    = 6
	frameMaxData  = 65536
	frameHeader   = 5
)

const wirePreface = "BSVS0001"

var errPhysicalEOF = errors.New("physical eof")

// endpointAbortError marks an unsuccessful TCP-endpoint abort (read, write
// or half-close failure): a real transport event, never a malformed-frame
// or protocol failure. It prints with a fixed "endpoint:" prefix so the
// supervisor can classify STREAM_ABORT separately from PROTOCOL_ERROR.
type endpointAbortError struct{ cause error }

func (e *endpointAbortError) Error() string { return "endpoint: " + e.cause.Error() }
func (e *endpointAbortError) Unwrap() error { return e.cause }

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return errors.New("writer made no progress")
		}
		b = b[n:]
	}
	return nil
}

// readFull fills b exactly. It returns io.EOF when zero bytes were read,
// io.ErrUnexpectedEOF on a partial read, and never swallows real errors.
func readFull(r io.Reader, b []byte) error {
	got := 0
	for got < len(b) {
		n, err := r.Read(b[got:])
		got += n
		if err != nil {
			if err == io.EOF {
				if got == len(b) {
					return nil
				}
				if got == 0 {
					return io.EOF
				}
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if n == 0 {
			return errors.New("reader made no progress")
		}
	}
	return nil
}

// readFrame returns one complete frame, errPhysicalEOF only at a frame
// boundary. Every malformed/overlong/truncated shape is an error.
func readFrame(r io.Reader) (byte, []byte, error) {
	var head [frameHeader]byte
	n, err := r.Read(head[:1])
	if err != nil {
		if err == io.EOF && n == 0 {
			return 0, nil, errPhysicalEOF
		}
		return 0, nil, fmt.Errorf("frame header: %w", err)
	}
	if err := readFull(r, head[1:]); err != nil {
		return 0, nil, fmt.Errorf("truncated frame header: %w", err)
	}
	typ := head[0]
	length := binary.BigEndian.Uint32(head[1:])
	switch typ {
	case frameData:
		if length < 1 || length > frameMaxData {
			return 0, nil, fmt.Errorf("illegal DATA length %d", length)
		}
	case frameFin, frameAck, frameClose, frameCloseAck, frameAbort:
		if length != 0 {
			return 0, nil, fmt.Errorf("control frame %d carries payload", typ)
		}
		return typ, nil, nil
	default:
		return 0, nil, fmt.Errorf("unknown frame type %d", typ)
	}
	payload := make([]byte, length)
	if err := readFull(r, payload); err != nil {
		return 0, nil, fmt.Errorf("truncated DATA payload: %w", err)
	}
	return typ, payload, nil
}

type framedState struct {
	mu                                        sync.Mutex
	localFin, localAck, remoteFin, remoteAck  bool
	closeSent, closeAckReceived, closeAckSent bool
	failed                                    error
	endAbort                                  *endpointAbortError
	abortSig, abortDone                       chan struct{}
	abortOnce                                 sync.Once
	closing                                   bool
}

// beginEndpointAbort records the first local endpoint failure, queues one
// ABORT frame on the existing control queue, and starts a bounded 2s timer
// that closes both owned endpoints if the peer never finishes the pair.
// A queue/write failure is a protocol error and wins via onError->fail;
// a recorded protocol failure keeps priority over endpoint state. The raw
// read loop stays alive so the peer can read ABORT and close. Calls after
// cleanup starts are ignored so a close-woken reader cannot spawn aborts.
func (s *framedState) beginEndpointAbort(enqueueAbort func() error, raw io.ReadWriteCloser, tcp stream, cause error) {
	s.abortOnce.Do(func() {
		s.mu.Lock()
		if s.failed != nil || s.closing {
			s.mu.Unlock()
			return
		}
		s.endAbort = &endpointAbortError{cause: cause}
		s.abortSig = make(chan struct{})
		s.abortDone = make(chan struct{})
		sig, done := s.abortSig, s.abortDone
		s.mu.Unlock()
		_ = enqueueAbort()
		go func() {
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case <-t.C:
				raw.Close()
				tcp.Close()
			case <-sig:
			}
			close(done)
		}()
	})
}

func (s *framedState) endpointAbort() *endpointAbortError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endAbort
}

func (s *framedState) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

func (s *framedState) allFourLocked() bool {
	return s.localFin && s.localAck && s.remoteFin && s.remoteAck
}

func (s *framedState) fail(err error) {
	s.mu.Lock()
	if s.failed == nil {
		s.failed = err
	}
	s.mu.Unlock()
}

func (s *framedState) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// outQueue is a bounded FIFO of complete control frames drained by one
// writer goroutine. The receive loop enqueues rather than blocking on a
// synchronous duplex transport; every dequeued frame is written atomically
// under the caller's write mutex. Overflow, enqueue after finish, and
// writer errors fail and cancel the owned pair via onError.
type outQueue struct {
	wake    chan struct{}
	done    chan error
	onError func(error)
	mu      sync.Mutex
	items   [][]byte
	closed  bool
}

func newOutQueue(write func([]byte) error, onError func(error)) *outQueue {
	q := &outQueue{wake: make(chan struct{}, 1), done: make(chan error, 1), onError: onError}
	go func() {
		for {
			q.mu.Lock()
			for len(q.items) == 0 && !q.closed {
				q.mu.Unlock()
				<-q.wake
				q.mu.Lock()
			}
			if len(q.items) == 0 {
				q.mu.Unlock()
				q.done <- nil
				return
			}
			b := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			if err := write(b); err != nil {
				q.onError(err)
				q.done <- err
				return
			}
		}
	}()
	return q
}

// enqueue appends a complete frame. It never blocks; overflow or a closed
// queue is an immediate error that also cancels the pair.
func (q *outQueue) enqueue(frame []byte) error {
	q.mu.Lock()
	full := q.closed || len(q.items) >= 8
	if !full {
		q.items = append(q.items, frame)
	}
	q.mu.Unlock()
	if full {
		err := errors.New("control queue closed or overflow")
		q.onError(err)
		return err
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// finish closes the queue and waits for the writer to drain or fail.
// A stuck write must already have been unblocked by the caller closing
// the raw transport; the writer's terminal error is returned so a
// read-loop success can never mask a failed control write.
func (q *outQueue) finish() error {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return <-q.done
}

// relayFramed bridges a TCP stream to a raw duplex transport using the
// BSVS0001 protocol. Physical half-close is never used; close is a logical
// CLOSE/CLOSE_ACK handshake followed by a guest-initiated full close.
// guest is the fixed production role; host exists for portable tests.
func relayFramed(tcp stream, raw io.ReadWriteCloser, guest bool) error {
	role := "host"
	if guest {
		role = "guest"
	}
	if err := framedExchange(tcp, raw, guest); err != nil {
		reason := err.Error()
		if len(reason) > 120 {
			reason = reason[:120]
		}
		var ea *endpointAbortError
		if errors.As(err, &ea) {
			fmt.Fprintf(os.Stderr, "SOAK_BRIDGE_STREAM_ABORT role=%s %s\n", role, reason)
		} else {
			fmt.Fprintf(os.Stderr, "SOAK_BRIDGE_PROTOCOL_ERROR role=%s %s\n", role, reason)
		}
		return err
	}
	fmt.Printf("SOAK_BRIDGE_PROTOCOL_DONE role=%s\n", role)
	return nil
}

func framedExchange(tcp stream, raw io.ReadWriteCloser, guest bool) (retErr error) {
	st := &framedState{}
	var writeMu sync.Mutex
	var wg sync.WaitGroup
	var dirAResult error
	dirAStarted := false
	dirADone := make(chan struct{})
	var prefaceErr error
	prefaceDone := make(chan struct{})
	var q *outQueue
	makeFrame := func(typ byte, payload []byte) []byte {
		buf := make([]byte, frameHeader+len(payload))
		buf[0] = typ
		binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
		copy(buf[frameHeader:], payload)
		return buf
	}
	writeFrame := func(typ byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFull(raw, makeFrame(typ, payload))
	}
	// Cleanup is installed before any worker starts: it cancels both owned
	// endpoints so blocked workers unblock, then joins every started worker
	// and the control queue before owned fd numbers may be reused.
	defer func() {
		// Mark cleanup in progress BEFORE closing endpoints so a TCP read
		// woken by our own close cannot spawn a fresh endpoint abort.
		st.mu.Lock()
		st.closing = true
		st.mu.Unlock()
		raw.Close()
		tcp.Close()
		wg.Wait()
		if dirAStarted {
			<-dirADone
		}
		st.mu.Lock()
		sig, done := st.abortSig, st.abortDone
		st.mu.Unlock()
		if sig != nil {
			close(sig)
		}
		if done != nil {
			<-done
		}
		if q != nil {
			// A failed control write is a protocol failure; it beats
			// both a nil return and a typed endpoint result.
			if err := q.finish(); err != nil {
				var ea *endpointAbortError
				if retErr == nil || errors.As(retErr, &ea) {
					retErr = err
				}
			}
		}
		if f := st.failure(); f != nil {
			var ea *endpointAbortError
			if retErr == nil || errors.As(retErr, &ea) {
				retErr = f
			}
		}
	}()

	// Preface: write ours concurrently with reading theirs so an unbuffered
	// duplex transport cannot deadlock. A preface write error cancels both
	// endpoints immediately so the reader unblocks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(prefaceDone)
		if err := writeFull(raw, []byte(wirePreface)); err != nil {
			prefaceErr = err
			raw.Close()
			tcp.Close()
		}
	}()
	theirs := make([]byte, len(wirePreface))
	if err := readFull(raw, theirs); err != nil || string(theirs) != wirePreface {
		if err == nil {
			err = errors.New("bad preface")
		}
		return fmt.Errorf("preface: %w", err)
	}
	<-prefaceDone
	if prefaceErr != nil {
		return fmt.Errorf("preface write: %w", prefaceErr)
	}

	// The control queue starts only after a successful preface exchange.
	q = newOutQueue(func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFull(raw, b)
	}, func(err error) {
		st.fail(err)
		raw.Close()
		tcp.Close()
	})
	enqueue := func(typ byte) error { return q.enqueue(makeFrame(typ, nil)) }
	abort := func() { _ = q.enqueue(makeFrame(frameAbort, nil)) }

	// dirA: TCP read side -> DATA frames; TCP EOF -> FIN (never SHUT_WR).
	dirAStarted = true
	go func() {
		defer close(dirADone)
		buf := make([]byte, frameMaxData)
		for {
			n, err := tcp.Read(buf)
			if st.isClosing() {
				return
			}
			if n > 0 {
				if werr := writeFrame(frameData, buf[:n]); werr != nil {
					st.fail(werr)
					raw.Close()
					dirAResult = werr
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					st.mu.Lock()
					st.localFin = true
					st.mu.Unlock()
					if werr := writeFrame(frameFin, nil); werr != nil {
						st.fail(werr)
						raw.Close()
						dirAResult = werr
						return
					}
					return
				}
				st.beginEndpointAbort(func() error { return enqueue(frameAbort) }, raw, tcp, err)
				dirAResult = err
				return
			}
		}
	}()

	for {
		if ferr := st.failure(); ferr != nil {
			return ferr
		}
		typ, payload, rerr := readFrame(raw)
		if rerr != nil {
			if ferr := st.failure(); ferr != nil {
				return ferr
			}
			if errors.Is(rerr, errPhysicalEOF) && !guest {
				st.mu.Lock()
				ok := st.closeAckSent
				st.mu.Unlock()
				if ok {
					if dirAStarted {
						<-dirADone
					}
					if dirAResult != nil {
						return dirAResult
					}
					return nil
				}
			}
			st.mu.Lock()
			ea := st.endAbort
			st.mu.Unlock()
			if ea != nil && (errors.Is(rerr, errPhysicalEOF) ||
				errors.Is(rerr, io.ErrClosedPipe) || errors.Is(rerr, net.ErrClosed) ||
				errors.Is(rerr, os.ErrClosed)) {
				return ea
			}
			abort()
			return fmt.Errorf("physical read: %w", rerr)
		}
		st.mu.Lock()
		if st.closeAckSent {
			// After host CLOSE_ACK only physical EOF is legal; any frame,
			// including a repeated CLOSE, is a protocol violation.
			st.mu.Unlock()
			abort()
			return errors.New("frame after CLOSE_ACK")
		}
		st.mu.Unlock()
		if typ == frameAbort {
			return &endpointAbortError{cause: errors.New("peer aborted")}
		}
		if st.endpointAbort() != nil &&
			(typ == frameData || typ == frameFin || typ == frameAck ||
				typ == frameClose || typ == frameCloseAck) {
			// Local endpoint is broken: consume and discard in-flight
			// ordinary frames rather than writing to the dead TCP end.
			// Unknown/malformed types are still fatal below.
			continue
		}
		switch typ {
		case frameData:
			st.mu.Lock()
			bad := st.remoteFin
			st.mu.Unlock()
			if bad {
				abort()
				return errors.New("DATA after FIN")
			}
			if err := writeFull(tcp, payload); err != nil {
				st.beginEndpointAbort(func() error { return enqueue(frameAbort) }, raw, tcp, err)
				continue
			}
		case frameFin:
			st.mu.Lock()
			if st.remoteFin {
				st.mu.Unlock()
				abort()
				return errors.New("duplicate FIN")
			}
			st.remoteFin = true
			st.mu.Unlock()
			if err := tcp.CloseWrite(); err != nil {
				st.beginEndpointAbort(func() error { return enqueue(frameAbort) }, raw, tcp, err)
				continue
			}
			st.mu.Lock()
			st.remoteAck = true
			st.mu.Unlock()
			if err := enqueue(frameAck); err != nil {
				return err
			}
		case frameAck:
			st.mu.Lock()
			if !st.localFin || st.localAck {
				st.mu.Unlock()
				abort()
				return errors.New("unsolicited or duplicate ACK")
			}
			st.localAck = true
			st.mu.Unlock()
		case frameClose:
			st.mu.Lock()
			if guest {
				st.mu.Unlock()
				abort()
				return errors.New("CLOSE received by guest role")
			}
			if !st.allFourLocked() {
				st.mu.Unlock()
				abort()
				return errors.New("CLOSE before all FIN/ACK conditions")
			}
			st.closeAckSent = true
			st.mu.Unlock()
			if err := enqueue(frameCloseAck); err != nil {
				return err
			}
		case frameCloseAck:
			st.mu.Lock()
			if !guest || !st.closeSent || st.closeAckReceived {
				st.mu.Unlock()
				abort()
				return errors.New("unsolicited or duplicate CLOSE_ACK")
			}
			st.closeAckReceived = true
			st.mu.Unlock()
			if dirAStarted {
				<-dirADone
			}
			if dirAResult != nil {
				return dirAResult
			}
			return nil
		default:
			abort()
			return fmt.Errorf("unknown frame type %d", typ)
		}
		st.mu.Lock()
		sendClose := guest && !st.closeSent && st.allFourLocked()
		if sendClose {
			st.closeSent = true
		}
		st.mu.Unlock()
		if sendClose {
			if err := enqueue(frameClose); err != nil {
				return err
			}
		}
	}
}
