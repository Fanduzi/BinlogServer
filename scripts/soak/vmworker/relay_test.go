// Package main tests the framed transport's byte and lifecycle contracts.
// input: TCP pairs, net.Pipe raw transports, fake/malformed peers.
// output: assertions on framed relay success, protocol and endpoint errors.
// pos: portable -race tests for relay.go/frame.go transport behavior.
// note: endpoint-abort cases require real RST behavior, never loosened.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	type result struct {
		conn *net.TCPConn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		conn, err := ln.AcceptTCP()
		accepted <- result{conn, err}
	}()
	client, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	server := <-accepted
	if server.err != nil {
		t.Fatalf("accept: %v", server.err)
	}
	return client, server.conn
}

func reversed(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[len(b)-1-i] = c
	}
	return out
}

// fragRW limits every Read/Write to n bytes to exercise partial
// headers and payloads on an unbuffered transport.
type fragRW struct {
	io.ReadWriteCloser
	n int
}

func (f fragRW) Read(p []byte) (int, error) {
	if len(p) > f.n {
		p = p[:f.n]
	}
	return f.ReadWriteCloser.Read(p)
}

func (f fragRW) Write(p []byte) (int, error) {
	if len(p) > f.n {
		p = p[:f.n]
	}
	return f.ReadWriteCloser.Write(p)
}

// exchange runs one framed guest/host pair and verifies a 256KiB
// all-byte request plus reversed response with TCP half-closes.
// net.Pipe offers no physical half-close API by construction.
func exchange(t *testing.T, rawG, rawH io.ReadWriteCloser) {
	t.Helper()
	appClient, guestTCP := tcpPair(t)
	hostTCP, echo := tcpPair(t)
	done := make(chan error, 2)
	go func() { done <- relayFramed(guestTCP, rawG, true) }()
	go func() { done <- relayFramed(hostTCP, rawH, false) }()

	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i)
	}
	go func() {
		appClient.Write(payload)
		appClient.CloseWrite()
	}()
	go func() {
		body, _ := io.ReadAll(echo)
		echo.Write(reversed(body))
		echo.CloseWrite()
	}()
	got, err := io.ReadAll(appClient)
	if err != nil {
		t.Fatalf("app read: %v", err)
	}
	if !bytes.Equal(got, reversed(payload)) {
		t.Fatalf("response mismatch: %d bytes", len(got))
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("relay: %v", err)
		}
	}
}

// Regression 1: exact 256KiB both ways, both roles nil, unbuffered raw.
func TestFramedRoundTrip256KiB(t *testing.T) {
	rawG, rawH := net.Pipe()
	exchange(t, rawG, rawH)
}

// Regression 2: same exchange with maximally fragmented raw I/O.
func TestFramedFragmentedIO(t *testing.T) {
	rawG, rawH := net.Pipe()
	exchange(t, fragRW{rawG, 7}, fragRW{rawH, 7})
}

// Regression 3: simultaneous payload+FIN in both directions.
func TestFramedSimultaneousBothDirections(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	hostTCP, echo := tcpPair(t)
	rawG, rawH := net.Pipe()
	done := make(chan error, 2)
	go func() { done <- relayFramed(guestTCP, rawG, true) }()
	go func() { done <- relayFramed(hostTCP, rawH, false) }()

	pA := bytes.Repeat([]byte("guest-payload-"), 3000)
	pB := bytes.Repeat([]byte("host-payload-"), 2500)
	go func() { appClient.Write(pA); appClient.CloseWrite() }()
	go func() { echo.Write(pB); echo.CloseWrite() }()
	gotB, err := io.ReadAll(appClient)
	if err != nil || !bytes.Equal(gotB, pB) {
		t.Fatalf("app side got %d bytes err=%v", len(gotB), err)
	}
	gotA, err := io.ReadAll(echo)
	if err != nil || !bytes.Equal(gotA, pA) {
		t.Fatalf("echo side got %d bytes err=%v", len(gotA), err)
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("relay: %v", err)
		}
	}
}

