package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"binlog_server/internal/taskrecords"
	"binlog_server/internal/tasks"
)

func TestTaskRecordRefusalsAre503(t *testing.T) {
	for name, err := range map[string]error{
		"locked":    fmt.Errorf("create %w: %w (wrong_key): detail", tasks.ErrTransitionNotRecorded, tasks.ErrTaskRecordsLocked),
		"not saved": fmt.Errorf("start %w: %w: no space left on device", tasks.ErrTransitionNotRecorded, tasks.ErrTaskRecordsNotSaved),
	} {
		for helper, write := range map[string]func(http.ResponseWriter, error){"writeTaskError": writeTaskError, "writeServerError": writeServerError} {
			rec := httptest.NewRecorder()
			write(rec, err)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s via %s: status %d, want 503", name, helper, rec.Code)
			}
			var body apiErrorBody
			if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Code != "TASK_RECORDS_UNAVAILABLE" || !strings.Contains(body.Error, "task records") {
				t.Fatalf("%s via %s: body %s", name, helper, rec.Body.String())
			}
		}
	}
	rec := httptest.NewRecorder()
	writeServerError(rec, errors.New("boom"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("other error: status %d, want 500", rec.Code)
	}
}

// toggledRecordFile is the standalone record whose save starts failing
// (a full data_dir) after the task was created.
type toggledRecordFile struct {
	*taskrecords.Store
	fail bool
}

func (f *toggledRecordFile) Save(plain []byte) error {
	if f.fail {
		return errors.New("no space left on device")
	}
	return f.Store.Save(plain)
}

// #395 QA P3: a Start refused because the record could not be saved is a
// 503 TASK_RECORDS_UNAVAILABLE like every other record refusal, not a 400.
func TestStartRefusedBySaveFailureIs503(t *testing.T) {
	dir := t.TempDir()
	key, err := taskrecords.ParseKey(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	file := &toggledRecordFile{Store: taskrecords.Open(dir, key, nil)}
	s := tasks.NewScheduler(tasks.WithDataDir(dir), tasks.WithRunner(&fakeAPIRunner{}), tasks.WithClusterLeaseManager(tasks.NewMemoryLease()),
		tasks.WithClusterWorkerID("standalone"), tasks.WithTaskRecords(file, nil))
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTaskFromSpec("s", "s-key", &tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl", Password: "pw", Flavor: "mysql", ServerID: 9}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	file.fail = true
	rec := httptest.NewRecorder()
	NewServer(s).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID+"/start", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("start with a failing save: status %d body=%s, want 503", rec.Code, rec.Body.String())
	}
	var body apiErrorBody
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Code != "TASK_RECORDS_UNAVAILABLE" {
		t.Fatalf("body %s", rec.Body.String())
	}
}

type readOnlyMetaTaskStore struct {
	tasks    map[string]tasks.Task
	readOnly bool
}

func (s *readOnlyMetaTaskStore) UpsertTask(_ context.Context, task tasks.Task) error {
	if s.readOnly {
		return errors.New("Error 1290 (HY000): The MySQL server is running with the --read-only option")
	}
	if s.tasks == nil {
		s.tasks = map[string]tasks.Task{}
	}
	s.tasks[task.ID] = task
	return nil
}

func (s *readOnlyMetaTaskStore) GetTask(_ context.Context, id string) (tasks.Task, error) {
	t, ok := s.tasks[id]
	if !ok {
		return tasks.Task{}, tasks.ErrTaskNotFound
	}
	return t, nil
}

func (s *readOnlyMetaTaskStore) ListTasks(_ context.Context) ([]tasks.Task, error) {
	out := make([]tasks.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, t)
	}
	return out, nil
}

func (s *readOnlyMetaTaskStore) ListTasksPage(ctx context.Context, _ tasks.TaskListFilter) ([]tasks.Task, int, error) {
	items, err := s.ListTasks(ctx)
	return items, len(items), err
}

func (s *readOnlyMetaTaskStore) ListStartingUnownedTasks(_ context.Context) ([]tasks.Task, error) {
	return nil, nil
}

func (s *readOnlyMetaTaskStore) DeleteTask(_ context.Context, id string) error {
	if s.readOnly {
		return errors.New("Error 1290 (HY000): The MySQL server is running with the --read-only option")
	}
	delete(s.tasks, id)
	return nil
}

// Under a read-only metadata store, POST /api/tasks and PUT /api/tasks/{id}
// must return HTTP 400 like Start/Stop/Delete (not 500) and leave stored
// state unchanged, while standalone task-record failures stay 503.
func TestCreateAndUpdateUnderReadOnlyMetaReturn400(t *testing.T) {
	store := &readOnlyMetaTaskStore{}
	sched := tasks.NewScheduler(tasks.WithStore(store))
	created, err := sched.CreateTaskFromSpec("orig", "orig-key", &tasks.SourceConfig{
		Host: "127.0.0.1", Port: 3306, User: "repl", Password: "pw", Flavor: "mysql", ServerID: 11,
	}, nil, nil)
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}

	store.readOnly = true
	srv := NewServer(sched)

	createBody := `{"name":"ro-task","cluster_key":"ro-key","source":{"host":"127.0.0.1","port":3306,"user":"repl","password":"pw","flavor":"mysql","server_id":12}}`
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(createBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/tasks under read-only meta: status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
	var errBody apiErrorBody
	if json.Unmarshal(rec.Body.Bytes(), &errBody) != nil || errBody.Code != tasks.CodeInvalidRequest || !strings.Contains(errBody.Error, "not recorded") {
		t.Fatalf("POST /api/tasks body=%s, want INVALID_REQUEST with not recorded", rec.Body.String())
	}

	putBody := `{"name":"renamed","cluster_key":"orig-key"}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/tasks/"+created.ID, strings.NewReader(putBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/tasks/%s under read-only meta: status=%d body=%s, want 400", created.ID, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "not recorded") {
		t.Fatalf("PUT /api/tasks/%s body=%q, want not recorded", created.ID, rec.Body.String())
	}
	got, err := sched.GetTask(created.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Name != "orig" {
		t.Fatalf("task name changed to %q under read-only meta, want orig", got.Name)
	}
}

func TestUpdateRefusedByStandaloneRecordSaveFailureStays503(t *testing.T) {
	dir := t.TempDir()
	key, err := taskrecords.ParseKey(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	file := &toggledRecordFile{Store: taskrecords.Open(dir, key, nil)}
	s := tasks.NewScheduler(tasks.WithDataDir(dir), tasks.WithRunner(&fakeAPIRunner{}), tasks.WithClusterLeaseManager(tasks.NewMemoryLease()),
		tasks.WithClusterWorkerID("standalone"), tasks.WithTaskRecords(file, nil))
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTaskFromSpec("s", "s-key", &tasks.SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl", Password: "pw", Flavor: "mysql", ServerID: 13}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	file.fail = true
	rec := httptest.NewRecorder()
	NewServer(s).ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/tasks/"+task.ID, strings.NewReader(`{"name":"new","cluster_key":"s-key"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT with standalone record save failure: status=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}
