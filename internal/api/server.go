// Package api provides module-level functionality for api.
// input: HTTP requests, router params, scheduler/task service interfaces including ListClusterObservation
// output: REST API responses including SQL-paged task lists, cluster observation, adopt of a leftover data directory, the resume checkpoint the next Start continues from, one inventory segment as raw bytes from local disk or a sealed uploaded object, one ustar of the replay selection, a UTC point-in-time window on that same replay route, a stop_gtid selection on that route, a start_gtid_set roll-forward from a restored backup, GET /api/tasks/{id}/window for the retained chain's earliest and latest UTC event times and breaks, /metrics 200 with metric_source_up task_list 0 on store list errors (no task series from memory), /healthz, anonymous GET /auth/config (auth mode and header name for the Consoles), /api/health, anonymous /ui/* (Console) and /ui-classic/* (classic Vue console, one release) so either can load, and the API auth middleware on /swagger/* when auth is enabled; GET /api/tasks/{id}/coverage, GET /api/coverage, and POST /api/tasks/{id}/restore-plan
// pos: external control-plane API layer bridging clients and domain services
// note: if this file changes, update this header and module README.md.
package api

import (
	"context"
	"io"
	"net/http"
	"time"

	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
	_ "binlog_server/internal/swaggerdocs"
	"binlog_server/internal/tasks"
	"binlog_server/internal/ui"

	"github.com/gin-gonic/gin"
	swaggerfiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

type taskService interface {
	// 任务 CRUD/控制。
	CreateTask(name string, clusterKey string) (tasks.Task, error)
	CreateTaskFromSpec(name string, clusterKey string, source *tasks.SourceConfig, start *tasks.StartConfig, storage *tasks.Storage) (tasks.Task, error)
	UpdateTask(id string, patch tasks.TaskPatch) (tasks.Task, error)
	AdoptDiskBackup(id string, patch tasks.TaskPatch) (tasks.Task, error)
	ConfigureClusterKey(id string, clusterKey string) error
	ConfigureName(id string, name string) error
	ConfigureSource(id string, source tasks.SourceConfig) error
	ConfigureStart(id string, start tasks.StartConfig) error
	ConfigureStorage(id string, storage tasks.Storage) error
	GetTask(id string) (tasks.Task, error)
	GetReplicationProgress(id string) (tasks.ReplicationProgress, bool, error)
	GetCheckpoint(ctx context.Context, id string) (binlog.Checkpoint, bool, error)
	ResumePosition(ctx context.Context, id string) (binlog.Checkpoint, bool, error)
	ListEvents(id string, limit int) ([]tasks.TaskEvent, error)
	ListFiles(id string, limit int) ([]tasks.BinlogFile, error)
	OpenTaskSegment(id, name string) (io.ReadCloser, int64, error)
	OpenReplayArchive(id string, limit int) (io.ReadCloser, int64, error)
	PITRReplay(id string, start *time.Time, stop time.Time) (tasks.PITRSet, error)
	OpenPITRArchive(id string, start *time.Time, stop time.Time) (io.ReadCloser, int64, error)
	GTIDReplay(id string, raw string, start *time.Time) (tasks.PITRSet, error)
	OpenGTIDArchive(id string, raw string, start *time.Time) (io.ReadCloser, int64, error)
	ExecutedGTIDReplay(id string, executedRaw string, stopGTIDRaw string, stop *time.Time) (tasks.PITRSet, error)
	OpenExecutedGTIDArchive(id string, executedRaw string, stopGTIDRaw string, stop *time.Time) (io.ReadCloser, int64, error)
	RecoveryWindow(id string) (tasks.RecoveryWindow, error)
	Coverage(id string, q tasks.CoverageQuery) (assurance.CoverResult, error)
	CoverageBySource(host string, port int, q tasks.CoverageQuery) (tasks.SourceCoverage, error)
	RestorePlan(id string, q tasks.CoverageQuery, fullBackup string) (tasks.RestorePlan, error)
	RetryFailedUploads(id string, limit int) (tasks.UploadRetryStats, error)
	GetUploadRetryMetrics() tasks.UploadRetryMetrics
	ListUploadFailureReasons(id string, limit int) ([]tasks.UploadFailureReason, error)
	ListRuns(id string, limit int) ([]tasks.TaskRun, error)
	ListWorkerHeartbeats(limit int) ([]tasks.WorkerHeartbeat, error)
	ListTasks() []tasks.Task
	ListClusterObservation(ctx context.Context) ([]tasks.Task, error)
	ListTasksPage(ctx context.Context, filter tasks.TaskListFilter) ([]tasks.Task, int, error)
	DeleteTask(id string) error
	StartTask(id string) error
	StopTask(id string) error
}

// Server 是 Gin HTTP 入口，负责路由和 handler 组织。
type Server struct {
	tasks          taskService
	gin            *gin.Engine
	auth           AuthConfig
	metricsHandler http.Handler
	tracing        TracingConfig
	rateLimiter    *IPRateLimiter
}

// NewServer 构建 API/UI HTTP handler。
func NewServer(taskSvc taskService, opts ...ServerOption) http.Handler {
	options := defaultServerOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	options.auth = normalizeAuthConfig(options.auth)

	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(gin.Recovery())

	s := &Server{
		tasks:          taskSvc,
		gin:            engine,
		auth:           options.auth,
		metricsHandler: newMetricsHandler(taskSvc, options.recoveryWindow),
		tracing:        options.tracing,
		rateLimiter:    NewIPRateLimiter(options.rateLimit),
	}
	s.routes()
	return s
}

// routes 注册所有 HTTP 路由（system/tasks/cluster/swagger/ui）。
func (s *Server) routes() {
	// 添加 tracing 中间件。
	if s.tracing.Enabled {
		s.gin.Use(tracingMiddleware(s.tracing))
	}

	// 添加速率限制中间件（应用于所有路由）。
	if s.rateLimiter != nil && s.rateLimiter.config.Enabled {
		s.gin.Use(RateLimitMiddleware(s.rateLimiter))
	}

	s.gin.GET("/healthz", gin.WrapF(s.handleHealth))
	// Anonymous: names the auth header only, never a credential.
	s.gin.GET("/auth/config", s.handleAuthConfig)
	metricsHandlers := []gin.HandlerFunc{}
	if s.auth.Enabled && s.auth.ProtectMetrics {
		metricsHandlers = append(metricsHandlers, s.authMiddleware())
	}
	metricsHandlers = append(metricsHandlers, gin.WrapF(s.handleMetrics))
	s.gin.GET("/metrics", metricsHandlers...)

	apiHandlers := []gin.HandlerFunc{}
	if s.auth.Enabled && s.auth.ProtectAPI {
		apiHandlers = append(apiHandlers, s.authMiddleware())
	}
	apiGroup := s.gin.Group("/api", apiHandlers...)
	apiGroup.GET("/health", gin.WrapF(s.handleAPIHealth))
	apiGroup.GET("/summary", gin.WrapF(s.handleSummary))
	apiGroup.GET("/dashboard", gin.WrapF(s.handleDashboard))
	apiGroup.GET("/sources/lookup", gin.WrapF(s.handleSourceLookup))
	apiGroup.GET("/workers", gin.WrapF(s.handleWorkers))
	apiGroup.GET("/cluster/overview", gin.WrapF(s.handleClusterOverview))
	apiGroup.GET("/findings", gin.WrapF(s.handleOpenFindings))
	apiGroup.Any("/coverage", gin.WrapF(s.handleSourceCoverage))
	apiGroup.POST("/alerts/waive", gin.WrapF(s.handleAlertsWaive))
	apiGroup.DELETE("/alerts/waive", gin.WrapF(s.handleAlertsWaive))
	apiGroup.POST("/tasks", gin.WrapF(s.handleTasks))
	apiGroup.GET("/tasks", gin.WrapF(s.handleTasks))
	apiGroup.Any("/tasks/*path", gin.WrapF(s.handleTaskAction))
	swaggerHandler := ginSwagger.WrapHandler(swaggerfiles.Handler)
	// /ui/* stays anonymous. A browser cannot send Authorization on the address bar,
	// and the Console collects the bearer token after it loads.
	s.gin.Any("/ui/*path", gin.WrapH(http.StripPrefix("/ui/", ui.Handler())))
	// The classic Vue console stays at /ui-classic/ for one release after the cutover.
	s.gin.Any("/ui-classic/*path", gin.WrapH(http.StripPrefix("/ui-classic/", ui.ClassicHandler())))
	if s.auth.Enabled {
		s.gin.GET("/swagger/*any", s.authMiddleware(), swaggerHandler)
	} else {
		s.gin.GET("/swagger/*any", swaggerHandler)
	}
	s.gin.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/ui/")
	})
}

// ServeHTTP 实现 http.Handler 接口。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.gin.ServeHTTP(w, r)
}

// handleHealth godoc
// @Summary Service health check
// @Tags System
// @Success 200 {string} string "ok"
// @Router /healthz [get]
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// handleAPIHealth godoc
// @Summary Service health check (JSON)
// @Tags System
// @Produce json
// @Success 200 {object} map[string]string
// @Router /api/health [get]
func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Degraded while a CRITICAL finding is open, read from memory so one
	// that could not be persisted (a full data_dir) still counts (#395 QA
	// P2). /healthz stays the liveness probe.
	if hs, ok := s.tasks.(interface {
		HealthSummary(context.Context) tasks.HealthSummary
	}); ok {
		sum := hs.HealthSummary(r.Context())
		code := http.StatusOK
		if sum.Status != tasks.HealthOK {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, sum)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleMetrics 返回 Prometheus 文本格式指标。一次 scrape 只读一份集群观测抄本。
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.metricsHandler.ServeHTTP(w, r)
}