func frameHeaderBytes(typ byte, length uint32) []byte {
	h := make([]byte, 5)
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], length)
	return h
}

// Regression 4: malformed input never produces success.
func TestFramedRejectsMalformed(t *testing.T) {
	preface := []byte("BSVS0001")
	cases := []struct {
		name   string
		script func(rw io.ReadWriteCloser)
	}{
		{"invalid preface", func(rw io.ReadWriteCloser) {
			rw.Write([]byte("GARBAGE!"))
		}},
		{"oversized DATA", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(1, 70000))
		}},
		{"zero DATA", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(1, 0))
		}},
		{"control with payload", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(2, 4))
			rw.Write([]byte("junk"))
		}},
		{"duplicate FIN", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(2, 0))
			rw.Write(frameHeaderBytes(2, 0))
		}},
		{"unsolicited ACK", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(3, 0))
		}},
		{"truncated payload", func(rw io.ReadWriteCloser) {
			rw.Write(preface)
			io.ReadFull(rw, make([]byte, len(preface)))
			rw.Write(frameHeaderBytes(1, 100))
			rw.Write([]byte("0123456789"))
			rw.Close()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appClient, guestTCP := tcpPair(t)
			defer appClient.Close()
			rawG, rawH := net.Pipe()
			done := make(chan error, 1)
			go func() { done <- relayFramed(guestTCP, rawG, true) }()
			go tc.script(rawH)
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("malformed input succeeded")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("relay hung on malformed input")
			}
			guestTCP.Close()
			rawH.Close()
		})
	}
}

// Regression 5: cancel an idle relay and a dial-in-progress; both owned
// directions and the registry wait finish promptly.
func TestCancelIdleRelay(t *testing.T) {
	reg := newRegistry(4)
	appClient, guestTCP := tcpPair(t)
	defer appClient.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pw.Close()

	reg.wg.Add(1)
	go reg.handleStream(guestTCP, func() (stream, error) {
		return &fdStream{file: pr}, nil
	}, false)
	time.Sleep(100 * time.Millisecond)

	reg.shutdownAll()
	waitDone := make(chan struct{})
	go func() {
		reg.wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel of idle relay did not finish within 2s")
	}
}

// Regression 5b: cancel while a target dial is still pending must close
// the accepted client and let registry wait complete promptly.
func TestCancelDialInProgress(t *testing.T) {
	reg := newRegistry(4)
	client, server := tcpPair(t)
	defer client.Close()

	reg.wg.Add(1)
	dialEntered := make(chan struct{})
	go func() {
		reg.handleStream(server, func() (stream, error) {
			close(dialEntered)
			<-reg.ctx.Done()
			return nil, reg.ctx.Err()
		}, false)
	}()
	<-dialEntered
	reg.shutdownAll()

	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
	waitDone := make(chan struct{})
	go func() {
		reg.wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("registry wait did not complete within 2s")
	}
}

// Regression 5c: the signal path reaches shutdown and registered
// listeners really close (net.ErrClosed, not a timeout).
func TestWatchSignalsClosesListeners(t *testing.T) {
	reg := newRegistry(4)
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	reg.addListener(ln)

	fired := make(chan struct{}, 1)
	watchSignals(func() {}, func() {
		reg.shutdownAll()
		fired <- struct{}{}
	})
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("kill: %v", err)
	}
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("signal handler did not run")
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed, got %v", err)
	}
}

// Regression 6: a refused target closes only the affected stream.
func TestRefusedTargetClosesStream(t *testing.T) {
	client, server := tcpPair(t)
	reg := newRegistry(4)
	done := make(chan struct{})
	reg.wg.Add(1)
	go func() {
		reg.handleStream(server, func() (stream, error) {
			return nil, errors.New("connection refused")
		}, false)
		close(done)
	}()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected EOF/error on refused target")
	}
	<-done
}

