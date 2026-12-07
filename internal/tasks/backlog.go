package tasks

import (
	"context"
	"strings"
	"time"

	"binlog_server/internal/binlog"
)

const (
	defaultSourceGTIDProbeInterval = 2 * time.Second
	defaultSourceGTIDProbeTimeout  = 5 * time.Second
)

// SourceGTIDFetcher reads a task source's current executed GTID set.
type SourceGTIDFetcher interface {
	FetchSourceGTID(ctx context.Context, source SourceConfig) (string, error)
}

// GTIDBacklogTransactions computes the transaction backlog between a source's
// executed GTID set and a persisted checkpoint GTID set as
// sum(max(0, maxSeq(source, key) - maxSeq(checkpoint, key))) across GTID keys
// present in both sets.
//
// Keys absent from the checkpoint are skipped so pre-join purged history from
// retired servers on FILE_POS/LATEST tasks cannot produce a permanent fake
// backlog. When either set is empty/unparseable or no keys overlap, ok is false.
func GTIDBacklogTransactions(sourceGTIDSet, checkpointGTIDSet string) (int64, bool) {
	srcSet, srcOK := binlog.ParseGTIDSetLenient(sourceGTIDSet)
	if !srcOK {
		return 0, false
	}
	ckSet, ckOK := binlog.ParseGTIDSetLenient(checkpointGTIDSet)
	if !ckOK {
		return 0, false
	}
	var backlog int64
	matched := 0
	for key, srcRanges := range srcSet {
		if len(srcRanges) == 0 {
			continue
		}
		ckRanges := ckSet[key]
		if len(ckRanges) == 0 {
			continue
		}
		matched++
		srcMax := srcRanges[len(srcRanges)-1].Hi
		ckMax := ckRanges[len(ckRanges)-1].Hi
		if srcMax > ckMax {
			backlog += srcMax - ckMax
		}
	}
	if matched == 0 {
		return 0, false
	}
	return backlog, true
}

func (s *Scheduler) loadObservedCheckpointGTID(ctx context.Context, taskID string) string {
	if s.checkpointReader == nil {
		return ""
	}
	readCtx, cancel := s.withReadTimeout(ctx)
	defer cancel()
	cp, ok, err := s.checkpointReader.LoadCheckpoint(readCtx, taskID)
	if err != nil || !ok {
		return ""
	}
	return strings.TrimSpace(cp.GTIDSet)
}

// ReportSourceGTID updates the source's latest observed executed GTID set on
// the task's replication progress without disturbing event cursor fields.
// When a checkpoint reader is configured, it also snapshots the persisted
// checkpoint at the same instant so /metrics computes backlog without
// time-skew between an older source probe and a faster-advancing checkpoint.
func (s *Scheduler) ReportSourceGTID(taskID string, sourceGTIDSet string) {
	sourceGTIDSet = strings.TrimSpace(sourceGTIDSet)
	if sourceGTIDSet == "" {
		return
	}
	cpGTID := s.loadObservedCheckpointGTID(context.Background(), taskID)

	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[taskID]
	if !ok {
		return
	}
	if task.State == StateStopping || task.State == StateStopped || s.yielded[taskID] {
		return
	}
	progress := s.replica[taskID]
	progress.TaskID = taskID
	progress.SourceGTIDSet = sourceGTIDSet
	progress.SourceGTIDCheckpointSet = cpGTID
	progress.UpdatedAt = time.Now()
	s.replica[taskID] = progress
}

func (s *Scheduler) recordObservedSourceGTID(taskID string, sourceGTIDSet string, checkpointGTIDSet string) {
	sourceGTIDSet = strings.TrimSpace(sourceGTIDSet)
	if sourceGTIDSet == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	progress := s.replica[taskID]
	progress.TaskID = taskID
	progress.SourceGTIDSet = sourceGTIDSet
	progress.SourceGTIDCheckpointSet = strings.TrimSpace(checkpointGTIDSet)
	progress.UpdatedAt = time.Now()
	s.replica[taskID] = progress
}

func (s *Scheduler) pruneObservedSourceGTID(live map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.replica {
		if _, inTasks := s.tasks[id]; inTasks {
			continue
		}
		if _, inLive := live[id]; !inLive {
			delete(s.replica, id)
		}
	}
}

// RunSourceGTIDProbe periodically queries each running MySQL task's source
// executed GTID set and caches it in ReplicationProgress.SourceGTIDSet.
// Cluster control-plane processes (which do not run a local replication runner)
// use this loop so /metrics can still compute backlog against the persisted
// checkpoint without adding database schema or blocking scrapes on source I/O.
func (s *Scheduler) RunSourceGTIDProbe(ctx context.Context, fetcher SourceGTIDFetcher, interval time.Duration) {
	if s == nil || fetcher == nil {
		return
	}
	if interval <= 0 {
		interval = defaultSourceGTIDProbeInterval
	}
	probeOnce := func() {
		readCtx, cancel := s.withReadTimeout(ctx)
		items, err := s.ListClusterObservation(readCtx)
		cancel()
		if err != nil {
			return
		}
		live := make(map[string]struct{}, len(items))
		for _, task := range items {
			live[task.ID] = struct{}{}
			if ctx.Err() != nil {
				return
			}
			if task.State != StateRunning || strings.TrimSpace(task.Source.Host) == "" {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(task.Source.Flavor), "mariadb") {
				continue
			}
			probeCtx, probeCancel := context.WithTimeout(ctx, defaultSourceGTIDProbeTimeout)
			gtidSet, probeErr := fetcher.FetchSourceGTID(probeCtx, task.Source)
			probeCancel()
			if probeErr == nil && strings.TrimSpace(gtidSet) != "" {
				cpGTID := s.loadObservedCheckpointGTID(ctx, task.ID)
				s.recordObservedSourceGTID(task.ID, gtidSet, cpGTID)
			}
		}
		s.pruneObservedSourceGTID(live)
	}

	probeOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probeOnce()
		}
	}
}
