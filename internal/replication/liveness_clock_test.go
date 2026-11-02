// Package replication tests that the socket liveness clock preserves
// monotonic readings from a real read so elapsed durations stay correct.
// input: net.Pipe read through livenessConn.
// output: assertions on socketClock.last monotonic nonzero value.
// pos: liveness monotonic-preservation regressions for liveness.go.
// note: a Unix-nanos round trip would strip monotonic and break elapsed.

package replication

import (
	"net"
	"testing"
	"time"

	"binlog_server/internal/tasks"
)

// The socket clock must keep the full time.Time: storing UnixNano loses
// monotonic and makes stall elapsed wrong after wall-clock steps.
func TestLivenessConnKeepsMonotonicClocks(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	writeDone := make(chan error, 1)
	go func() { _, err := server.Write([]byte{0x01}); writeDone <- err }()
	src := &tasks.SourceLiveness{}
	conn := &livenessConn{Conn: client, clock: src, socket: &socketClock{}}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writer: %v", err)
	}
	if got := conn.socket.last(); got.IsZero() {
		t.Fatal("socket clock never touched")
	} else if got == got.Round(0) {
		t.Fatalf("socket clock lost monotonic: %v", got)
	}
	if got := src.LastRead(); got.IsZero() {
		t.Fatal("source liveness never touched")
	} else if got == got.Round(0) {
		t.Fatalf("source liveness lost monotonic: %v", got)
	}
}
