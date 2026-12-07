package app

import (
	"context"
	"time"

	"binlog_server/internal/replication"
	"binlog_server/internal/tasks"
)

const controlPlaneSourceGTIDProbeInterval = 5 * time.Second

// startControlPlaneSourceGTIDProbe starts a background source-GTID poller on
// control-plane-only cluster nodes so /metrics exposes transaction backlog even
// though the replication runner executes on worker processes.
func startControlPlaneSourceGTIDProbe(ctx context.Context, controlPlaneOnly bool, scheduler *tasks.Scheduler, spawn func(func())) {
	if !controlPlaneOnly || scheduler == nil {
		return
	}
	fetcher := replication.NewSourceGTIDFetcher()
	spawn(func() {
		scheduler.RunSourceGTIDProbe(ctx, fetcher, controlPlaneSourceGTIDProbeInterval)
	})
}
