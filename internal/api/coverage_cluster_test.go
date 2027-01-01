package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"binlog_server/internal/tasks"
)

type apiClusterStore struct {
	tasksByID  map[string]tasks.Task
	heartbeats []tasks.WorkerHeartbeat
	owners     map[string]string
}

func (s *apiClusterStore) UpsertTask(_ context.Context, task tasks.Task) error {
	s.tasksByID[task.ID] = task
	return nil
}

func (s *apiClusterStore) GetTask(_ context.Context, id string) (tasks.Task, error) {
	t, ok := s.tasksByID[id]
	if !ok {
		return tasks.Task{}, tasks.ErrTaskNotFound
	}
	return t, nil
}

func (s *apiClusterStore) ListTasks(_ context.Context) ([]tasks.Task, error) {
	out := make([]tasks.Task, 0, len(s.tasksByID))
	for _, t := range s.tasksByID {
		out = append(out, t)
	}
	return out, nil
}

func (s *apiClusterStore) ListTasksPage(_ context.Context, filter tasks.TaskListFilter) ([]tasks.Task, int, error) {
	all, _ := s.ListTasks(context.Background())
	page, total := tasks.PageTasks(all, filter)
	return page, total, nil
}

func (s *apiClusterStore) ListStartingUnownedTasks(_ context.Context) ([]tasks.Task, error) {
	return nil, nil
}

func (s *apiClusterStore) DeleteTask(_ context.Context, id string) error {
	delete(s.tasksByID, id)
	return nil
}

func (s *apiClusterStore) ListWorkerHeartbeats(_ context.Context, _ int) ([]tasks.WorkerHeartbeat, error) {
	return append([]tasks.WorkerHeartbeat(nil), s.heartbeats...), nil
}

func (s *apiClusterStore) ChainOwner(_ context.Context, taskID string) (string, error) {
	return s.owners[taskID], nil
}

type apiClusterFileStore struct {
	byTask map[string][]tasks.BinlogFile
}

func (f *apiClusterFileStore) UpsertBinlogFile(_ context.Context, _ tasks.BinlogFile) error {
	return nil
}

func (f *apiClusterFileStore) ListBinlogFiles(_ context.Context, taskID string, _ int) ([]tasks.BinlogFile, error) {
	return append([]tasks.BinlogFile(nil), f.byTask[taskID]...), nil
}

type apiClusterObjects struct {
	data map[string][]byte
}

func (o *apiClusterObjects) UploadFile(_ context.Context, _, _, _ string) error { return nil }

func (o *apiClusterObjects) OpenObject(_ context.Context, key string) (io.ReadCloser, int64, error) {
	b, ok := o.data[key]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	cp := append([]byte(nil), b...)
	return io.NopCloser(bytes.NewReader(cp)), int64(len(cp)), nil
}

func TestTaskAPI_CoverageAndRestorePlanClusterPerNode(t *testing.T) {
	seg1 := coverageGTIDSegment(t, "2024-01-02 00:00:00", "2024-01-02 00:00:10")
	sum1 := sha256.Sum256(seg1)
	key1 := "prefix/1/mysql-bin.000001"

	store := &apiClusterStore{
		tasksByID: map[string]tasks.Task{
			"1": {
				ID: "1", Name: "cluster-mysql", ClusterKey: "cluster-mysql",
				State: tasks.StateRunning, DesiredRun: tasks.TaskDesiredRun,
				OwnerWorkerID: "worker-1", Epoch: 2,
				Source: tasks.SourceConfig{Host: "10.1.2.3", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
			},
		},
		heartbeats: []tasks.WorkerHeartbeat{{
			WorkerID: "worker-1", Status: "OFFLINE", LastSeenAt: time.Now().UTC().Add(-time.Minute),
		}},
		owners: map[string]string{"1": "worker-1"},
	}
	files := &apiClusterFileStore{
		byTask: map[string][]tasks.BinlogFile{
			"1": {
				{
					TaskID: "1", FileName: "mysql-bin.000001", FilePath: "/worker-1/1/mysql-bin.000001",
					State: "SEALED", SizeBytes: int64(len(seg1)), SHA256: hex.EncodeToString(sum1[:]),
					UploadState: "UPLOADED", Checksum: tasks.ChecksumMatch, ObjectKey: key1,
				},
				{
					TaskID: "1", FileName: "mysql-bin.000002", FilePath: "/worker-1/1/mysql-bin.000002.open.e2",
					Epoch: 2, State: "OPEN", SizeBytes: 128, UploadState: "LOCAL_ONLY",
				},
			},
		},
	}
	objs := &apiClusterObjects{data: map[string][]byte{key1: seg1}}

	s := tasks.NewScheduler(
		tasks.WithDataDir(t.TempDir()),
		tasks.WithStore(store),
		tasks.WithFileStore(files),
		tasks.WithFileUploader(objs),
		tasks.WithClusterMode(),
		tasks.WithStorageMode("per_node"),
	)
	handler := NewServer(s)

	// Task coverage on uploaded GTID succeeds with HTTP 200 and surfaces the unreachable tail break.
	hit := coverageJSON(t, handler, http.MethodGet, "/api/tasks/1/coverage?gtid="+coverageUUID+":1", nil)
	if hit["covered"] != true {
		t.Fatalf("expected covered=true for uploaded GTID, got %#v", hit)
	}
	breaks := hit["window"].(map[string]any)["breaks"].([]any)
	if len(breaks) != 1 || !strings.Contains(breaks[0].(map[string]any)["reason"].(string), "unreachable worker worker-1") {
		t.Fatalf("expected unreachable worker tail break, got %#v", breaks)
	}

	// Fleet-wide source coverage works in cluster mode without in-memory task seeding.
	fleet := coverageJSON(t, handler, http.MethodGet, "/api/coverage?source=10.1.2.3:3306&at=2024-01-02%2000:00:10", nil)
	items := fleet["tasks"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["coverage"].(map[string]any)["covered"] != true {
		t.Fatalf("expected fleet coverage hit, got %#v", fleet)
	}

	// Point past uploaded prefix truthfully reports uncovered with unreachable worker break (not 501).
	past := coverageJSON(t, handler, http.MethodGet, "/api/tasks/1/coverage?at=2024-01-02%2000:05:00", nil)
	if past["covered"] != false || !strings.Contains(past["reason"].(string), "unreachable worker worker-1") {
		t.Fatalf("expected uncovered tail reason, got %#v", past)
	}

	// Restore plan returns HTTP 200 with green window/checksum and yellow local_tail warning.
	plan := coverageJSON(t, handler, http.MethodPost, "/api/tasks/1/restore-plan", strings.NewReader(`{"latest":true}`))
	if resultOf(t, plan, "window") != "green" || resultOf(t, plan, "checksum") != "green" || resultOf(t, plan, "local_tail") != "yellow" {
		t.Fatalf("unexpected prechecks %#v", plan["prechecks"])
	}
	if !strings.Contains(describe(t, plan, "local_tail"), "unreachable worker worker-1") {
		t.Fatalf("expected local_tail precheck naming unreachable worker-1: %#v", plan["prechecks"])
	}
}
