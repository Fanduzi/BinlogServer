package meta

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMySQLTaskStore_ListEventsOrdersDelayedRejectedChronologically(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New returned error: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := newMySQLTaskStoreFromDB(db, 5*time.Second)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	// Row id=4 (TASK_START_REJECTED) was queued during read-only meta at t0+5s
	// and replayed after TASK_RUNNING (id=3, t0+30s). SQL returns DESC by id.
	rows := sqlmock.NewRows([]string{"task_id", "event_type", "message", "detail", "event_time", "event_seq"}).
		AddRow("1", "TASK_START_REJECTED", "start not recorded", "read-only", t0.Add(5*time.Second), int64(2)).
		AddRow("1", "TASK_RUNNING", "runner is running", "", t0.Add(30*time.Second), int64(3)).
		AddRow("1", "TASK_CREATED", "task created", "", t0, int64(1))
	mock.ExpectQuery(regexp.QuoteMeta(listTaskEventsSQL)).
		WithArgs("1", 200).
		WillReturnRows(rows)

	events, err := store.ListEvents(context.Background(), "1", 200)
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}
	want := []string{"TASK_CREATED", "TASK_START_REJECTED", "TASK_RUNNING"}
	for i, w := range want {
		if events[i].Type != w {
			t.Fatalf("events[%d].Type = %s, want %s (full order: %+v)", i, events[i].Type, w, events)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}
