package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"binlog_server/internal/tasks"
)

func TestTaskAPI_ReplayWarnsOnMissingLocalNonUploadedSegment(t *testing.T) {
	dir := t.TempDir()
	store := newFakeFileStore()
	sched := tasks.NewScheduler(tasks.WithFileStore(store), tasks.WithDataDir(dir))
	task, err := sched.CreateTask("cluster-a", "cluster-a")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskDir := filepath.Join(dir, task.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	seg1 := filepath.Join(taskDir, "mysql-bin.000001")
	seg2 := filepath.Join(taskDir, "mysql-bin.000002")
	seg3 := filepath.Join(taskDir, "mysql-bin.000003")
	if err := os.WriteFile(seg1, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatalf("WriteFile seg1: %v", err)
	}

	store.files[task.ID] = []tasks.BinlogFile{
		{TaskID: task.ID, FileName: "mysql-bin.000001", FilePath: seg1, State: "SEALED", UploadState: "LOCAL_ONLY"},
		{TaskID: task.ID, FileName: "mysql-bin.000002", FilePath: seg2, State: "SEALED", UploadState: "LOCAL_ONLY"},
		{TaskID: task.ID, FileName: "mysql-bin.000003", FilePath: seg3, State: "SEALED", UploadState: "UPLOADED", ObjectKey: "prefix/cluster-a/uuid/mysql-bin.000003"},
	}

	handler := NewServer(sched)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/"+task.ID+"/replay", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /replay status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body tasks.ReplaySet
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode replay body: %v", err)
	}
	if len(body.Paths) != 3 {
		t.Fatalf("expected all 3 paths kept intact, got %v", body.Paths)
	}
	if len(body.Locations) != 3 || body.Locations[0] != "local" || body.Locations[1] != "" || body.Locations[2] != "bucket" {
		t.Fatalf("unexpected locations %v", body.Locations)
	}
	if !strings.Contains(body.Warning, "mysql-bin.000002") {
		t.Fatalf("expected warning naming missing segment mysql-bin.000002, got %q", body.Warning)
	}
	if strings.Contains(body.Warning, "mysql-bin.000001") || strings.Contains(body.Warning, "mysql-bin.000003") {
		t.Fatalf("warning should not flag present local or uploaded bucket segments: %q", body.Warning)
	}

	// Once the missing file is restored on disk, the warning clears.
	if err := os.WriteFile(seg2, []byte{0xfe, 'b', 'i', 'n'}, 0o644); err != nil {
		t.Fatalf("WriteFile seg2: %v", err)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/tasks/"+task.ID+"/replay", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /replay after restore status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var body2 tasks.ReplaySet
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatalf("decode replay body2: %v", err)
	}
	if body2.Warning != "" {
		t.Fatalf("expected empty warning once missing segment is restored, got %q", body2.Warning)
	}
}