// Regression 6b: capacity stays bounded.
func TestCapacityBounded(t *testing.T) {
	reg := newRegistry(2)
	if !reg.reserve() || !reg.reserve() {
		t.Fatal("first two reserves failed")
	}
	if reg.reserve() {
		t.Fatal("third reserve succeeded beyond capacity")
	}
}

// peerPreface performs the remote side of the preface exchange.
func peerPreface(rw io.ReadWriteCloser) error {
	if _, err := rw.Write([]byte("BSVS0001")); err != nil {
		return err
	}
	return readFull(rw, make([]byte, 8))
}

func peerReadType(r io.Reader) (byte, error) {
	head := make([]byte, 5)
	if err := readFull(r, head); err != nil {
		return 0, err
	}
	if head[0] == 1 {
		length := int(head[1])<<24 | int(head[2])<<16 | int(head[3])<<8 | int(head[4])
		if err := readFull(r, make([]byte, length)); err != nil {
			return 0, err
		}
	}
	return head[0], nil
}

// Regression 7: a bad preface while our preface writer is blocked must
// cancel endpoints, unblock and join the writer, and return promptly.
func TestBadPrefaceJoinsBlockedWriter(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	defer appClient.Close()
	rawG, rawH := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- relayFramed(guestTCP, rawG, true) }()
	// Send a bad preface but never read: our preface writer stays blocked
	// until cleanup cancels the raw endpoint.
	rawH.Write([]byte("GARBAGE!"))
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("bad preface succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bad preface did not cancel+join the blocked preface writer")
	}
}

// Regression 8a: a failed control-frame write must cancel the otherwise
// blocked reader and return an error, never success.
type failACKWriter struct {
	io.ReadWriteCloser
}

func (f failACKWriter) Write(p []byte) (int, error) {
	if len(p) == 5 && p[0] == frameAck {
		return 0, errors.New("injected ACK write failure")
	}
	return f.ReadWriteCloser.Write(p)
}

func TestControlWriteFailureCancelsReader(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	defer appClient.Close()
	rawG, rawH := net.Pipe()
	release := make(chan struct{})
	defer close(release)
	defer rawH.Close()
	done := make(chan error, 1)
	go func() { done <- relayFramed(guestTCP, failACKWriter{rawG}, true) }()
	go func() {
		if err := peerPreface(rawH); err != nil {
			return
		}
		rawH.Write(frameHeaderBytes(2, 0)) // FIN
		<-release                          // stay open, never read the ACK
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("failed control write reported success")
		}
		if !strings.Contains(err.Error(), "injected ACK write failure") {
			t.Fatalf("expected injected ACK failure, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed control write did not cancel the reader within 2s")
	}
}

// Regression 8b: a peer that closes before reading CLOSE_ACK must produce
// an error: the queued CLOSE_ACK was never delivered, so no DONE.
func TestPeerCloseBeforeCloseAckIsError(t *testing.T) {
	appClient, hostTCP := tcpPair(t)
	rawG, rawH := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- relayFramed(hostTCP, rawG, false) }()
	appClient.CloseWrite() // drive local FIN
	go func() {
		defer rawH.Close()
		if err := peerPreface(rawH); err != nil {
			return
		}
		// Wait for host FIN, then send FIN + ACK + CLOSE.
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == 2 {
				break
			}
		}
		rawH.Write(frameHeaderBytes(2, 0))
		rawH.Write(frameHeaderBytes(3, 0))
		rawH.Write(frameHeaderBytes(4, 0))
		// Close without ever reading CLOSE_ACK.
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("peer early close reported success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer early close did not produce an error within 2s")
	}
}

