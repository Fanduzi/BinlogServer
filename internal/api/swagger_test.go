package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"binlog_server/internal/tasks"
)

func TestSwagger_ServesRuntimeVersionAndAssets(t *testing.T) {
	srv := NewServer(tasks.NewScheduler(), WithVersion("v0.7.0"))

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swagger/doc.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /swagger/doc.json status=%d body=%s", rec.Code, rec.Body.String())
	}
	var spec struct {
		Info struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode swagger doc.json: %v", err)
	}
	if spec.Info.Version != "v0.7.0" {
		t.Fatalf("swagger info.version = %q, want %q", spec.Info.Version, "v0.7.0")
	}

	initRec := httptest.NewRecorder()
	srv.ServeHTTP(initRec, httptest.NewRequest(http.MethodGet, "/swagger/swagger-initializer.js", nil))
	if initRec.Code != http.StatusOK || !strings.Contains(initRec.Body.String(), `url: "doc.json"`) {
		t.Fatalf("GET /swagger/swagger-initializer.js status=%d body=%s", initRec.Code, initRec.Body.String())
	}
	if strings.Contains(initRec.Body.String(), "petstore.swagger.io") {
		t.Fatalf("swagger-initializer.js must not point at petstore")
	}

	idxRec := httptest.NewRecorder()
	srv.ServeHTTP(idxRec, httptest.NewRequest(http.MethodGet, "/swagger/index.html", nil))
	if idxRec.Code != http.StatusOK || !strings.Contains(idxRec.Body.String(), "Swagger UI") {
		t.Fatalf("GET /swagger/index.html status=%d", idxRec.Code)
	}

	cssRec := httptest.NewRecorder()
	srv.ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, "/swagger/swagger-ui.css", nil))
	if cssRec.Code != http.StatusOK || len(cssRec.Body.Bytes()) == 0 {
		t.Fatalf("GET /swagger/swagger-ui.css status=%d len=%d", cssRec.Code, len(cssRec.Body.Bytes()))
	}

	missRec := httptest.NewRecorder()
	srv.ServeHTTP(missRec, httptest.NewRequest(http.MethodGet, "/swagger/no-such-asset.js", nil))
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("GET /swagger/no-such-asset.js status=%d, want 404", missRec.Code)
	}
}

func TestSwagger_DefaultsToDevelVersion(t *testing.T) {
	srv := NewServer(tasks.NewScheduler())
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swagger/doc.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /swagger/doc.json status=%d", rec.Code)
	}
	var spec struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode swagger doc.json: %v", err)
	}
	if spec.Info.Version != "devel" {
		t.Fatalf("default swagger info.version = %q, want %q", spec.Info.Version, "devel")
	}
}

func TestSwagger_DocumentsActiveCoverageFindingsAuthAndWaiveRoutes(t *testing.T) {
	srv := NewServer(tasks.NewScheduler())
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swagger/doc.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /swagger/doc.json status=%d", rec.Code)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode swagger doc.json: %v", err)
	}
	required := map[string][]string{
		"/auth/config":                 {"get"},
		"/healthz":                     {"get"},
		"/api/health":                  {"get"},
		"/api/coverage":                {"get"},
		"/api/tasks/{id}/coverage":     {"get"},
		"/api/tasks/{id}/restore-plan": {"post"},
		"/api/findings":                {"get"},
		"/api/tasks/{id}/findings":     {"get"},
		"/api/alerts/waive":            {"post", "delete"},
	}
	for path, methods := range required {
		ops, ok := spec.Paths[path]
		if !ok {
			t.Errorf("swagger spec missing path %q", path)
			continue
		}
		for _, m := range methods {
			if _, ok := ops[m]; !ok {
				t.Errorf("swagger spec path %q missing method %q", path, m)
			}
		}
	}
}

// TestProdBinaryDoesNotLinkTestingOrSwag ensures embedding the generated
// swagger.json does not pull github.com/swaggo/swag,
// github.com/swaggo/gin-swagger, golang.org/x/tools, or testing into the
// production binary.
func TestProdBinaryDoesNotLinkTestingOrSwag(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "binlog_server/cmd/binlog-server")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	for _, pkg := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg = strings.TrimSpace(pkg)
		if pkg == "testing" ||
			strings.HasPrefix(pkg, "testing/") ||
			pkg == "github.com/swaggo/swag" ||
			strings.HasPrefix(pkg, "github.com/swaggo/swag/") ||
			pkg == "github.com/swaggo/gin-swagger" ||
			strings.HasPrefix(pkg, "github.com/swaggo/gin-swagger/") ||
			pkg == "golang.org/x/tools" ||
			strings.HasPrefix(pkg, "golang.org/x/tools/") {
			t.Errorf("production binary links forbidden package %q", pkg)
		}
	}
}
