package app

import (
	"context"
	"sync"
	"testing"

	"binlog_server/internal/tasks"
)

func TestStartControlPlaneSourceGTIDProbe(t *testing.T) {
	sched := tasks.NewScheduler()

	spawned := 0
	startControlPlaneSourceGTIDProbe(context.Background(), false, sched, func(fn func()) {
		spawned++
		fn()
	})
	if spawned != 0 {
		t.Fatalf("worker-enabled node should not start control-plane probe, spawned=%d", spawned)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	startControlPlaneSourceGTIDProbe(ctx, true, sched, func(fn func()) {
		spawned++
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	})
	if spawned != 1 {
		t.Fatalf("control-plane-only node should start exactly 1 probe, spawned=%d", spawned)
	}
	cancel()
	wg.Wait()
}