// Regression 5d: a duplicate CLOSE after CLOSE_ACK is a protocol violation.
func TestDuplicateCloseRejected(t *testing.T) {
	appClient, hostTCP := tcpPair(t)
	rawG, rawH := net.Pipe()
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() { done <- relayFramed(hostTCP, rawG, false) }()
	appClient.CloseWrite()
	go func() {
		defer rawH.Close()
		if err := peerPreface(rawH); err != nil {
			return
		}
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == 2 {
				break
			}
		}
		rawH.Write(frameHeaderBytes(2, 0))
		rawH.Write(frameHeaderBytes(3, 0))
		rawH.Write(frameHeaderBytes(4, 0))
		// Read frames until the host CLOSE_ACK (type 5), then send a
		// duplicate CLOSE illegally while keeping the peer open.
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == 5 {
				break
			}
		}
		rawH.Write(frameHeaderBytes(4, 0))
		<-release
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("duplicate CLOSE reported success")
		}
		if !strings.Contains(err.Error(), "frame after CLOSE_ACK") {
			t.Fatalf("expected frame-after-CLOSE_ACK, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("duplicate CLOSE was not rejected within 2s")
	}
}

// pipeStream wraps a raw transport endpoint as a stream; CloseWrite is a
// full close because the framed protocol never uses physical half-close.
type pipeStream struct {
	io.ReadWriteCloser
}

func (p pipeStream) CloseWrite() error { return p.Close() }

// Drain (SIGUSR1) must close listeners while an established framed stream
// still completes its exchange, then registry wait finishes normally.
func TestDrainPreservesEstablishedStream(t *testing.T) {
	reg := newRegistry(4)
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	reg.addListener(ln)

	appClient, guestTCP := tcpPair(t)
	defer appClient.Close()
	hostTCP, echo := tcpPair(t)
	rawG, rawH := net.Pipe()
	hostDone := make(chan error, 1)
	reg.wg.Add(1)
	go reg.handleStream(guestTCP, func() (stream, error) {
		return pipeStream{rawG}, nil
	}, false)
	go func() { hostDone <- relayFramed(hostTCP, rawH, false) }()

	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i)
	}
	// Drain mid-flight: the echo holds the full request body until after
	// drain so the exchange provably straddles it. Assert registry wait is
	// NOT done while the response is held, then release and verify.
	received := make(chan struct{})
	release := make(chan struct{})
	go func() {
		body, _ := io.ReadAll(echo)
		close(received)
		<-release
		echo.Write(reversed(body))
		echo.CloseWrite()
	}()
	go func() { appClient.Write(payload); appClient.CloseWrite() }()

	<-received
	reg.drainGracefully()
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("listener still open after drain: %v", err)
	}
	waitDone := make(chan struct{})
	go func() { reg.wait(); close(waitDone) }()
	select {
	case <-waitDone:
		t.Fatal("registry wait finished while exchange still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	got, err := io.ReadAll(appClient)
	if err != nil || !bytes.Equal(got, reversed(payload)) {
		t.Fatalf("established stream broke on drain: %d bytes err=%v", len(got), err)
	}
	if err := <-hostDone; err != nil {
		t.Fatalf("peer relay: %v", err)
	}
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("registry wait did not finish after drained exchange")
	}
}

// Drain then immediate shutdown (SIGTERM escalation): shutdownAll must
// close the already-drained registry without double-closing done, must
// close established streams, and registry wait must still return.
func TestDrainThenImmediateShutdown(t *testing.T) {
	reg := newRegistry(4)
	client, server := tcpPair(t)
	defer client.Close()
	rawG, rawH := net.Pipe()
	defer rawH.Close()
	reg.wg.Add(1)
	go reg.handleStream(server, func() (stream, error) {
		return pipeStream{rawG}, nil
	}, false)
	time.Sleep(20 * time.Millisecond)
	reg.drainGracefully()
	reg.shutdownAll() // must not panic on already-closed done
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("stream still open after immediate shutdown post-drain")
	}
	waitDone := make(chan struct{})
	go func() { reg.wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("registry wait hung after drain+shutdown")
	}
}

