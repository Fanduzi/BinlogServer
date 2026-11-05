// Package main drives the ADR 0009 §6 write load: a paced mix of DML on
// soak.t plus occasional DDL on scratch tables, at a target committed-TPS
// rate, for a bounded wall-clock window.
// input: -dsn, -tps, -conns, -maxrows, -ddl_every, -until unix ts
// output: transaction counts, redacted failure categories and throughput
// pos: scripts/soak load generator; the orchestrator runs it on the host
// against the published source port, and the verdict reads its totals
// note: if this file changes, update this header and scripts/soak/README.md.
package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

var (
	dsn      = flag.String("dsn", "", "source DSN, e.g. root:root@tcp(127.0.0.1:33306)/soak")
	tps      = flag.Int("tps", 500, "target committed transactions per second")
	conns    = flag.Int("conns", 16, "writer connections")
	maxRows  = flag.Int("maxrows", 100000, "trim soak.t back to this many rows")
	ddlEvery = flag.Duration("ddl_every", 45*time.Second, "DDL interval on soak.ddl_* scratch tables")
	until    = flag.Int64("until", 0, "unix timestamp to stop at (0 = run until killed)")
)

var committed, failed atomic.Int64

type failureCounts struct {
	mu     sync.Mutex
	counts map[string]uint64
}

func (c *failureCounts) record(err error) {
	if err == nil {
		return
	}
	var mysqlErr *mysql.MySQLError
	var netErr net.Error
	category := "other"
	switch {
	case errors.As(err, &mysqlErr):
		category = fmt.Sprintf("mysql_%d", mysqlErr.Number)
	case errors.Is(err, context.DeadlineExceeded):
		category = "timeout"
	case errors.Is(err, context.Canceled):
		category = "canceled"
	case errors.Is(err, sql.ErrNoRows):
		category = "no_rows"
	case errors.Is(err, driver.ErrBadConn):
		category = "bad_connection"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		category = "connection_closed"
	case errors.As(err, &netErr):
		if netErr.Timeout() {
			category = "timeout"
		} else {
			category = "network"
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = make(map[string]uint64)
	}
	c.counts[category]++
}

func (c *failureCounts) summary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.counts))
	for key := range c.counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, c.counts[key]))
	}
	return strings.Join(parts, " ")
}

func writeFailures(w io.Writer, counts *failureCounts) {
	if summary := counts.summary(); summary != "" {
		fmt.Fprintf(w, "[load-errors] %s\n", summary)
	}
}

