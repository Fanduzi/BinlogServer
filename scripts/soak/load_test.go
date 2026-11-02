// Package main tests the soak load generator's failure diagnostics.
// input: simulated MySQL, connection, timeout and unknown transaction errors
// output: stable, bounded failure categories without SQL text or credentials
// pos: offline regression for the host-side soak load generator
// note: if this file changes, update this header and scripts/soak/README.md.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

func TestTransactionFailureCountsMySQLCodeWithoutMessage(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mysqlErr := &mysql.MySQLError{Number: 1213, Message: "sensitive query and credentials"}
	mock.ExpectBegin().WillReturnError(fmt.Errorf("wrapped: %w", mysqlErr))

	err = oneTxn(db, rand.New(rand.NewSource(1)))
	if err == nil {
		t.Fatal("expected transaction failure")
	}
	var counts failureCounts
	counts.record(err)
	if got := counts.summary(); got != "mysql_1213=1" {
		t.Fatalf("got %q; want mysql_1213 count without error message", got)
	}
	var output bytes.Buffer
	writeFailures(&output, &counts)
	if got := output.String(); got != "[load-errors] mysql_1213=1\n" {
		t.Fatalf("got report %q; want a redacted MySQL error count", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestFailureCategories(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{driver.ErrBadConn, "bad_connection=1"},
		{context.Canceled, "canceled=1"},
		{sql.ErrNoRows, "no_rows=1"},
		{io.ErrUnexpectedEOF, "connection_closed=1"},
		{&net.DNSError{Err: "sensitive host", IsTimeout: true}, "timeout=1"},
		{&net.DNSError{Err: "sensitive host"}, "network=1"},
	}
	for _, tt := range tests {
		var counts failureCounts
		counts.record(tt.err)
		if got := counts.summary(); got != tt.want {
			t.Errorf("got %q; want %q", got, tt.want)
		}
	}
	var empty failureCounts
	empty.record(nil)
	if got := empty.summary(); got != "" {
		t.Errorf("nil error counted: %q", got)
	}
}

func updateSeed() int64 {
	var seed int64
	for seed = 1; ; seed++ {
		roll := rand.New(rand.NewSource(seed)).Intn(100)
		if roll >= 55 && roll < 80 {
			return seed
		}
	}
}

func TestUpdateUsesBoundedPrimaryKeyRange(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	seed := updateSeed()
	predict := rand.New(rand.NewSource(seed))
	predict.Intn(100)
	const maxID = int64(250000)
	start := maxID - int64(*maxRows) + 1 + predict.Int63n(int64(*maxRows))
	selected := start + min(int64(2), maxID-start)
	end := selected + min(int64(9), maxID-selected)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT MAX(id) FROM soak.t")).
		WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(maxID))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM soak.t WHERE id >= ? ORDER BY id LIMIT 1")).
		WithArgs(start).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(selected))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE soak.t SET v=CONCAT(v,'.') WHERE id BETWEEN ? AND ?")).
		WithArgs(selected, end).WillReturnResult(sqlmock.NewResult(0, end-selected+1))
	mock.ExpectCommit()
	if err := oneTxn(db, rand.New(rand.NewSource(seed))); err != nil {
		t.Fatalf("bounded update transaction: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateHandlesEmptyOrUnboundedWindow(t *testing.T) {
	for _, tt := range []struct {
		name    string
		maxID   any
		maxRows int
	}{
		{"empty table", nil, 100000},
		{"zero row window", int64(5), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldMaxRows := *maxRows
			*maxRows = tt.maxRows
			defer func() { *maxRows = oldMaxRows }()
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta("SELECT MAX(id) FROM soak.t")).
				WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(tt.maxID))
			if tt.maxID != nil {
				predict := rand.New(rand.NewSource(updateSeed()))
				predict.Intn(100)
				start := int64(1) + predict.Int63n(5)
				mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM soak.t WHERE id >= ? ORDER BY id LIMIT 1")).
					WithArgs(start).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(start))
				mock.ExpectExec(regexp.QuoteMeta("UPDATE soak.t SET v=CONCAT(v,'.') WHERE id BETWEEN ? AND ?")).
					WithArgs(start, int64(5)).WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			err = oneTxn(db, rand.New(rand.NewSource(updateSeed())))
			if tt.maxID == nil {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("empty table: got %v; want sql.ErrNoRows", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpdateDoesNotCommitWhenSelectedRowsDisappear(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	predict := rand.New(rand.NewSource(updateSeed()))
	predict.Intn(100)
	start := int64(1) + predict.Int63n(10)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT MAX(id) FROM soak.t")).
		WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(10))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM soak.t WHERE id >= ? ORDER BY id LIMIT 1")).
		WithArgs(start).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(10))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE soak.t SET v=CONCAT(v,'.') WHERE id BETWEEN ? AND ?")).
		WithArgs(int64(10), int64(10)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	err = oneTxn(db, rand.New(rand.NewSource(updateSeed())))
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("got %v; want no-row update failure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRequiresRowsToBeRemoved(t *testing.T) {
	var seed int64
	for seed = 1; ; seed++ {
		roll := rand.New(rand.NewSource(seed)).Intn(100)
		if roll >= 80 && roll < 95 {
			break
		}
	}
	for _, tt := range []struct {
		name    string
		minID   any
		removed int64
	}{
		{"empty table", nil, 0},
		{"concurrent deletion", int64(10), 0},
		{"deleted rows", int64(10), 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta("SELECT MIN(id) FROM soak.t")).
				WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(tt.minID))
			if tt.minID != nil {
				mock.ExpectExec(regexp.QuoteMeta("DELETE FROM soak.t WHERE id >= ? ORDER BY id LIMIT 10")).
					WithArgs(int64(10)).WillReturnResult(sqlmock.NewResult(0, tt.removed))
			}
			if tt.removed == 0 {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
			}
			err = oneTxn(db, rand.New(rand.NewSource(seed)))
			if tt.removed == 0 {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("empty deletion: got %v; want sql.ErrNoRows", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFailureCountsAreConcurrentAndRedacted(t *testing.T) {
	var counts failureCounts
	errorsToRecord := []error{
		&mysql.MySQLError{Number: 1213, Message: "private SQL"},
		fmt.Errorf("wrapped EOF: %w", io.EOF),
		context.DeadlineExceeded,
		errors.New("credential in unknown error"),
	}
	var wg sync.WaitGroup
	for _, err := range errorsToRecord {
		wg.Add(1)
		go func(err error) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				counts.record(err)
			}
		}(err)
	}
	wg.Wait()
	want := "connection_closed=100 mysql_1213=100 other=100 timeout=100"
	if got := counts.summary(); got != want || strings.Contains(got, "credential") {
		t.Fatalf("got %q; want %q", got, want)
	}
}
