package grafana_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type dashboardDoc struct {
	UID           string `json:"uid"`
	Title         string `json:"title"`
	SchemaVersion int    `json:"schemaVersion"`
	Panels        []struct {
		ID      int    `json:"id"`
		Title   string `json:"title"`
		Type    string `json:"type"`
		GridPos struct {
			W int `json:"w"`
			H int `json:"h"`
		} `json:"gridPos"`
		Targets []struct {
			Expr string `json:"expr"`
		} `json:"targets"`
	} `json:"panels"`
	Templating struct {
		List []struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Query any    `json:"query"`
		} `json:"list"`
	} `json:"templating"`
}

var (
	metricNameRE     = regexp.MustCompile(`\bbinlog_server_[a-z0-9_]+\b`)
	metricSelectorRE = regexp.MustCompile(`\b(binlog_server_[a-z0-9_]+)\s*\{([^}]*)\}`)
	labelMatcherRE   = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?:=~|!=|!~|=)`)
)

// standardScrapeLabels are added by Prometheus itself rather than the collector.
var standardScrapeLabels = map[string]bool{
	"job":       true,
	"instance":  true,
	"namespace": true,
	"pod":       true,
	"service":   true,
	"container": true,
	"endpoint":  true,
}

func TestGrafanaDashboardMetricsMatchSource(t *testing.T) {
	root := repoRoot(t)
	defined := collectDefinedMetrics(t, filepath.Join(root, "internal", "api"))
	if len(defined) == 0 {
		t.Fatal("found zero binlog_server_* metric definitions under internal/api")
	}

	raw, err := os.ReadFile(filepath.Join(root, "deploy", "grafana", "binlog-server-dashboard.json"))
	if err != nil {
		t.Fatalf("read dashboard json: %v", err)
	}
	var doc dashboardDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse dashboard json: %v", err)
	}
	if doc.UID == "" || doc.Title == "" || doc.SchemaVersion == 0 {
		t.Fatalf("dashboard metadata incomplete: uid=%q title=%q schemaVersion=%d", doc.UID, doc.Title, doc.SchemaVersion)
	}
	if len(doc.Panels) == 0 {
		t.Fatal("dashboard contains no panels")
	}

	seenIDs := map[int]bool{}
	referenced := map[string]bool{}
	for _, p := range doc.Panels {
		if p.ID <= 0 || seenIDs[p.ID] {
			t.Fatalf("panel %q has invalid or duplicate id %d", p.Title, p.ID)
		}
		seenIDs[p.ID] = true
		if strings.TrimSpace(p.Title) == "" {
			t.Fatalf("panel id %d has empty title", p.ID)
		}
		if p.GridPos.W <= 0 || p.GridPos.H <= 0 {
			t.Fatalf("panel %q (id %d) has invalid gridPos %+v", p.Title, p.ID, p.GridPos)
		}
		for _, target := range p.Targets {
			checkPromQLExpr(t, "panel "+p.Title, target.Expr, defined, referenced)
		}
	}

	hasDatasourceVar := false
	for _, v := range doc.Templating.List {
		if v.Type == "datasource" && v.Name == "datasource" {
			hasDatasourceVar = true
		}
		if q := extractQueryText(v.Query); q != "" {
			checkPromQLExpr(t, "variable "+v.Name, q, defined, referenced)
		}
	}
	if !hasDatasourceVar {
		t.Fatal("dashboard templating must define a Prometheus datasource variable named 'datasource'")
	}

	if len(referenced) < 25 {
		t.Fatalf("dashboard references only %d binlog_server_* metrics, expected comprehensive coverage", len(referenced))
	}
	names := make([]string, 0, len(referenced))
	for name := range referenced {
		names = append(names, name)
	}
	sort.Strings(names)
	t.Logf("verified %d/%d registered binlog_server_* metrics: %s", len(referenced), len(defined), strings.Join(names, ", "))
}

func TestPrometheusRuleMetricsMatchSource(t *testing.T) {
	root := repoRoot(t)
	defined := collectDefinedMetrics(t, filepath.Join(root, "internal", "api"))

	paths := []string{
		filepath.Join(root, "deploy", "prometheus", "binlog-server-alerts.yml"),
		filepath.Join(root, "deploy", "helm", "binlog-server", "templates", "prometheusrule.yaml"),
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		checkPromQLExpr(t, filepath.Base(p), string(raw), defined, map[string]bool{})
	}
}

func checkPromQLExpr(t *testing.T, where, expr string, defined map[string]map[string]bool, referenced map[string]bool) {
	t.Helper()
	for _, name := range metricNameRE.FindAllString(expr, -1) {
		if _, ok := defined[name]; !ok {
			t.Errorf("%s references unknown metric %q in %q", where, name, expr)
			continue
		}
		referenced[name] = true
	}
	for _, m := range metricSelectorRE.FindAllStringSubmatch(expr, -1) {
		name, body := m[1], m[2]
		labels, ok := defined[name]
		if !ok {
			continue
		}
		for _, lm := range labelMatcherRE.FindAllStringSubmatch(body, -1) {
			label := lm[1]
			if !labels[label] && !standardScrapeLabels[label] {
				t.Errorf("%s uses unknown label %q on metric %q in %q", where, label, name, expr)
			}
		}
	}
}

func extractQueryText(q any) string {
	switch v := q.(type) {
	case string:
		return v
	case map[string]any:
		if s, ok := v["query"].(string); ok {
			return s
		}
	}
	return ""
}

// collectDefinedMetrics parses every prometheus.NewDesc("binlog_server_...", ...)
// call under apiDir and returns metricName -> set of declared label names.
func collectDefinedMetrics(t *testing.T, apiDir string) map[string]map[string]bool {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(apiDir, "metrics_*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]bool{}
	fset := token.NewFileSet()
	for _, path := range matches {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isPrometheusNewDesc(call.Fun) || len(call.Args) < 3 {
				return true
			}
			name, ok := stringLiteral(call.Args[0])
			if !ok || !strings.HasPrefix(name, "binlog_server_") {
				return true
			}
			labels := map[string]bool{}
			for _, lbl := range stringSliceLiteral(call.Args[2]) {
				labels[lbl] = true
			}
			out[name] = labels
			return true
		})
	}
	return out
}

func isPrometheusNewDesc(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "NewDesc" {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == "prometheus"
}

func stringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	return v, err == nil
}

func stringSliceLiteral(expr ast.Expr) []string {
	comp, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []string
	for _, elt := range comp.Elts {
		if s, ok := stringLiteral(elt); ok {
			out = append(out, s)
		}
	}
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
