package tasks

import (
	"context"
	"log"
	"sync"
	"unicode/utf8"

	"binlog_server/internal/health"
	"binlog_server/internal/notify"
)

const maxUndeliveredNotifyEvents = 500

// HealthNotifier posts one batch. notify.Webhook is the implementation.
type HealthNotifier interface {
	Post(ctx context.Context, events []notify.Event) error
}

// notifyState dedups delivery for one process and bounds unsent backlog.
type notifyState struct {
	mu          sync.Mutex
	told        map[string]health.Status
	undelivered []notify.Event
}

func (e *Evaluator) publish(ctx context.Context, h health.TaskHealth, ts []health.Transition) {
	if e == nil || e.cfg.Notify == nil || h.TaskID == "" || e.notices == nil {
		return
	}
	n := e.notices
	n.mu.Lock()
	if n.told == nil {
		n.told = map[string]health.Status{}
	}
	var events []notify.Event
	prev := n.told[h.TaskID]
	if shouldTellHealth(prev, h.Status) {
		events = append(events, notify.Event{
			Type:     "health",
			TaskID:   h.TaskID,
			Status:   string(h.Status),
			Previous: string(prev),
			At:       h.EvaluatedAt,
		})
	}
	seen := map[string]bool{}
	for _, t := range ts {
		if t.Instance.Severity != health.Critical {
			continue
		}
		if t.Op != health.OpOpen && t.Op != health.OpClose && t.Op != health.OpEscalate {
			continue
		}
		key := t.TaskID + "\x00" + string(t.Kind) + "\x00" + t.Subject + "\x00" + string(t.Op)
		if seen[key] {
			continue
		}
		seen[key] = true
		events = append(events, notify.Event{
			Type:     "finding",
			TaskID:   t.TaskID,
			Kind:     string(t.Kind),
			Severity: string(t.Instance.Severity),
			Op:       string(t.Op),
			Subject:  t.Subject,
			Detail:   clipDetail(t.Instance.Detail),
			At:       t.At,
		})
	}
	n.told[h.TaskID] = h.Status
	if len(events) == 0 && len(n.undelivered) == 0 {
		n.mu.Unlock()
		return
	}
	batch := capNotifyEvents(append(append([]notify.Event(nil), n.undelivered...), events...))
	n.undelivered = nil
	n.mu.Unlock()

	if err := e.cfg.Notify.Post(ctx, batch); err != nil {
		n.mu.Lock()
		n.undelivered = capNotifyEvents(append(batch, n.undelivered...))
		n.mu.Unlock()
		log.Printf("health webhook task=%s: %v", h.TaskID, err)
	}
}

func capNotifyEvents(events []notify.Event) []notify.Event {
	if len(events) <= maxUndeliveredNotifyEvents {
		return events
	}
	return append([]notify.Event(nil), events[len(events)-maxUndeliveredNotifyEvents:]...)
}

func shouldTellHealth(prev, cur health.Status) bool {
	if cur == "" {
		return false
	}
	if prev == "" {
		return cur != health.StatusHealthy
	}
	return prev != cur
}

func clipDetail(s string) string {
	const limit = 1024
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