func main() {
	flag.Parse()
	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "-dsn is required")
		os.Exit(2)
	}
	db, err := sql.Open("mysql", *dsn+"?multiStatements=false&timeout=10s")
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	db.SetMaxOpenConns(*conns + 4)
	db.SetConnMaxLifetime(time.Minute)
	must(db, "CREATE DATABASE IF NOT EXISTS soak")
	must(db, "CREATE TABLE IF NOT EXISTS soak.t (id BIGINT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(200), u BIGINT, KEY(u)) ENGINE=InnoDB")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for *until == 0 || time.Now().Unix() < *until {
			time.Sleep(time.Second)
		}
		cancel()
	}()

	// Shared pacer: every txn takes the next tick interval nanoseconds out.
	var tick atomic.Int64
	tick.Store(time.Now().UnixNano())
	interval := int64(time.Second) / int64(*tps)
	waitTick := func() {
		next := tick.Add(interval)
		if d := time.Until(time.Unix(0, next)); d > 0 {
			time.Sleep(d)
		}
	}

	var wg sync.WaitGroup
	var failures failureCounts
	for i := 0; i < *conns; i++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for ctx.Err() == nil {
				waitTick()
				if ctx.Err() != nil {
					return
				}
				if err := oneTxn(db, r); err != nil {
					failures.record(err)
					failed.Add(1)
					select {
					case <-ctx.Done():
						return
					case <-time.After(200 * time.Millisecond):
					}
					continue
				}
				committed.Add(1)
			}
		}(time.Now().UnixNano() + int64(i))
	}

	// DDL on scratch tables only: it must not touch soak.t so the snapshot's
	// LOCK TABLES t READ stays consistent with the recorded checksum.
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(*ddlEvery):
			}
			n++
			if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS soak.ddl_%d (id INT PRIMARY KEY)", n%8)); err == nil {
				_, _ = db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS soak.ddl_%d", n%8))
			}
		}
	}()

	// Trim: keep soak.t bounded so CHECKSUM TABLE snapshots stay fast.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			var maxID sql.NullInt64
			if err := db.QueryRowContext(ctx, "SELECT MAX(id) FROM soak.t").Scan(&maxID); err == nil && maxID.Valid {
				_, _ = db.ExecContext(ctx, "DELETE FROM soak.t WHERE id < ?", maxID.Int64-int64(*maxRows))
			}
		}
	}()

	start := time.Now()
	go func() {
		last := int64(0)
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			now := committed.Load()
			fmt.Printf("[load] committed=%d failed=%d rate=%.0f tps\n", now, failed.Load(), float64(now-last)/10)
			writeFailures(os.Stdout, &failures)
			last = now
		}
	}()

	wg.Wait()
	elapsed := time.Since(start).Seconds()
	writeFailures(os.Stdout, &failures)
	fmt.Printf("[load] done committed=%d failed=%d elapsed=%.0fs avg=%.0f tps\n",
		committed.Load(), failed.Load(), elapsed, float64(committed.Load())/elapsed)
}

func must(db *sql.DB, q string) {
	if _, err := db.Exec(q); err != nil && !strings.Contains(err.Error(), "exists") {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
}

func oneTxn(db *sql.DB, r *rand.Rand) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	switch n := r.Intn(100); {
	case n < 55:
		for i := 0; i < 5; i++ {
			if _, err := tx.Exec("INSERT INTO soak.t(v,u) VALUES (?,?)", strings.Repeat("x", 120), r.Int63()); err != nil {
				return err
			}
		}
	case n < 80:
		var maxID sql.NullInt64
		if err := tx.QueryRow("SELECT MAX(id) FROM soak.t").Scan(&maxID); err != nil {
			return err
		}
		if !maxID.Valid || maxID.Int64 <= 0 {
			return sql.ErrNoRows
		}
		window := min(maxID.Int64, int64(*maxRows))
		if window < 1 {
			window = maxID.Int64
		}
		start := maxID.Int64 - window + 1 + r.Int63n(window)
		var selected int64
		if err := tx.QueryRow("SELECT id FROM soak.t WHERE id >= ? ORDER BY id LIMIT 1", start).Scan(&selected); err != nil {
			return err
		}
		end := selected + min(int64(9), maxID.Int64-selected)
		result, err := tx.Exec("UPDATE soak.t SET v=CONCAT(v,'.') WHERE id BETWEEN ? AND ?", selected, end)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return sql.ErrNoRows
		}
	case n < 95:
		var maxID sql.NullInt64
		if err := tx.QueryRow("SELECT MAX(id) FROM soak.t").Scan(&maxID); err != nil {
			return err
		}
		if !maxID.Valid || maxID.Int64 <= 0 {
			return sql.ErrNoRows
		}
		start := maxID.Int64 - r.Int63n(min(maxID.Int64, int64(*maxRows))) - 10
		if start < 1 {
			start = 1
		}
		var id sql.NullInt64
		if err := tx.QueryRow("SELECT id FROM soak.t WHERE id >= ? ORDER BY id LIMIT 1", start).Scan(&id); err != nil {
			return err
		}
		result, err := tx.Exec("DELETE FROM soak.t WHERE id >= ? ORDER BY id LIMIT 10", id.Int64)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return sql.ErrNoRows
		}
	default:
		if _, err := tx.Exec("INSERT INTO soak.t(v,u) VALUES (?,?)", fmt.Sprintf("marker-%d", r.Int63n(1e9)), r.Int63()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
