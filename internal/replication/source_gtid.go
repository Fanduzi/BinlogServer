package replication

import (
	"context"
	"strings"
	"time"

	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
)

// SourceGTIDReporter is an optional ProgressReporter extension: the runner
// reports the source's latest executed GTID set so backlog metrics measure
// source tip minus persisted checkpoint even while events flow continuously.
type SourceGTIDReporter interface {
	ReportSourceGTID(taskID string, sourceGTIDSet string)
}

var sourceGTIDProbeInterval = 2 * time.Second

// NewSourceGTIDFetcher returns a SourceGTIDFetcher backed by the runner's
// bounded connectSource + SHOW BINARY LOG/MASTER STATUS path.
func NewSourceGTIDFetcher() tasks.SourceGTIDFetcher {
	return &sourceGTIDFetcher{fetcher: &mysqlStatusFetcher{}}
}

type sourceGTIDFetcher struct {
	fetcher MasterStatusFetcher
}

func (f *sourceGTIDFetcher) FetchSourceGTID(ctx context.Context, source tasks.SourceConfig) (string, error) {
	status, err := f.fetcher.FetchMasterStatus(ctx, source)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(status.ExecutedGTIDSet), nil
}

func (l *runLoop) reportSourceGTID(gtidSet string) {
	gtidSet = strings.TrimSpace(gtidSet)
	if gtidSet == "" {
		return
	}
	if reporter, ok := l.r.progressReporter.(SourceGTIDReporter); ok {
		reporter.ReportSourceGTID(l.task.ID, gtidSet)
	}
}

// startSourceGTIDProbe polls the source's Executed_Gtid_Set on a background
// goroutine for the lifetime of pump so sustained streaming never starves
// backlog visibility. It is inactive when the progress reporter does not
// implement SourceGTIDReporter or on MariaDB sources.
func (l *runLoop) startSourceGTIDProbe() func() {
	if l.r == nil || l.r.fetcher == nil || l.flavor == gomysql.MariaDBFlavor {
		return func() {}
	}
	if _, ok := l.r.progressReporter.(SourceGTIDReporter); !ok {
		return func() {}
	}
	interval := sourceGTIDProbeInterval
	if interval <= 0 {
		return func() {}
	}

	probeCtx, cancel := context.WithCancel(l.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe := func() {
			callCtx, callCancel := context.WithTimeout(probeCtx, tipProbeTimeout)
			status, err := l.r.fetcher.FetchMasterStatus(callCtx, l.task.Source)
			callCancel()
			if err == nil {
				l.reportSourceGTID(status.ExecutedGTIDSet)
			}
		}
		probe()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-probeCtx.Done():
				return
			case <-ticker.C:
				probe()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
