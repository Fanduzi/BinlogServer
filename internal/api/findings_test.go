package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"binlog_server/internal/tasks"
)

func getFindings(t *testing.T, h http.Handler, path string) []tasks.Finding {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, resp.Code, resp.Body.String())
	}
	var out []tasks.Finding
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return out
}

func scrape(t *testing.T, h http.Handler) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("metrics %d", resp.Code)
	}
	return resp.Body.String()
}

func TestFindingsAPIAndMetrics(t *testing.T) {
	scheduler := tasks.NewScheduler()
	handler := NewServer(scheduler)
	if body := scrape(t, handler); !strings.Contains(body, `binlog_server_finding_open{kind="",severity="",task_id=""} 0`) {
		t.Fatalf("no zero finding_open series:\n%s", body)
	}
	if body := scrape(t, handler); !strings.Contains(body, "binlog_server_finding_store_active 0") {
		t.Fatalf("store_active missing")
	}

	scheduler.Report(tasks.Finding{TaskID: "1", Kind: tasks.FindingTaskPersistFailed, Detail: "meta down"})
	scheduler.Report(tasks.Finding{Kind: tasks.FindingDiskListFailed, Subject: "/data", Severity: tasks.FindingWarning})

	got := getFindings(t, handler, "/api/tasks/1/findings")
	if len(got) != 1 || got[0].Kind != tasks.FindingTaskPersistFailed || got[0].Severity != tasks.FindingCritical || !got[0].Open() {
		t.Fatalf("task findings %+v", got)
	}
	if all := getFindings(t, handler, "/api/findings"); len(all) != 2 {
		t.Fatalf("open findings %+v", all)
	}
	body := scrape(t, handler)
	for _, want := range []string{
		`binlog_server_finding_open{kind="TASK_PERSIST_FAILED",severity="CRITICAL",task_id="1"} 1`,
		`binlog_server_finding_open{kind="DISK_LIST_FAILED",severity="WARNING",task_id="_cluster"} 1`,
		`binlog_server_findings_reported_total{kind="TASK_PERSIST_FAILED"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in\n%s", want, body)
		}
	}

	scheduler.Resolve("1", tasks.FindingTaskPersistFailed, "")
	if open := getFindings(t, handler, "/api/tasks/1/findings"); len(open) != 0 {
		t.Fatalf("resolved finding still listed as open: %+v", open)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/tasks/1/findings?limit=0", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("limit=0 got %d", resp.Code)
	}
}

type failingFindingStore struct{}

func (failingFindingStore) UpsertFinding(context.Context, tasks.Finding) error {
	return errors.New("meta db down")
}
func (failingFindingStore) ListFindings(context.Context, string, bool, int) ([]tasks.Finding, error) {
	return nil, errors.New("meta db down")
}
func (failingFindingStore) ListOpenFindings(context.Context, int) ([]tasks.Finding, error) {
	return nil, errors.New("meta db down")
}

func TestClusterFindingsEndpointSurvivesTaskFloodAndStoreOutage(t *testing.T) {
	scheduler := tasks.NewScheduler()
	handler := NewServer(scheduler)

	// Report a cluster finding first, then 220 newer task findings that would crowd
	// it out of a global GET /api/findings?limit=200 query.
	scheduler.Report(tasks.Finding{
		TaskID:   tasks.ClusterFindingTask,
		Kind:     tasks.FindingMixedVersion,
		Subject:  "worker-old",
		Severity: tasks.FindingCritical,
		Detail:   "protocol 10 < 11",
	})
	for i := 0; i < 220; i++ {
		scheduler.Report(tasks.Finding{
			TaskID:   fmt.Sprintf("task-%d", i),
			Kind:     tasks.FindingUploadUnverified,
			Subject:  "mysql-bin.000001",
			Severity: tasks.FindingWarning,
		})
	}
	got := getFindings(t, handler, "/api/tasks/_cluster/findings?limit=200")
	if len(got) != 1 || got[0].Kind != tasks.FindingMixedVersion {
		t.Fatalf("_cluster findings got %+v, want MIXED_VERSION not crowded out by task findings", got)
	}

	// During a store outage, GET /api/tasks/_cluster/findings still serves in-memory cluster findings.
	outageSched := tasks.NewScheduler(tasks.WithFindingStore(failingFindingStore{}))
	outageSched.Report(tasks.Finding{
		TaskID:   tasks.ClusterFindingTask,
		Kind:     tasks.FindingMetaUnreachable,
		Subject:  "node-a",
		Severity: tasks.FindingCritical,
		Detail:   "meta ping timed out",
	})
	outageSched.Report(tasks.Finding{
		TaskID:   "task-a",
		Kind:     tasks.FindingUploadUnverified,
		Subject:  "mysql-bin.000001",
		Severity: tasks.FindingWarning,
	})
	outageHandler := NewServer(outageSched)
	outageGot := getFindings(t, outageHandler, "/api/tasks/_cluster/findings?limit=200")
	if len(outageGot) != 1 || outageGot[0].Kind != tasks.FindingMetaUnreachable {
		t.Fatalf("outage _cluster findings got %+v, want META_UNREACHABLE", outageGot)
	}
	// Ordinary task history (?all=1) must still fail with 500 on store outage even if local findings exist.
	for _, path := range []string{"/api/tasks/task-a/findings?all=1", "/api/tasks/task-a/findings", "/api/tasks/_cluster/findings?all=1"} {
		rec := httptest.NewRecorder()
		outageHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s during store outage: got %d, want 500", path, rec.Code)
		}
	}

	// A hung/blocking metadata store still serves in-memory _cluster findings within healthReadBudget,
	// and shares one in-flight store read across repeated requests without accumulating goroutines.
	block := make(chan struct{})
	defer close(block)
	hungStore := &blockingFindingStore{unblock: block}
	hungSched := tasks.NewScheduler(tasks.WithFindingStore(hungStore))
	hungSched.Report(tasks.Finding{
		TaskID:   tasks.ClusterFindingTask,
		Kind:     tasks.FindingMetaUnreachable,
		Subject:  "node-hung",
		Severity: tasks.FindingCritical,
	})
	hungHandler := NewServer(hungSched)
	for i := 0; i < 3; i++ {
		hungGot := getFindings(t, hungHandler, "/api/tasks/_cluster/findings?limit=200")
		if len(hungGot) != 1 || hungGot[0].Kind != tasks.FindingMetaUnreachable {
			t.Fatalf("hung-store _cluster findings[%d] got %+v, want META_UNREACHABLE", i, hungGot)
		}
	}
	if calls := hungStore.calls.Load(); calls != 1 {
		t.Fatalf("hung-store ListFindings calls=%d, want 1 (single-flight)", calls)
	}
}

type blockingFindingStore struct {
	unblock <-chan struct{}
	calls   atomic.Int32
}

func (b *blockingFindingStore) UpsertFinding(context.Context, tasks.Finding) error { return nil }
func (b *blockingFindingStore) ListFindings(context.Context, string, bool, int) ([]tasks.Finding, error) {
	b.calls.Add(1)
	<-b.unblock
	return nil, errors.New("unblocked")
}
func (b *blockingFindingStore) ListOpenFindings(context.Context, int) ([]tasks.Finding, error) {
	<-b.unblock
	return nil, errors.New("unblocked")
}
