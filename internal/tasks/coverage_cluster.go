package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/ownership"
)

const clusterWorkerOnlineWindow = 15 * time.Second

func (s *Scheduler) hasFileUploader() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fileUploader != nil
}

func (s *Scheduler) isSharedStorage() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.EqualFold(strings.TrimSpace(s.storageMode), string(ownership.StorageShared))
}

func (s *Scheduler) coverageTasks() ([]Task, error) {
	items, err := s.ListClusterObservation(context.Background())
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

// openCoverSegment opens name against an already-loaded inventory so coverage
// does not issue one catalog query per segment, and reports whether the bytes
// came from this process's local data directory.
func (s *Scheduler) openCoverSegment(taskID string, files []BinlogFile, name string) (io.ReadCloser, int64, bool, string, error) {
	if !validSegmentBasename(name) {
		return nil, 0, false, "", ErrInvalidSegmentName
	}
	if !inventoryIncludesBasename(files, name) {
		return nil, 0, false, "", ErrSegmentNotOnProcess
	}
	rc, size, err := s.openLocalTaskSegment(taskID, name)
	if err == nil {
		localPath := ""
		if lf, ok := rc.(*limitedFile); ok && lf != nil && lf.File != nil {
			localPath = lf.Name()
		}
		return rc, size, true, localPath, nil
	}
	if !errors.Is(err, errLocalSegmentAbsent) {
		return nil, 0, false, "", err
	}
	rc, size, err = s.openUploadedTaskSegment(files, name)
	if err == nil {
		return rc, size, false, "", nil
	}
	if !errors.Is(err, ErrSegmentNotOnProcess) || !binlog.OpenName(name) {
		return nil, 0, false, "", err
	}
	if sealedRC, sealedSize, ok := s.openSealedFallbackForOpen(taskID, files, name); ok {
		if lf, isLocal := sealedRC.(*limitedFile); isLocal && lf != nil && lf.File != nil {
			return sealedRC, sealedSize, true, lf.Name(), nil
		}
		return sealedRC, sealedSize, false, "", nil
	}
	return nil, 0, false, "", ErrSegmentNotOnProcess
}

func (s *Scheduler) taskChainOwner(ctx context.Context, task Task) (string, bool) {
	if owner := strings.TrimSpace(task.ChainOwner); owner != "" {
		return owner, true
	}
	store := s.chainOwnerStore()
	if store == nil {
		return "", false
	}
	readCtx, cancel := s.withReadTimeout(ctx)
	defer cancel()
	owner, err := store.ChainOwner(readCtx, task.ID)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(owner), true
}

func (s *Scheduler) chainOwnerStore() healthstore.ChainOwnerStore {
	if e := s.healthEval.Load(); e != nil && e.cfg.Store != nil {
		if reader, ok := e.cfg.Store.(healthstore.ChainOwnerStore); ok {
			return reader
		}
	}
	s.mu.Lock()
	store := s.store
	s.mu.Unlock()
	if reader, ok := store.(healthstore.ChainOwnerStore); ok {
		return reader
	}
	return nil
}

func (s *Scheduler) clusterClockNow(ctx context.Context) time.Time {
	if e := s.healthEval.Load(); e != nil {
		return e.healthNow(ctx)
	}
	s.mu.Lock()
	store := s.store
	s.mu.Unlock()
	if clock, ok := store.(healthstore.StoreClock); ok {
		readCtx, cancel := s.withReadTimeout(ctx)
		now, err := clock.StoreNow(readCtx)
		cancel()
		if err == nil && !now.IsZero() {
			return now
		}
	}
	return time.Now().UTC()
}

// workerOnlineStatus checks worker_heartbeats for workerID. known is false when
// no heartbeat reader is configured; err is non-nil when the metadata read fails.
func (s *Scheduler) workerOnlineStatus(ctx context.Context, workerID string) (online bool, known bool, err error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return false, false, nil
	}
	s.mu.Lock()
	store := s.store
	s.mu.Unlock()
	reader, ok := store.(workerHeartbeatReader)
	if !ok {
		return false, false, nil
	}
	readCtx, cancel := s.withReadTimeout(ctx)
	items, err := reader.ListWorkerHeartbeats(readCtx, 200)
	cancel()
	if err != nil {
		return false, false, err
	}
	now := s.clusterClockNow(ctx)
	for _, hb := range items {
		if hb.WorkerID != workerID {
			continue
		}
		isOnline := strings.EqualFold(strings.TrimSpace(hb.Status), "ONLINE") &&
			!hb.LastSeenAt.IsZero() &&
			now.Sub(hb.LastSeenAt) <= clusterWorkerOnlineWindow
		return isOnline, true, nil
	}
	return false, true, nil
}

// annotateClusterCoverBreaks replaces generic unreadable-segment break text
// with cluster topology context so callers see whether bytes live on another
// or unreachable per_node worker versus missing from shared/object storage.
func (s *Scheduler) annotateClusterCoverBreaks(task Task, unreadable map[string]BinlogFile, objectStorage bool, breaks []assurance.Break) {
	ctx := context.Background()
	shared := s.isSharedStorage()
	holder := strings.TrimSpace(task.OwnerWorkerID)
	if holder == "" {
		holder, _ = s.taskChainOwner(ctx, task)
	}
	selfID := s.clusterSelfID()
	holderOnline, holderReachKnown := false, false
	if !shared && holder != "" && holder != selfID {
		if online, known, err := s.workerOnlineStatus(ctx, holder); err == nil {
			holderOnline, holderReachKnown = online, known
		}
	}
	for i := range breaks {
		if breaks[i].Reason != "segment is not readable" || len(breaks[i].Files) != 1 {
			continue
		}
		file, ok := unreadable[breaks[i].Files[0]]
		if !ok {
			continue
		}
		breaks[i].Reason = clusterUnreadableReason(file, objectStorage, shared, holder, selfID, holderOnline, holderReachKnown)
	}
}

func (s *Scheduler) clusterSelfID() string {
	s.mu.Lock()
	id := strings.TrimSpace(s.clusterWorkerID)
	s.mu.Unlock()
	if id != "" {
		return id
	}
	if e := s.healthEval.Load(); e != nil {
		return strings.TrimSpace(e.cfg.NodeID)
	}
	return ""
}

func clusterUnreadableReason(file BinlogFile, objectStorage, shared bool, holder, selfID string, holderOnline, holderReachKnown bool) string {
	uploaded := !segmentIsOpen(file) &&
		strings.EqualFold(strings.TrimSpace(file.UploadState), "UPLOADED") &&
		strings.TrimSpace(file.ObjectKey) != ""
	if uploaded {
		if !objectStorage {
			return "segment is uploaded to object storage, but object storage is not configured on this node"
		}
		return "segment object is missing from object storage and not on local disk"
	}
	if shared {
		return "segment is missing from shared storage and not uploaded to object storage"
	}
	if holder != "" && holder != selfID {
		if holderReachKnown && !holderOnline {
			return fmt.Sprintf("segment is local-only on unreachable worker %s (not uploaded to object storage)", holder)
		}
		return fmt.Sprintf("segment is local-only on worker %s (not uploaded to object storage; not readable from this node)", holder)
	}
	return "segment is local-only and not uploaded to object storage (not readable from this node)"
}
