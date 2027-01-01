package tasks

import (
	"context"
	"errors"
	"strings"

	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
)

type verifyScope int

const (
	verifyScopeSkip verifyScope = iota
	verifyScopeFull
	verifyScopeObjectOnly
)

// VerifyAllows reports whether this cluster node may periodically verify
// taskID. Active tasks remain lease-holder only. STOPPED tasks with
// desired_run=STOP and no live lease are coordinated without taking a
// replication lease: in shared storage the _health lease holder verifies; in
// per_node storage the verified chain_owner verifies locally and against
// objects, while the _health holder falls back to object-only verification
// when no online chain_owner is present.
func (s *Scheduler) VerifyAllows(ctx context.Context, taskID string) (bool, error) {
	scope, err := s.verifyScope(ctx, taskID)
	return scope != verifyScopeSkip, err
}

func (v *Verifier) skipLocalFor(ctx context.Context, taskID string) bool {
	if v.cfg.Allows == nil || v.sched == nil || !v.sched.clusterMode {
		return false
	}
	scope, err := v.sched.verifyScope(ctx, taskID)
	return err == nil && scope == verifyScopeObjectOnly
}

func (s *Scheduler) prepareClusterVerifyPass(ctx context.Context) {
	if s == nil || !s.clusterMode {
		return
	}
	if e := s.healthEval.Load(); e != nil {
		leaseCtx, cancel := s.withLeaseTimeout(ctx)
		e.ensureHealthLease(leaseCtx)
		cancel()
	}
}

func (s *Scheduler) verifyTasks(ctx context.Context) []Task {
	if s == nil {
		return nil
	}
	if s.clusterMode && s.hasTaskStore() {
		items, err := s.ListClusterObservation(ctx)
		if err == nil {
			return items
		}
	}
	return s.ListTasks()
}

