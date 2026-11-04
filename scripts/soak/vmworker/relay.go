package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const maxConfigBytes = 16 * 1024

// stream is one end of a bridged connection: full-duplex bytes plus an
// independent half-close for the write side. *net.TCPConn satisfies it
// directly; raw fds use fdStream.
type stream interface {
	io.ReadWriter
	Close() error
	CloseWrite() error
}

// fdStream adapts a nonblocking fd wrapped in os.File (runtime poller) to
// stream, adding SHUT_WR support for half-close.
type fdStream struct {
	file *os.File
}

func (s *fdStream) Read(p []byte) (int, error)  { return s.file.Read(p) }
func (s *fdStream) Write(p []byte) (int, error) { return s.file.Write(p) }
func (s *fdStream) Close() error                { return s.file.Close() }

func (s *fdStream) CloseWrite() error {
	raw, err := s.file.SyscallConn()
	if err != nil {
		return err
	}
	var shutdownErr error
	if err := raw.Control(func(fd uintptr) {
		shutdownErr = syscall.Shutdown(int(fd), syscall.SHUT_WR)
	}); err != nil {
		return err
	}
	return shutdownErr
}

// The obsolete raw relay was removed: transport is the framed BSVS0001
// protocol in frame.go (relayFramed). No unframed fallback exists.

// registry owns every listener and live stream this process created so a
// signal or startup failure can shut down exactly this process's resources
// and nothing else. slots bound live connection pairs.
type registry struct {
	mu        sync.Mutex
	listeners []io.Closer
	streams   map[stream]struct{}
	slots     chan struct{}
	wg        sync.WaitGroup
	closed    bool
	draining  bool
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
}

func newRegistry(maxConnections int) *registry {
	ctx, cancel := context.WithCancel(context.Background())
	return &registry{
		streams: make(map[stream]struct{}),
		slots:   make(chan struct{}, maxConnections),
		done:    make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
}

func (r *registry) addListener(l io.Closer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.draining {
		l.Close()
		return
	}
	r.listeners = append(r.listeners, l)
}

func (r *registry) reserve() bool {
	select {
	case r.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *registry) release() {
	<-r.slots
}

func (r *registry) track(s stream) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.draining {
		s.Close()
		return
	}
	r.streams[s] = struct{}{}
}

func (r *registry) untrack(s stream) {
	r.mu.Lock()
	delete(r.streams, s)
	r.mu.Unlock()
}

func (r *registry) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed || r.draining
}

func (r *registry) wait() {
	r.wg.Wait()
}

// shutdownAll closes every listener then every tracked stream. It is
// idempotent and is the only teardown path: signals and startup failures
// both go through it.
func (r *registry) shutdownAll() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	listeners := r.listeners
	r.listeners = nil
	streams := make([]stream, 0, len(r.streams))
	for s := range r.streams {
		streams = append(streams, s)
	}
	if !r.draining {
		close(r.done)
	}
	r.mu.Unlock()
	r.cancel()
	for _, l := range listeners {
		l.Close()
	}
	for _, s := range streams {
		s.Close()
	}
}

// drainGracefully (SIGUSR1) stops listeners and cancels pending dials but
// leaves established streams untouched so their framing handshakes finish
// normally. wait() then returns when all tracked workers complete and the
// process exits 0. SIGINT/SIGTERM still use shutdownAll for immediate close.
func (r *registry) drainGracefully() {
	r.mu.Lock()
	if r.closed || r.draining {
		r.mu.Unlock()
		return
	}
	r.draining = true
	listeners := r.listeners
	r.listeners = nil
	close(r.done)
	r.mu.Unlock()
	r.cancel()
	for _, l := range listeners {
		l.Close()
	}
}

// handleStream relays one accepted stream to its target over the framed
// protocol. acceptedIsVsock selects the roles of the pair: outbound
// (false) means TCP=accepted, raw=peer; inbound (true) means raw=accepted,
// TCP=peer. The accepted stream is tracked before the dial begins so
// shutdown can close it and cancel the dial; a dial failure or capacity
// limit only ever closes the affected accepted stream.
func (r *registry) handleStream(accepted stream, dial func() (stream, error), acceptedIsVsock bool) {
	defer r.wg.Done()
	r.track(accepted)
	defer r.untrack(accepted)
	if !r.reserve() {
		accepted.Close()
		return
	}
	defer r.release()
	peer, err := dial()
	if err != nil {
		accepted.Close()
		return
	}
	r.track(peer)
	defer r.untrack(peer)
	tcpSide, rawSide := accepted, peer
	if acceptedIsVsock {
		rawSide, tcpSide = accepted, peer
	}
	relayFramed(tcpSide, rawSide, true)
	accepted.Close()
	peer.Close()
}

type bridgeConfig struct {
	Run            string         `json:"run"`
	Outbound       map[string]int `json:"outbound"`
	Inbound        map[string]int `json:"inbound"`
	MaxConnections int            `json:"max_connections"`
}

var runPattern = regexp.MustCompile(`^[A-Za-z0-9]{6}$`)

func portFromKey(key string) (int, error) {
	if key == "" {
		return 0, errors.New("empty port key")
	}
	for _, c := range key {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("port key %q is not a number", key)
		}
	}
	n, err := strconv.Atoi(key)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("port key %q out of range 1..65535", key)
	}
	return n, nil
}

func checkPortMap(m map[string]int, label string) error {
	for key, value := range m {
		if _, err := portFromKey(key); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if value < 1 || value > 65535 {
			return fmt.Errorf("%s: port %d out of range 1..65535", label, value)
		}
	}
	return nil
}

func loadConfig(path string) (*bridgeConfig, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config %s is not a regular file", path)
	}
	if info.Size() > maxConfigBytes {
		return nil, fmt.Errorf("config exceeds %d bytes", maxConfigBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var cfg bridgeConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after config object")
	}
	if !runPattern.MatchString(cfg.Run) {
		return nil, fmt.Errorf("run must match [A-Za-z0-9]{6}")
	}
	if cfg.Outbound == nil {
		return nil, errors.New("missing outbound")
	}
	if cfg.Inbound == nil {
		return nil, errors.New("missing inbound")
	}
	if cfg.MaxConnections < 1 || cfg.MaxConnections > 64 {
		return nil, errors.New("max_connections out of range 1..64")
	}
	if err := checkPortMap(cfg.Outbound, "outbound"); err != nil {
		return nil, err
	}
	if err := checkPortMap(cfg.Inbound, "inbound"); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// sortedPortKeys orders map keys numerically for deterministic listener
// startup.
func sortedPortKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0; j-- {
			a, _ := strconv.Atoi(keys[j])
			b, _ := strconv.Atoi(keys[j-1])
			if a >= b {
				break
			}
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// watchSignals invokes onDrain once on the first SIGUSR1 and onSignal once
// on the first SIGINT/SIGTERM. The drain callback must preserve established
// streams; the signal callback is the immediate-shutdown path.
func watchSignals(onDrain func(), onSignal func()) {
	drain := make(chan os.Signal, 2)
	immediate := make(chan os.Signal, 2)
	signal.Notify(drain, syscall.SIGUSR1)
	signal.Notify(immediate, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-drain
		signal.Stop(drain)
		onDrain()
	}()
	go func() {
		<-immediate
		signal.Stop(immediate)
		onSignal()
	}()
}