// Drain also cancels a pending dial and lets registry wait complete.
func TestDrainCancelsPendingDial(t *testing.T) {
	reg := newRegistry(4)
	client, server := tcpPair(t)
	defer client.Close()
	reg.wg.Add(1)
	dialEntered := make(chan struct{})
	go func() {
		reg.handleStream(server, func() (stream, error) {
			close(dialEntered)
			<-reg.ctx.Done()
			return nil, reg.ctx.Err()
		}, false)
	}()
	<-dialEntered
	reg.drainGracefully()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected io.EOF after drain-cancelled dial, got %v", err)
	}
	waitDone := make(chan struct{})
	go func() { reg.wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("registry wait did not complete within 2s of drain")
	}
}

// Endpoint-abort regressions. A TCP peer that RSTs mid-exchange must
// yield a typed "endpoint:" abort from BOTH relays — never DONE, never a
// framing or physical-EOF protocol error. These run the real two-relay
// pair over net.Pipe so ABORT6 delivery is exercised, not just the timer.
func endpointAbortErrorCheck(t *testing.T, err error, who string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s reported DONE", who)
	}
	if !strings.HasPrefix(err.Error(), "endpoint:") {
		t.Fatalf("%s expected endpoint: abort, got %v", who, err)
	}
}

// twoRelayPair wires a guest and a host relayFramed over one net.Pipe and
// returns both application-side TCP ends. Results arrive on gDone/hDone.
func twoRelayPair(t *testing.T) (guestApp, hostApp *net.TCPConn, gDone, hDone chan error) {
	t.Helper()
	guestApp, guestTCP := tcpPair(t)
	hostApp, hostTCP := tcpPair(t)
	rawG, rawH := net.Pipe()
	gDone, hDone = make(chan error, 1), make(chan error, 1)
	gClosed, hClosed := make(chan struct{}), make(chan struct{})
	go func() {
		gDone <- relayFramed(guestTCP, rawG, true)
		close(gClosed)
	}()
	go func() {
		hDone <- relayFramed(hostTCP, rawH, false)
		close(hClosed)
	}()
	// Owned endpoints and worker joins for every failure path: close all
	// owned fds first so blocked IO unblocks, then join via the separate
	// completion channels so result channels are never consumed here.
	t.Cleanup(func() {
		guestApp.Close()
		hostApp.Close()
		guestTCP.Close()
		hostTCP.Close()
		rawG.Close()
		rawH.Close()
		select {
		case <-gClosed:
		case <-time.After(2 * time.Second):
			t.Error("guest relay did not join during cleanup")
		}
		select {
		case <-hClosed:
		case <-time.After(2 * time.Second):
			t.Error("host relay did not join during cleanup")
		}
	})
	return guestApp, hostApp, gDone, hDone
}

func awaitResult(t *testing.T, ch chan error, who string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(1 * time.Second):
		t.Fatalf("%s did not finish within 1s", who)
		return nil
	}
}

// Guest side resets: the host application end sends a 128-byte unsolicited
// greeting; the guest application end reads one byte then RSTs with the
// rest unread, so the guest TCP write/read fails with ECONNRESET. The
// guest sends ABORT and the host must report a typed peer endpoint abort.
func TestGuestTCPResetIsEndpointAbort(t *testing.T) {
	guestApp, hostApp, gDone, hDone := twoRelayPair(t)
	if _, err := hostApp.Write(make([]byte, 128)); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	if _, err := guestApp.Read(make([]byte, 1)); err != nil {
		t.Fatalf("application read: %v", err)
	}
	if err := guestApp.SetLinger(0); err != nil {
		t.Fatalf("linger: %v", err)
	}
	guestApp.Close()
	endpointAbortErrorCheck(t, awaitResult(t, gDone, "guest"), "guest")
	endpointAbortErrorCheck(t, awaitResult(t, hDone, "host"), "host")
}