func (s *Scheduler) verifyScope(ctx context.Context, taskID string) (verifyScope, error) {
	if s == nil {
		return verifyScopeSkip, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	task, ok, err := s.verifyTaskRow(taskID)
	if err != nil || !ok {
		return verifyScopeSkip, err
	}
	workerID := s.workerID()
	if workerID != "" && task.OwnerWorkerID == workerID && task.Epoch > 0 {
		return verifyScopeFull, nil
	}
	if task.State != StateStopped || effectiveDesired(task) != TaskDesiredStop || !unowned(task) {
		return verifyScopeSkip, nil
	}
	if held, err := s.taskLeaseHeld(ctx, task.ID); err != nil || held {
		return verifyScopeSkip, err
	}
	return s.stoppedVerifyScope(ctx, task, workerID)
}

func (s *Scheduler) stoppedVerifyScope(ctx context.Context, task Task, workerID string) (verifyScope, error) {
	eval := s.healthEval.Load()
	healthHolder := eval != nil && eval.holdsHealthLease()
	hasObjects := s.hasVerifierObjects()
	if s.isSharedStorage() {
		if !healthHolder {
			return verifyScopeSkip, nil
		}
		if s.hasLocalTaskDir(task.ID) {
			return verifyScopeFull, nil
		}
		if hasObjects {
			return verifyScopeObjectOnly, nil
		}
		return verifyScopeSkip, nil
	}

	controlPlaneOnly := (eval != nil && eval.isControlPlaneOnly()) || (workerID == "" && !s.hasRunner())
	selfID := s.clusterSelfID()
	chainOwner, _ := s.taskChainOwner(ctx, task)
	if !controlPlaneOnly && selfID != "" && chainOwner != "" && chainOwner == selfID {
		return verifyScopeFull, nil
	}
	if !healthHolder {
		return verifyScopeSkip, nil
	}
	if chainOwner != "" && chainOwner != selfID {
		online, known, err := s.workerOnlineStatus(ctx, chainOwner)
		if err != nil {
			return verifyScopeSkip, err
		}
		if known && online {
			return verifyScopeSkip, nil
		}
	}
	if hasObjects {
		return verifyScopeObjectOnly, nil
	}
	return verifyScopeSkip, nil
}

func (s *Scheduler) verifyTaskRow(taskID string) (Task, bool, error) {
	if s.hasTaskStore() {
		task, err := s.GetTask(taskID)
		if errors.Is(err, ErrTaskNotFound) {
			return Task{}, false, nil
		}
		if err != nil {
			return Task{}, false, err
		}
		return task, true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[taskID]
	return task, ok, nil
}

func (s *Scheduler) workerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(s.clusterWorkerID)
}

func (s *Scheduler) hasVerifierObjects() bool {
	if v := s.verifier.Load(); v != nil && v.cfg.Objects != nil {
		return true
	}
	return s.hasFileUploader()
}

func (s *Scheduler) hasLocalTaskDir(taskID string) bool {
	s.mu.Lock()
	dataDir := s.dataDir
	s.mu.Unlock()
	dir, ok := taskBinlogDir(dataDir, taskID)
	if !ok {
		return false
	}
	info, err := binlog.Stat(dir)
	return err == nil && info.IsDir()
}

func (s *Scheduler) taskLeaseHeld(ctx context.Context, taskID string) (bool, error) {
	s.mu.Lock()
	lm := s.leaseManager
	s.mu.Unlock()
	view, ok := lm.(LeaseView)
	if !ok {
		return false, nil
	}
	readCtx, cancel := s.withLeaseTimeout(ctx)
	owner, _, present, err := view.ViewLease(readCtx, taskID)
	cancel()
	if err != nil {
		return false, err
	}
	return present && strings.TrimSpace(owner) != "", nil
}

func isVerifierFindingKind(kind FindingKind) bool {
	switch string(kind) {
	case assurance.KindVerifyFailed,
		assurance.KindObjectCorrupt,
		assurance.KindObjectMissing,
		assurance.KindObjectSizeMismatch,
		assurance.KindLocalMissing,
		assurance.KindUploadClockSkew,
		assurance.KindLocalUnreadable:
		return true
	default:
		return false
	}
}

func (s *Scheduler) openVerifyFindings(ctx context.Context, taskID string) []Finding {
	if s == nil {
		return nil
	}
	if !s.clusterMode {
		return s.openBookFindings(taskID)
	}
	items, err := s.ListFindings(ctx, taskID, false, 1000)
	if err != nil {
		return s.openBookFindings(taskID)
	}
	pendingResolved := s.pendingResolvedKeys(taskID)
	var out []Finding
	for _, f := range items {
		if !f.Open() || !isVerifierFindingKind(f.Kind) {
			continue
		}
		if pendingResolved[findingKey{f.TaskID, f.Kind, f.Subject}] {
			continue
		}
		out = append(out, f)
	}
	return out
}

func (s *Scheduler) pendingResolvedKeys(taskID string) map[findingKey]bool {
	out := map[findingKey]bool{}
	if s == nil || s.findings == nil {
		return out
	}
	b := s.findings
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, op := range b.pending {
		if op.resolve && op.finding.TaskID == taskID {
			out[findingKey{op.finding.TaskID, op.finding.Kind, op.finding.Subject}] = true
		}
	}
	return out
}

func (s *Scheduler) resolveVerifyFinding(taskID string, kind FindingKind, subject, reason string, open []Finding) {
	if s == nil {
		return
	}
	if s.hasOpenBookFinding(taskID, kind, subject) || s.healthEval.Load().manages(kind) {
		s.ResolveWithReason(taskID, kind, subject, reason)
		return
	}
	if !s.clusterMode {
		s.ResolveWithReason(taskID, kind, subject, reason)
		return
	}
	for _, f := range open {
		if f.TaskID == taskID && f.Kind == kind && f.Subject == subject {
			closed := f
			if reason != "" {
				closed.Detail = reason
			}
			s.findings.recordClosed(closed, s.findings.now())
			return
		}
	}
}

func (s *Scheduler) hasOpenBookFinding(taskID string, kind FindingKind, subject string) bool {
	if s == nil || s.findings == nil {
		return false
	}
	key := findingKey{strings.TrimSpace(taskID), kind, subject}
	b := s.findings
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.open[key]
	return ok
}
