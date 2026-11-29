package app

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"

	"binlog_server/internal/config"
)

func TestOpenMetaStoreForRun_RetriesTransientThenSucceeds(t *testing.T) {
	store := &fakeAppMetaStore{}
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		if calls.Add(1) < 3 {
			return nil, fmt.Errorf("meta.tls: session timeout flavor: %w", mysqlDriver.ErrInvalidConn)
		}
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	got, err := openMetaStoreForRun(context.Background(), config.Config{})
	if err != nil || got != store {
		t.Fatalf("openMetaStoreForRun = (%v, %v), want the recovered store", got, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("factory calls = %d, want 3 (2 transient failures then success)", calls.Load())
	}
}

func TestOpenMetaStoreForRun_PermanentErrorFailsFast(t *testing.T) {
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		if calls.Add(1) > 1 {
			t.Fatal("retried a permanent authentication failure")
		}
		return nil, fmt.Errorf("meta.tls: session timeout flavor: %w", &mysqlDriver.MySQLError{
			Number: 1045, SQLState: [5]byte{'2', '8', '0', '0', '0'}, Message: "Access denied for user 'timeout'",
		})
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	got, err := openMetaStoreForRun(context.Background(), config.Config{})
	if err == nil || got != nil {
		t.Fatalf("openMetaStoreForRun = (%v, %v), want the auth error", got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("factory calls = %d, want 1 — permanent errors must not retry", calls.Load())
	}
}

func TestOpenMetaStoreForRun_TransientPastBudgetStillFails(t *testing.T) {
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		calls.Add(1)
		return nil, errors.New("dial tcp 127.0.0.1:3306: connect: connection refused")
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	restoreBudget := metaStoreOpenBudget
	metaStoreOpenBudget = 50 * time.Millisecond
	defer func() { metaStoreOpenBudget = restoreBudget }()

	got, err := openMetaStoreForRun(context.Background(), config.Config{})
	if err == nil || got != nil {
		t.Fatalf("openMetaStoreForRun = (%v, %v), want the last transient error after budget", got, err)
	}
	if calls.Load() < 1 {
		t.Fatalf("factory calls = %d, want >=1", calls.Load())
	}
}

func TestOpenMetaStoreForRun_CancelStopsBackoff(t *testing.T) {
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		calls.Add(1)
		return nil, errors.New("server has gone away")
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	got, err := openMetaStoreForRun(ctx, config.Config{})
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("openMetaStoreForRun = (%v, %v), want context cancellation", got, err)
	}
	if time.Since(start) > metaStoreOpenBudget {
		t.Fatal("cancelled context did not interrupt the retry backoff")
	}
}

func TestOpenMetaStoreForRun_BackoffRespectsBudget(t *testing.T) {
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		calls.Add(1)
		return nil, errors.New("dial tcp 127.0.0.1:3306: connect: connection refused")
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()
	restoreBudget := metaStoreOpenBudget
	metaStoreOpenBudget = 50 * time.Millisecond
	defer func() { metaStoreOpenBudget = restoreBudget }()

	start := time.Now()
	_, err := openMetaStoreForRun(context.Background(), config.Config{})
	if err == nil {
		t.Fatal("want the last transient error when the budget expires")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("backoff took %v for a 50ms budget", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("factory calls = %d, want no new attempt after the budget", calls.Load())
	}
}

func TestOpenMetaStoreForRun_AlreadyCanceledDoesNotOpen(t *testing.T) {
	var calls atomic.Int32
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		calls.Add(1)
		return &fakeAppMetaStore{}, nil
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store, err := openMetaStoreForRun(ctx, config.Config{})
	if store != nil || !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("open = (%v, %v), calls = %d; want cancellation without opening", store, err, calls.Load())
	}
}

type closeTrackingMetaStore struct {
	*fakeAppMetaStore
	closed atomic.Bool
}

func (s *closeTrackingMetaStore) Close() error {
	s.closed.Store(true)
	return nil
}

func TestOpenMetaStoreForRun_CanceledDuringOpenClosesStore(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &closeTrackingMetaStore{fakeAppMetaStore: &fakeAppMetaStore{}}
	restoreFactory := newAppMetaStoreForRun
	newAppMetaStoreForRun = func(config.Config) (appMetaStore, error) {
		cancel()
		return store, nil
	}
	defer func() { newAppMetaStoreForRun = restoreFactory }()

	got, err := openMetaStoreForRun(ctx, config.Config{})
	if got != nil || !errors.Is(err, context.Canceled) || !store.closed.Load() {
		t.Fatalf("open = (%v, %v), closed = %v; want cancellation and closed store", got, err, store.closed.Load())
	}
}