// Host side resets: symmetric greeting the other direction.
func TestHostTCPResetIsEndpointAbort(t *testing.T) {
	guestApp, hostApp, gDone, hDone := twoRelayPair(t)
	if _, err := guestApp.Write(make([]byte, 128)); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	if _, err := hostApp.Read(make([]byte, 1)); err != nil {
		t.Fatalf("application read: %v", err)
	}
	if err := hostApp.SetLinger(0); err != nil {
		t.Fatalf("linger: %v", err)
	}
	hostApp.Close()
	endpointAbortErrorCheck(t, awaitResult(t, hDone, "host"), "host")
	endpointAbortErrorCheck(t, awaitResult(t, gDone, "guest"), "guest")
}

// If the peer never sends ABORT and never closes, the bounded abort timer
// must still tear the pair down with a typed endpoint error.
func TestEndpointAbortBoundedWithoutPeerAbort(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	rawG, rawH := net.Pipe()
	defer rawG.Close()
	defer guestTCP.Close()
	defer rawH.Close()
	done := make(chan error, 1)
	go func() { done <- relayFramed(guestTCP, rawG, true) }()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		if err := peerPreface(rawH); err != nil {
			return
		}
		// Unresponsive peer: drains frames so writes never block, but
		// sends no ABORT and never closes on its own.
		for {
			if _, _, err := readFrame(rawH); err != nil {
				return
			}
		}
	}()
	if _, err := appClient.Write(make([]byte, 128)); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	appClient.SetLinger(0)
	appClient.Close()
	select {
	case err := <-done:
		endpointAbortErrorCheck(t, err, "guest")
	case <-time.After(4 * time.Second):
		t.Fatal("endpoint abort did not finish within 4s")
	}
	<-peerDone
}

// While a local endpoint abort is pending, a malformed raw frame is still
// a protocol error, never classified as the endpoint abort.
func TestMalformedDuringEndpointAbortIsProtocol(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	rawG, rawH := net.Pipe()
	defer rawH.Close()
	done := make(chan error, 1)
	go func() { done <- relayFramed(guestTCP, rawG, true) }()
	peerDone := make(chan struct{})
	release := make(chan struct{})
	defer func() { <-peerDone }() // registered first, runs after close
	defer close(release)
	go func() {
		defer close(peerDone)
		if err := peerPreface(rawH); err != nil {
			return
		}
		// Consume our ABORT (proof the local endpoint abort is live),
		// then send an unknown-type frame while still open.
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == frameAbort {
				break
			}
		}
		rawH.Write([]byte{0xff, 0, 0, 0, 0})
		<-release
	}()
	if _, err := appClient.Write(make([]byte, 128)); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	appClient.SetLinger(0)
	appClient.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("malformed frame reported DONE")
		}
		if strings.HasPrefix(err.Error(), "endpoint:") {
			t.Fatalf("malformed frame misclassified as endpoint: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no result within 4s")
	}
}

// A failed ABORT control write is a protocol failure, not an endpoint
// abort, even when an endpoint abort was already pending.
type failFrameWriter struct {
	io.ReadWriteCloser
	failTyp byte
}

func (f failFrameWriter) Write(p []byte) (int, error) {
	if len(p) == 5 && p[0] == f.failTyp {
		return 0, errors.New("injected frame write failure")
	}
	return f.ReadWriteCloser.Write(p)
}

func TestFailedAbortWriteIsProtocol(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	defer appClient.Close()
	rawG, rawH := net.Pipe()
	defer rawH.Close()
	done := make(chan error, 1)
	go func() {
		done <- relayFramed(guestTCP, failFrameWriter{rawG, frameAbort}, true)
	}()
	go func() {
		if err := peerPreface(rawH); err != nil {
			return
		}
		// Drain frames so the DATA write never blocks; the ABORT write
		// itself is what the wrapper fails.
		for {
			if _, _, err := readFrame(rawH); err != nil {
				return
			}
		}
	}()
	appClient.Write(make([]byte, 128))
	appClient.SetLinger(0)
	appClient.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("failed ABORT write reported DONE")
		}
		if strings.HasPrefix(err.Error(), "endpoint:") {
			t.Fatalf("failed ABORT write misclassified as endpoint: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no result within 4s")
	}
}

