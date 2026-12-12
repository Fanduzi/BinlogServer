package tasks

import (
	"context"
	"errors"
	"sort"
	"time"

	"binlog_server/internal/health"
	"binlog_server/internal/healthstore"
	"binlog_server/internal/ownership"
)

type staleGraceState struct {
	errSince    time.Time
	lastAt      time.Time
	graceUntil  time.Time
	hadFreshRow bool
}

// configuredNoProgress is the live-owner TASK_NO_PROGRESS threshold. It stays
// the configured value (default 120s). It is not clamped to the RTO bound.
func (e *Evaluator) configuredNoProgress() time.Duration {
	if e.cfg.NoProgressAfter > 0 {
		return e.cfg.NoProgressAfter
	}
	return health.DefaultNoProgressAfter
}

// staleAfter is the effective HEALTH_STALE threshold: max(2×sweep+lock_wait,
// min(S, RTO)). S is 5×sweep when health.stale_after_sec is 0. The result
// is not clamped below one sweep. Defaults are 125s.
func (e *Evaluator) staleAfter() time.Duration {
	return ownership.EffectiveStaleAfter(e.ownershipParams())
}

// staleFacts fills the _cluster pass (design §28). A list, health or clock
// error returns before any scope is marked complete, so the caller writes
// nothing. The age uses the store clock when the store implements it:
// MySQL stamps evaluated_at with UTC_TIMESTAMP(6).
func (e *Evaluator) staleFacts(ctx context.Context, facts *health.Facts) error {
	if e.cfg.Store == nil {
		return errors.New("no health store")
	}
	ctx, cancel := context.WithTimeout(ctx, sweepMetaTimeout)
	defer cancel()
	ids, err := e.staleSubjectIDs(ctx)
	if err != nil {
		e.noteStaleRead(err)
		return err
	}
	rows, err := e.cfg.Store.ListHealth(ctx)
	if err != nil {
		e.noteStaleRead(err)
		return err
	}
	now := facts.Now
	if clock, ok := e.cfg.Store.(healthstore.StoreClock); ok {
		storeNow, serr := clock.StoreNow(ctx)
		if serr != nil {
			e.noteStaleRead(serr)
			return serr
		}
		now = storeNow
		facts.Now = storeNow
	}
	staleAfter := e.staleAfter()
	if e.shouldSkipStaleSweep(now, staleAfter) {
		return errNotResponsible
	}
	byID := make(map[string]time.Time, len(rows))
	for _, h := range rows {
		byID[h.TaskID] = h.EvaluatedAt
	}
	evaluated := make(map[string]time.Time, len(ids))
	haveRow := make(map[string]bool, len(ids))
	hadFresh := false
	for _, id := range ids {
		if ts, ok := byID[id]; ok && !ts.IsZero() {
			evaluated[id] = ts
			haveRow[id] = true
			if now.Sub(ts) < staleAfter {
				hadFresh = true
			}
			continue
		}
		evaluated[id] = time.Time{}
	}
	e.noteStaleSuccess(now, hadFresh)
	facts.HealthEvaluatedAt = evaluated
	facts.HealthKnownSince = e.noteHealthKnown(ids, haveRow, now)
	facts.StaleAfter = staleAfter
	facts.Complete[health.ScopeTaskState] = true
	facts.Produced = map[health.Scope]bool{health.ScopeTaskState: true}
	return nil
}

// staleSubjectIDs is every task the holder can see. With a task store the
// store list alone is the subject set: syncTasksFromStore upserts into memory
// and never prunes, so a task deleted on another node lingers in this node's
// memory forever and would otherwise re-derive HEALTH_STALE on a ghost
// subject (blocker ck0022). Without a store, memory and on-disk backups are
// the task list. _cluster and _health are not subjects.
func (e *Evaluator) staleSubjectIDs(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id == "" || id == ClusterFindingTask || id == HealthLeaseID || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if e.s != nil {
		e.s.mu.Lock()
		store := e.s.store
		e.s.mu.Unlock()
		if store != nil {
			listed, err := store.ListTasks(ctx)
			if err != nil {
				return nil, err
			}
			for _, t := range listed {
				add(t.ID)
			}
		} else {
			for _, t := range e.s.ListTasks() {
				add(t.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// noteHealthKnown remembers when this holder first saw a task with no
// health row, and forgets a task that gained a row or left the list.
// The returned map is a copy for this pass.
func (e *Evaluator) noteHealthKnown(ids []string, haveRow map[string]bool, now time.Time) map[string]time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.healthKnown == nil {
		e.healthKnown = map[string]time.Time{}
	}
	keep := map[string]bool{}
	for _, id := range ids {
		if haveRow[id] {
			delete(e.healthKnown, id)
			continue
		}
		keep[id] = true
		if _, ok := e.healthKnown[id]; !ok {
			e.healthKnown[id] = now
		}
	}
	for id := range e.healthKnown {
		if !keep[id] {
			delete(e.healthKnown, id)
		}
	}
	out := make(map[string]time.Time, len(e.healthKnown))
	for id, at := range e.healthKnown {
		out[id] = at
	}
	return out
}

func (e *Evaluator) shouldSkipStaleSweep(now time.Time, staleAfter time.Duration) bool {
	sweep := e.cfg.Sweep
	if sweep <= 0 {
		sweep = time.Minute
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.staleGrace.errSince.IsZero() {
		outage := e.cfg.Now().After(e.staleGrace.errSince)
		e.staleGrace.errSince = time.Time{}
		if outage {
			e.staleGrace.graceUntil = now.Add(sweep)
			e.staleGrace.lastAt = now
			return true
		}
	}
	if !e.staleGrace.graceUntil.IsZero() && now.Before(e.staleGrace.graceUntil) {
		e.staleGrace.lastAt = now
		return true
	}
	if e.staleGrace.hadFreshRow && !e.staleGrace.lastAt.IsZero() && staleAfter > 0 && now.Sub(e.staleGrace.lastAt) >= staleAfter {
		e.staleGrace.graceUntil = now.Add(sweep)
		e.staleGrace.lastAt = now
		return true
	}
	e.staleGrace.graceUntil = time.Time{}
	return false
}

func (e *Evaluator) noteStaleSuccess(now time.Time, hadFresh bool) {
	e.mu.Lock()
	e.staleGrace.lastAt = now
	e.staleGrace.hadFreshRow = hadFresh
	e.mu.Unlock()
}

func (e *Evaluator) noteStaleRead(err error) {
	e.mu.Lock()
	if e.staleGrace.errSince.IsZero() {
		e.staleGrace.errSince = e.cfg.Now()
	}
	e.mu.Unlock()
	if e.s != nil {
		e.s.noteMetaReach(err, false)
	}
}
