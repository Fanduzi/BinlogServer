// Package main tests the soak load generator's failure diagnostics.
// input: simulated MySQL, connection, timeout and unknown transaction errors
// output: stable, bounded failure categories without SQL text or credentials
// pos: offline regression for the host-side soak load generator
// note: if this file changes, update this header and scripts/soak/README.md.
package main

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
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
