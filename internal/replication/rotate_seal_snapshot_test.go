// Package replication provides module-level functionality for replication.
// input: an open segment whose SEALED catalog upsert parks mid-seal, and a reader polling under HoldChain
// output: proof that a rotate publishes the sealed rename and the SEALED catalog row inside one chain-lock hold
// pos: rotate ordering test for the h1run9 phantom SEGMENT_OVERLAP (catalog row naming X.open.eN beside sealed X)
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

// sealWatchMetaStore records catalog rows keyed by (file name, epoch) and
// parks the SEALED upsert so the test controls how long the rename has landed
// while the catalog still shows the open row — the h1run9 tear.
type sealWatchMetaStore struct {
	mu       sync.Mutex
	rows     map[string]tasks.BinlogFile
	sealSeen chan struct{}
	release  chan struct{}
}

func catalogRowKey(file string, epoch int64) string {
	return fmt.Sprintf("%s|%d", file, epoch)
}

func (s *sealWatchMetaStore) UpsertBinlogFile(_ context.Context, meta tasks.BinlogFile) error {
	if meta.State == "SEALED" {
		select {
		case <-s.sealSeen:
		default:
			close(s.sealSeen)
		}
		<-s.release
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]tasks.BinlogFile{}
	}
	s.rows[catalogRowKey(meta.FileName, meta.Epoch)] = meta
	return nil
}

// ListBinlogFiles feeds forEachCatalogPage (sealTarget and coveredByUploadedEpoch
// walk the catalog before sealing).
func (s *sealWatchMetaStore) ListBinlogFiles(context.Context, string, int) ([]tasks.BinlogFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tasks.BinlogFile, 0, len(s.rows))
	for _, m := range s.rows {
		out = append(out, m)
	}
	return out, nil
}

// openCopyRow reports whether the catalog row for (file, epoch) still names
// the open copy — the pre-seal state a torn snapshot would pair with the
// sealed file on disk.
func (s *sealWatchMetaStore) openCopyRow(file string, epoch int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[catalogRowKey(file, epoch)]
	return ok && strings.Contains(row.FilePath, ".open.")
}

// TestRotateSealDoesNotExposeOpenRowBesideSealedFile is the catalog/disk half
// of the h1run9 phantom SEGMENT_OVERLAP. The evaluator reads catalog rows and
// the directory inside one HoldChain, so a rotate must publish the rename and
// the SEALED row inside the same hold. Before the fix the seal upsert ran
// before the lock was taken: while it parked, a locked reader saw the OPEN row
// naming mysql-bin.000006.open.e7 beside the already-renamed mysql-bin.000006,
// which the chain detector pairs as an overlap.
func TestRotateSealDoesNotExposeOpenRowBesideSealedFile(t *testing.T) {
	dir := t.TempDir()
	const oldName, nextName = "mysql-bin.000006", "mysql-bin.000007"
	const epoch = int64(7)
	openPath := filepath.Join(dir, openFileName(oldName, epoch))
	body := append(append([]byte{}, binlogMagic...), make([]byte, 64)...)
	if err := os.WriteFile(openPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(openPath)
	if err != nil {
		t.Fatal(err)
	}
	sealedPath := filepath.Join(dir, oldName)

	store := &sealWatchMetaStore{
		rows: map[string]tasks.BinlogFile{
			catalogRowKey(oldName, epoch): {
				TaskID: "1", FileName: oldName, Epoch: epoch,
				FilePath: openPath, State: "OPEN",
			},
		},
		sealSeen: make(chan struct{}),
		release:  make(chan struct{}),
	}

	gate := tasks.NewScheduler()
	var sawTear atomic.Bool
	stopWatch := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			rel := gate.HoldChain("1")
			openRow := store.openCopyRow(oldName, epoch)
			_, statErr := os.Stat(sealedPath)
			rel()
			if openRow && statErr == nil {
				sawTear.Store(true)
			}
		}
	}()

	r := &MySQLRunner{
		chainGate:     gate,
		fileMetaStore: store,
		sealedHandler: func(context.Context, tasks.BinlogFile) error { return nil },
	}
	seg := &openSegment{
		r:        r,
		ctx:      context.Background(),
		task:     tasks.Task{ID: "1", ClusterKey: "ck", Epoch: epoch},
		session:  &sourceSession{dir: dir},
		executed: newExecutedGTID("mysql", ""),
		opener: func(task tasks.Task, fileName string, _ uint32) (io.Closer, *binlog.Writer, string, error) {
			path := filepath.Join(dir, openFileName(fileName, task.Epoch))
			f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				return nil, nil, "", err
			}
			if _, err := f.Write(binlogMagic); err != nil {
				f.Close()
				return nil, nil, "", err
			}
			return f, nil, path, nil
		},
		file: old,
		name: oldName,
		pos:  100,
		path: openPath,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- seg.rotate(0, nil, nextName, 4, true, "11111111-1111-1111-1111-111111111111")
	}()
	select {
	case <-store.sealSeen:
	case err := <-errCh:
		t.Fatalf("rotate ended before the seal upsert: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("seal upsert did not start")
	}
	// The SEALED upsert is parked mid-seal: the rename already landed and the
	// catalog still shows the open row. Give the watcher its window; after the
	// fix it stays blocked on HoldChain until the whole chain update is done.
	time.Sleep(50 * time.Millisecond)
	close(store.release)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	close(stopWatch)
	wg.Wait()
	if sawTear.Load() {
		t.Fatal("a reader holding HoldChain saw the open catalog row beside the sealed file (phantom SEGMENT_OVERLAP)")
	}
}
