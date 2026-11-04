// Package replication provides module-level functionality for replication.
// input: a metadata-backed Runner, scripted commits/rotate, real fsync and a controlled uploader
// output: proof that a committed post-rotate checkpoint advances while an upload is held, with durable pending intent before the upload
// pos: metadata-backed upload/capture independence regression through the actual Runner interface
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

type stallUploadGate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	catalog *stallCatalog
}

func (g *stallUploadGate) UploadFile(ctx context.Context, _, path, _ string) error {
	if g.catalog != nil {
		g.catalog.mu.Lock()
		row, ok := g.catalog.rows[path]
		g.catalog.mu.Unlock()
		if !ok || row.State != "SEALED" || row.UploadState != "UPLOAD_FAILED" {
			return fmt.Errorf("upload began without a sealed pending catalog row")
		}
	}
	g.once.Do(func() { close(g.started) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type stallCatalog struct {
	mu   sync.Mutex
	rows map[string]tasks.BinlogFile
}

func (s *stallCatalog) UpsertBinlogFile(_ context.Context, row tasks.BinlogFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = make(map[string]tasks.BinlogFile)
	}
	s.rows[row.FilePath] = row
	return nil
}

type stallSyncFile struct {
	*os.File
	afterSync func() error
}

func (f *stallSyncFile) Sync() error {
	if err := f.File.Sync(); err != nil {
		return err
	}
	return f.afterSync()
}

func stallObserved(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func stallRawEvent(kind goreplication.EventType, pos uint32, payload []byte) *goreplication.BinlogEvent {
	raw := make([]byte, 19+len(payload))
	binary.LittleEndian.PutUint32(raw[0:4], uint32(time.Now().Unix()))
	raw[4] = byte(kind)
	binary.LittleEndian.PutUint32(raw[5:9], 1)
	binary.LittleEndian.PutUint32(raw[9:13], uint32(len(raw)))
	binary.LittleEndian.PutUint32(raw[13:17], pos)
	copy(raw[19:], payload)
	return &goreplication.BinlogEvent{
		Header: &goreplication.EventHeader{EventType: kind, LogPos: pos,
			EventSize: uint32(len(raw)), Timestamp: binary.LittleEndian.Uint32(raw[0:4])},
		RawData: raw,
	}
}

func TestRun_UploadCannotPinMetadataCheckpoint(t *testing.T) {
	for _, mode := range []string{"no_upload", "upload_ready", "upload_blocked"} {
		t.Run(mode, func(t *testing.T) {
			const oldName, nextName = "mysql-bin.000001", "mysql-bin.000002"
			const commitPos = uint32(4 + 19 + 8)
			dir := t.TempDir()
			postRead, postSync, postCheckpoint := make(chan struct{}), make(chan struct{}), make(chan struct{})
			nextOpened, nextCheckpoint := make(chan struct{}), make(chan struct{})
			var syncOnce, checkpointOnce, openOnce, nextOnce sync.Once
			catalog := &stallCatalog{}
			gate := &stallUploadGate{started: make(chan struct{}), release: make(chan struct{}), catalog: catalog}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate.release) }) }
			if mode != "upload_blocked" {
				release()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			payload := make([]byte, 8)
			binary.LittleEndian.PutUint64(payload, 1)
			oldCommit := stallRawEvent(goreplication.XID_EVENT, commitPos, payload)
			oldCommit.Event = &goreplication.XIDEvent{XID: 1}
			rotateBody := make([]byte, 8+len(nextName))
			binary.LittleEndian.PutUint64(rotateBody, 4)
			copy(rotateBody[8:], nextName)
			rotate := stallRawEvent(goreplication.ROTATE_EVENT,
				commitPos+uint32(19+len(rotateBody)), rotateBody)
			rotate.Event = &goreplication.RotateEvent{Position: 4, NextLogName: []byte(nextName)}
			postCommit := stallRawEvent(goreplication.XID_EVENT, commitPos, payload)
			postCommit.Event = &goreplication.XIDEvent{XID: 2}
			heartbeat := &goreplication.BinlogEvent{Header: &goreplication.EventHeader{
				EventType: goreplication.HEARTBEAT_EVENT, LogPos: commitPos}}
			stream := &fakeStreamer{results: []streamResult{
				{event: oldCommit}, {event: rotate}, {event: postCommit},
				{event: heartbeat}, {err: context.Canceled},
			}}
			stream.onCall = func(call int) {
				if call == 3 {
					if mode != "no_upload" {
						select {
						case <-gate.started:
						case <-ctx.Done():
							return
						}
					}
					close(postRead)
				}
				if call == 5 {
					stream.blockUntilCtx = true
				}
			}
			store := &fakeRunnerCheckpointStore{onUpsert: func(cp binlog.Checkpoint) error {
				if cp.File == nextName && cp.Pos == 4 {
					nextOnce.Do(func() { close(nextCheckpoint) })
				}
				if cp.File == nextName && cp.Pos == commitPos {
					if !stallObserved(postRead) || !stallObserved(postSync) {
						return fmt.Errorf("checkpoint ahead of read/fsync")
					}
					checkpointOnce.Do(func() { close(postCheckpoint) })
				}
				return nil
			}}
			runner := &MySQLRunner{
				dataDir: dir, checkpointStore: store, fileMetaStore: catalog,
				fetcher: &fakeSourceMetaFetcher{serverUUID: phaseUUID,
					status: MasterStatus{File: nextName, Pos: commitPos}},
				newSyncer: func(goreplication.BinlogSyncerConfig) binlogSyncer {
					return &fakeSyncer{streamer: stream}
				},
				writerOpener: func(task tasks.Task, name string, pos uint32) (io.Closer, *binlog.Writer, string, error) {
					taskDir := filepath.Join(dir, task.ID)
					if err := os.MkdirAll(taskDir, 0o700); err != nil {
						return nil, nil, "", err
					}
					path := filepath.Join(taskDir, openFileName(name, task.Epoch))
					f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
					if err != nil {
						return nil, nil, "", err
					}
					if _, err := f.Write(binlogMagic); err != nil {
						_ = f.Close()
						return nil, nil, "", err
					}
					probe := &stallSyncFile{File: f, afterSync: func() error {
						info, err := f.Stat()
						if err == nil && name == nextName && info.Size() >= int64(commitPos) {
							syncOnce.Do(func() { close(postSync) })
						}
						return err
					}}
					if name == nextName {
						openOnce.Do(func() { close(nextOpened) })
					}
					return f, binlog.NewWriter(probe, binlog.Checkpoint{File: name, Pos: pos}), path, nil
				},
			}
			if mode != "no_upload" {
				WithUploader(gate, "diagnostic")(runner)
				WithUploadTimeout(10 * time.Second)(runner)
			}
			done := make(chan error, 1)
			go func() {
				done <- runner.Run(ctx, newRunnerTask(tasks.StartConfig{
					Mode: tasks.StartModeFilePos, File: oldName, Pos: 4}))
			}()
			joined := false
			defer func() {
				release()
				cancel()
				if !joined {
					select {
					case <-done:
					case <-time.After(6 * time.Second):
						t.Error("diagnostic Run did not join")
					}
				}
			}()
			if mode != "no_upload" {
				select {
				case <-gate.started:
				case err := <-done:
					joined = true
					t.Fatalf("Run ended before uploader boundary: %v", err)
				case <-ctx.Done():
					t.Fatal("uploader boundary not reached")
				}
			}
			advancedBeforeRelease := false
			select {
			case <-postCheckpoint:
				advancedBeforeRelease = true
			case <-time.After(time.Second):
			}
			t.Logf("before release: opened=%v next_checkpoint4=%v read=%v fsync=%v post_checkpoint=%v",
				stallObserved(nextOpened), stallObserved(nextCheckpoint), stallObserved(postRead),
				stallObserved(postSync), stallObserved(postCheckpoint))
			release()
			select {
			case <-postCheckpoint:
			case <-ctx.Done():
				t.Fatal("post-rotate checkpoint did not advance even after upload release")
			}
			cancel()
			select {
			case err := <-done:
				joined = true
				if err != nil {
					t.Fatalf("Run failed after release: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Run did not finish after upload release")
			}
			if !stallObserved(postRead) || !stallObserved(postSync) || !stallObserved(postCheckpoint) {
				t.Fatal("fixture did not read, really fsync and publish post-rotate commit even after release")
			}
			t.Log("after release: post read=true fsync=true checkpoint=true; Run joined")
			if !advancedBeforeRelease {
				t.Error("best-effort upload blocked post-rotate source read/fsync/checkpoint until release")
			}
		})
	}
}