// A queued ABORT whose write fails AFTER the peer's ABORT already chose
// an endpoint return must still surface as a protocol error: the deferred
// queue join overrides the endpoint result with the injected write error.
type lateAbortWriter struct {
	io.ReadWriteCloser
	entered chan struct{}
	release chan struct{}
}

func (w lateAbortWriter) Write(p []byte) (int, error) {
	if len(p) == 5 && p[0] == frameAbort {
		close(w.entered)
		<-w.release
		return 0, errors.New("injected late ABORT write failure")
	}
	return w.ReadWriteCloser.Write(p)
}

func TestLateAbortWriteFailureBeatsPeerAbort(t *testing.T) {
	appClient, guestTCP := tcpPair(t)
	defer guestTCP.Close()
	rawG, rawH := net.Pipe()
	defer rawG.Close()
	defer rawH.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	peerSent := make(chan struct{})
	peerDone := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- relayFramed(guestTCP,
			lateAbortWriter{ReadWriteCloser: rawG, entered: entered, release: release}, true)
	}()
	go func() {
		defer close(peerDone)
		if err := peerPreface(rawH); err != nil {
			return
		}
		// Drain frames in the background so dirA's DATA write never
		// blocks: only then does the endpoint abort enqueue ABORT and
		// the wrapper signal entered.
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			for {
				if _, _, err := readFrame(rawH); err != nil {
					return
				}
			}
		}()
		// Once our ABORT write is blocked inside the wrapper, send a
		// valid peer ABORT; its write completes only once read.
		<-entered
		rawH.Write(frameHeaderBytes(6, 0))
		close(peerSent)
		<-release
		<-drainDone
	}()
	// TCP reset initiates the local endpoint abort.
	if _, err := appClient.Write(make([]byte, 128)); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	appClient.SetLinger(0)
	appClient.Close()
	select {
	case <-peerSent:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("peer ABORT was not consumed")
	}
	// The endpoint return is already chosen; releasing the blocked writer
	// must let q.finish surface the injected protocol failure instead.
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("late ABORT write failure reported DONE")
		}
		if strings.HasPrefix(err.Error(), "endpoint:") {
			t.Fatalf("late ABORT failure misclassified as endpoint: %v", err)
		}
		if !strings.Contains(err.Error(), "injected late ABORT write failure") {
			t.Fatalf("injected error not preserved: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no result within 3s")
	}
	<-peerDone
}

// An ABORT arriving after host CLOSE_ACK is still a protocol error.
func TestAbortAfterCloseAckIsProtocol(t *testing.T) {
	appClient, hostTCP := tcpPair(t)
	defer appClient.Close()
	rawG, rawH := net.Pipe()
	release := make(chan struct{})
	defer close(release)
	defer rawH.Close()
	done := make(chan error, 1)
	go func() { done <- relayFramed(hostTCP, rawG, false) }()
	appClient.CloseWrite()
	go func() {
		if err := peerPreface(rawH); err != nil {
			return
		}
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == 2 {
				break
			}
		}
		rawH.Write(frameHeaderBytes(2, 0))
		rawH.Write(frameHeaderBytes(3, 0))
		rawH.Write(frameHeaderBytes(4, 0))
		for {
			typ, err := peerReadType(rawH)
			if err != nil {
				return
			}
			if typ == 5 {
				break
			}
		}
		rawH.Write(frameHeaderBytes(6, 0)) // ABORT after CLOSE_ACK
		<-release
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ABORT after CLOSE_ACK reported success")
		}
		if !strings.Contains(err.Error(), "frame after CLOSE_ACK") {
			t.Fatalf("expected frame-after-CLOSE_ACK, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ABORT after CLOSE_ACK was not rejected within 2s")
	}
}
