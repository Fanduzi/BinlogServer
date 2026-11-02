// Package tasks tests that SourceLiveness preserves the full time.Time
// (monotonic part) through atomic publication: a Unix-nanos round trip
// would lose local elapsed-time facts and make stall math wrong.
// input: direct touchAt calls with real and injected times.
// output: assertions on LastRead value equality incl. monotonic reading.
// pos: liveness monotonic-preservation regressions for liveness.go.
// note: tests prove monotonic retention, not wall-clock semantics.

package tasks

import (
	"sync"
	"testing"
	"time"
)

// A UnixNano->time.Unix round trip drops the monotonic reading; touchAt
// must publish the full immutable time.Time or stall math breaks.
func TestSourceLivenessPreservesMonotonicRead(t *testing.T) {
	at := time.Now()
	if at == at.Round(0) {
		t.Fatal("precondition: test time lacks monotonic reading")
	}
	l := &SourceLiveness{}
	if !l.LastRead().IsZero() {
		t.Fatal("zero LastRead not zero")
	}
	l.touchAt(at)
	if l.LastRead() != at {
		t.Fatalf("LastRead lost monotonic: want %v got %v", at, l.LastRead())
	}
	later := at.Add(time.Nanosecond)
	l.touchAt(later)
	if l.LastRead() != later {
		t.Fatalf("later read not preserved: %v", l.LastRead())
	}
	l.touchAt(at) // older must not move the pointer backwards
	if l.LastRead() != later {
		t.Fatalf("older read moved LastRead backwards: %v", l.LastRead())
	}
}

// Concurrent touches keep the latest published value atomically.
func TestSourceLivenessConcurrentReadsKeepLatest(t *testing.T) {
	base := time.Now()
	l := &SourceLiveness{}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l.touchAt(base.Add(time.Duration(i) * time.Nanosecond))
		}(i)
	}
	wg.Wait()
	want := base.Add(63 * time.Nanosecond)
	if l.LastRead() != want {
		t.Fatalf("latest not kept: want %v got %v", want, l.LastRead())
	}
}
