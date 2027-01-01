package api

import (
	"context"
	"io"
	"net/http"
	"time"

	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
	"binlog_server/internal/ui"

	"github.com/gin-gonic/gin"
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
	version        string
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
	engine.HandleMethodNotAllowed = true
	engine.Use(gin.Recovery())
	engine.Use(securityHeadersMiddleware())

	s := &Server{
		tasks:          taskSvc,
		gin:            engine,
		auth:           options.auth,
		metricsHandler: newMetricsHandler(taskSvc),
		tracing:        options.tracing,
		rateLimiter:    NewIPRateLimiter(options.rateLimit),
		version:        options.version,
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

	s.gin.GET("/healthz", gin.WrapF(s.handleHealth))
	// Anonymous: names the auth header only, never a credential.
	s.gin.GET("/auth/config", s.handleAuthConfig)
	metricsHandlers := []gin.HandlerFunc{}
	if s.auth.Enabled && s.auth.ProtectMetrics {
		metricsHandlers = append(metricsHandlers, s.authMiddleware())
	}
	metricsHandlers = append(metricsHandlers, gin.WrapF(s.handleMetrics))
	s.gin.GET("/metrics", metricsHandlers...)

	apiHandlers := []gin.HandlerFunc{maxBodySizeMiddleware(maxAPIRequestBodyBytes)}
	if s.rateLimiter != nil && s.rateLimiter.config.Enabled {
		apiHandlers = append(apiHandlers, RateLimitMiddleware(s.rateLimiter))
	}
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
	apiGroup.POST("/tasks/batch", gin.WrapF(s.handleTaskBatch))
	apiGroup.GET("/tasks/:id", func(c *gin.Context) { s.handleTaskEntity(c.Writer, c.Request, c.Param("id")) })
	apiGroup.PUT("/tasks/:id", func(c *gin.Context) { s.handleTaskEntity(c.Writer, c.Request, c.Param("id")) })
	apiGroup.DELETE("/tasks/:id", func(c *gin.Context) { s.handleTaskEntity(c.Writer, c.Request, c.Param("id")) })
	apiGroup.POST("/tasks/:id/start", func(c *gin.Context) { s.handleTaskStartStop(c.Writer, c.Param("id"), true) })
	apiGroup.POST("/tasks/:id/stop", func(c *gin.Context) { s.handleTaskStartStop(c.Writer, c.Param("id"), false) })
	apiGroup.POST("/tasks/:id/adopt", func(c *gin.Context) { s.handleAdoptDiskBackup(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/checkpoint", func(c *gin.Context) { s.handleTaskCheckpoint(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/events", func(c *gin.Context) { s.handleTaskEvents(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/files", func(c *gin.Context) { s.handleTaskFiles(c.Writer, c.Request, c.Param("id")) })
	apiGroup.Any("/tasks/:id/files/*name", s.handleTaskFileRoute)
	apiGroup.GET("/tasks/:id/replay", func(c *gin.Context) { s.handleTaskReplay(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/replay/archive", func(c *gin.Context) { s.handleTaskReplayArchive(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/window", func(c *gin.Context) { s.handleTaskRecoveryWindow(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/findings", func(c *gin.Context) { s.handleTaskFindings(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/replication", func(c *gin.Context) { s.handleTaskReplication(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/lease", func(c *gin.Context) { s.handleTaskLease(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/runs", func(c *gin.Context) { s.handleTaskRuns(c.Writer, c.Request, c.Param("id")) })
	apiGroup.GET("/tasks/:id/upload-failures/reasons", func(c *gin.Context) { s.handleTaskUploadFailureReasons(c.Writer, c.Request, c.Param("id")) })
	apiGroup.Any("/tasks/:id/coverage", func(c *gin.Context) { s.handleCoverageAction(c.Writer, c.Request, c.Param("id"), "coverage") })
	apiGroup.Any("/tasks/:id/restore-plan", func(c *gin.Context) { s.handleCoverageAction(c.Writer, c.Request, c.Param("id"), "restore-plan") })
	swaggerHandler := newSwaggerHandler(s.version)
	// /ui/* stays anonymous. A browser cannot send Authorization on the address bar,
	// and the Console collects the bearer token after it loads.
	s.gin.Any("/ui/*path", gin.WrapH(http.StripPrefix("/ui/", ui.Handler())))
	if s.auth.Enabled {
		s.gin.GET("/swagger/*any", s.authMiddleware(), swaggerHandler)
	} else {
		s.gin.GET("/swagger/*any", swaggerHandler)
	}
	s.gin.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/ui/")
	})
}

const maxAPIRequestBodyBytes int64 = 4 << 20

func maxBodySizeMiddleware(limit int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}

func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		c.Next()
	}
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
// @Summary Service health summary (JSON)
// @Description Returns 200 when healthy and 503 degraded while any CRITICAL finding is open. Protected by API auth when enabled; use /healthz for unauthenticated liveness probes.
// @Tags System
// @Produce json
// @Success 200 {object} tasks.HealthSummary
// @Failure 503 {object} tasks.HealthSummary "Degraded while any CRITICAL finding is open"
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
