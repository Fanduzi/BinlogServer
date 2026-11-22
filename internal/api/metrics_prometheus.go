// Package api provides module-level functionality for api.
// input: one ListClusterObservation snapshot per scrape, plus replication/checkpoint progress and worker heartbeats
// output: Prometheus text for that scrape snapshot, including background sealed-file retry counts, binlog_server_upload_tls_failures_total, binlog_server_retention_blocked_files, the opt-in (api.metrics.recovery_window) binlog_server_recovery_breaks and binlog_server_recovery_earliest_age_seconds — off by default so a scrape never reads the whole retained chain — and binlog_server_source_switchovers (continued switches, and stops the task still sits on, each move counted once), plus the phase 3 verifier gauges when a verifier is attached, plus binlog_server_task_healthy and the SLO gauges from the evaluator snapshot; a store list error answers 200 with metric_source_up{_cluster,task_list} 0 and no task series instead of 5xx
// pos: observability edge for control-plane metrics exposure in API layer
// note: if this file changes, update this header and module README.md.
package api

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"binlog_server/internal/tasks"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const allFilesLimit = int(^uint(0) >> 1)

var processRuntimeCollectors = []prometheus.Collector{
	collectors.NewGoCollector(),
	collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
}

// RuntimeMetricsHandler serves only go_* and process_* series. The worker
// health port mounts it so worker-only nodes still expose RSS/fd/goroutine.
func RuntimeMetricsHandler() http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(processRuntimeCollectors...)
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}

type apiMetricsCollector struct {
	tasks       taskService
	observation []tasks.Task
	// recoveryWindow gates the opt-in recovery gauges. When false the
	// collector emits neither descriptor and never calls RecoveryWindow,
	// so a scrape cannot read the whole retained chain.
	recoveryWindow bool
	// listErr is the task list read error. The scrape still answers: it says
	// the list is unavailable (metric_source_up task_list 0 plus a finding)
	// instead of a 5xx that drops every series, the finding gauges included.
	listErr error

	taskStateCountDesc      *prometheus.Desc
	replicationLagSeconds   *prometheus.Desc
	checkpointAgeSeconds    *prometheus.Desc
	workerOnlineDesc        *prometheus.Desc
	uploadFailuresTotalDesc *prometheus.Desc
	uploadTLSFailuresDesc   *prometheus.Desc
	uploadRetryTotalDesc    *prometheus.Desc
	uploadRetryLastTsGauge  *prometheus.Desc
	retentionBlockedDesc    *prometheus.Desc
	recoveryBreaksDesc      *prometheus.Desc
	recoveryEarliestDesc    *prometheus.Desc
	sourceSwitchDesc        *prometheus.Desc
	sourceUpDesc            *prometheus.Desc
}

func newAPIMetricsCollector(taskSvc taskService, observation []tasks.Task, recoveryWindow bool) *apiMetricsCollector {
	return &apiMetricsCollector{
		recoveryWindow: recoveryWindow,
		tasks:          taskSvc,
		observation:    observation,
		sourceUpDesc: prometheus.NewDesc(
			"binlog_server_metric_source_up",
			"0 for each (task_id, source) whose read failed in this scrape, so the series it feeds is missing for a reason; task_id _cluster for worker_heartbeats. One {task_id=\"\",source=\"\"} 1 series is always present.",
			[]string{"task_id", "source"},
			nil,
		),
		taskStateCountDesc: prometheus.NewDesc(
			"binlog_server_task_state_count",
			"Number of tasks by state.",
			[]string{"state"},
			nil,
		),
		replicationLagSeconds: prometheus.NewDesc(
			"binlog_server_replication_lag_seconds",
			"Replication lag seconds by task.",
			[]string{"task_id"},
			nil,
		),
		checkpointAgeSeconds: prometheus.NewDesc(
			"binlog_server_checkpoint_age_seconds",
			"Checkpoint age seconds by task.",
			[]string{"task_id"},
			nil,
		),
		workerOnlineDesc: prometheus.NewDesc(
			"binlog_server_worker_online",
			"Worker online status (1=online,0=offline).",
			[]string{"worker_id"},
			nil,
		),
		uploadFailuresTotalDesc: prometheus.NewDesc(
			"binlog_server_upload_failures_total",
			"Total number of upload failed file records.",
			nil,
			nil,
		),
		uploadTLSFailuresDesc: prometheus.NewDesc(
			"binlog_server_upload_tls_failures_total",
			"Upload attempts that failed the TLS handshake.",
			nil,
			nil,
		),
		uploadRetryTotalDesc: prometheus.NewDesc(
			"binlog_server_upload_retry_total",
			"Total sealed-file retry-upload results, including background retries.",
			[]string{"result"},
			nil,
		),
		uploadRetryLastTsGauge: prometheus.NewDesc(
			"binlog_server_upload_retry_last_ts",
			"Last sealed-file retry-upload time in unix seconds, including background retries.",
			nil,
			nil,
		),
		retentionBlockedDesc: prometheus.NewDesc(
			"binlog_server_retention_blocked_files",
			"Expired sealed binlog files kept because they are not uploaded yet.",
			[]string{"task_id"},
			nil,
		),
		recoveryBreaksDesc: prometheus.NewDesc(
			"binlog_server_recovery_breaks",
			"Breaks in the task's retained binlog chain.",
			[]string{"task_id"},
			nil,
		),
		recoveryEarliestDesc: prometheus.NewDesc(
			"binlog_server_recovery_earliest_age_seconds",
			"Age in seconds of the earliest restorable event in the retained chain.",
			[]string{"task_id"},
			nil,
		),
		sourceSwitchDesc: prometheus.NewDesc(
			"binlog_server_source_switchovers",
			"SOURCE_SWITCHOVER events for a task. outcome is continued or stopped.",
			[]string{"task_id", "outcome"},
			nil,
		),
	}
}

func (c *apiMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.taskStateCountDesc
	ch <- c.replicationLagSeconds
	ch <- c.checkpointAgeSeconds
	ch <- c.workerOnlineDesc
	ch <- c.uploadFailuresTotalDesc
	ch <- c.uploadTLSFailuresDesc
	ch <- c.uploadRetryTotalDesc
	ch <- c.uploadRetryLastTsGauge
	ch <- c.retentionBlockedDesc
	if c.recoveryWindow {
		ch <- c.recoveryBreaksDesc
		ch <- c.recoveryEarliestDesc
	}
	ch <- c.sourceSwitchDesc
	ch <- c.sourceUpDesc
}

type findingSinkAPI interface {
	SignalFailure(tasks.Finding)
	SignalSuccess(taskID string, kind tasks.FindingKind, subject string)
}

// sourceRead records one metric source read (S10): a failure is an explicit
// 0 series and a METRIC_SOURCE_FAILED finding; a success resolves it.
func (c *apiMetricsCollector) sourceRead(ch chan<- prometheus.Metric, taskID, source string, err error) bool {
	sink, _ := c.tasks.(findingSinkAPI)
	if err == nil {
		if sink != nil {
			sink.SignalSuccess(taskID, tasks.FindingMetricSourceFailed, source)
		}
		return true
	}
	ch <- prometheus.MustNewConstMetric(c.sourceUpDesc, prometheus.GaugeValue, 0, taskID, source)
	if sink != nil {
		sink.SignalFailure(tasks.Finding{TaskID: taskID, Kind: tasks.FindingMetricSourceFailed, Subject: source, Severity: tasks.FindingWarning,
			Detail: "metric read failed, series omitted from /metrics: " + err.Error()})
	}
	return false
}

func (c *apiMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	if !c.sourceRead(ch, tasks.ClusterFindingTask, "task_list", c.listErr) {
		// No task list: per-task series cannot be produced, and the other
		// store reads would only wait for the same outage.
		ch <- prometheus.MustNewConstMetric(c.sourceUpDesc, prometheus.GaugeValue, 1, "", "")
		return
	}
	now := time.Now()
	items := append([]tasks.Task(nil), c.observation...)
	sort.Slice(items, func(i, j int) bool {
		return items[i].ID < items[j].ID
	})

	stateCount := make(map[string]int)
	for _, task := range items {
		stateCount[string(task.State)]++
	}
	states := make([]string, 0, len(stateCount))
	for state := range stateCount {
		states = append(states, state)
	}
	sort.Strings(states)
	for _, state := range states {
		ch <- prometheus.MustNewConstMetric(c.taskStateCountDesc, prometheus.GaugeValue, float64(stateCount[state]), state)
	}

	ch <- prometheus.MustNewConstMetric(c.sourceUpDesc, prometheus.GaugeValue, 1, "", "")
	replicationLagEmitted := false
	for _, task := range items {
		progress, ok, err := c.tasks.GetReplicationProgress(task.ID)
		if !c.sourceRead(ch, task.ID, "progress", err) || !ok || progress.LastEventAt.IsZero() {
			continue
		}
		lag := now.Sub(progress.LastEventAt).Seconds()
		if progress.AtTip || lag < 0 {
			lag = 0
		}
		ch <- prometheus.MustNewConstMetric(c.replicationLagSeconds, prometheus.GaugeValue, lag, task.ID)
		replicationLagEmitted = true
	}
	if !replicationLagEmitted {
		ch <- prometheus.MustNewConstMetric(c.replicationLagSeconds, prometheus.GaugeValue, 0, "")
	}

	checkpointAgeEmitted := false
	for _, task := range items {
		checkpoint, ok, err := c.tasks.GetCheckpoint(context.Background(), task.ID)
		if !c.sourceRead(ch, task.ID, "checkpoint", err) || !ok || checkpoint.UpdatedAt.IsZero() {
			continue
		}
		age := now.Sub(checkpoint.UpdatedAt).Seconds()
		if age < 0 {
			age = 0
		}
		ch <- prometheus.MustNewConstMetric(c.checkpointAgeSeconds, prometheus.GaugeValue, age, task.ID)
		checkpointAgeEmitted = true
	}
	if !checkpointAgeEmitted {
		ch <- prometheus.MustNewConstMetric(c.checkpointAgeSeconds, prometheus.GaugeValue, 0, "")
	}

	heartbeats, err := c.tasks.ListWorkerHeartbeats(200)
	if c.sourceRead(ch, tasks.ClusterFindingTask, "worker_heartbeats", err) {
		workerOnlineEmitted := false
		sort.Slice(heartbeats, func(i, j int) bool {
			return heartbeats[i].WorkerID < heartbeats[j].WorkerID
		})
		for _, hb := range heartbeats {
			online := strings.EqualFold(hb.Status, "ONLINE") && !hb.LastSeenAt.IsZero() && now.Sub(hb.LastSeenAt) <= workerOnlineThreshold
			value := 0.0
			if online {
				value = 1.0
			}
			ch <- prometheus.MustNewConstMetric(c.workerOnlineDesc, prometheus.GaugeValue, value, hb.WorkerID)
			workerOnlineEmitted = true
		}
		if !workerOnlineEmitted {
			ch <- prometheus.MustNewConstMetric(c.workerOnlineDesc, prometheus.GaugeValue, 0, "")
		}
	}

	ch <- prometheus.MustNewConstMetric(c.uploadFailuresTotalDesc, prometheus.GaugeValue, float64(countUploadFailures(c.tasks, items)))
	ch <- prometheus.MustNewConstMetric(c.uploadTLSFailuresDesc, prometheus.CounterValue, float64(tasks.UploadTLSFailures()))

	retryMetrics := c.tasks.GetUploadRetryMetrics()
	ch <- prometheus.MustNewConstMetric(c.uploadRetryTotalDesc, prometheus.CounterValue, float64(retryMetrics.Success), "success")
	ch <- prometheus.MustNewConstMetric(c.uploadRetryTotalDesc, prometheus.CounterValue, float64(retryMetrics.Failed), "failed")
	ch <- prometheus.MustNewConstMetric(c.uploadRetryTotalDesc, prometheus.CounterValue, float64(retryMetrics.Skipped), "skipped")
	ch <- prometheus.MustNewConstMetric(c.uploadRetryLastTsGauge, prometheus.GaugeValue, float64(retryMetrics.LastTs))

	blocked := map[string]int{}
	if reporter, ok := c.tasks.(interface{ RetentionBlockedFiles() map[string]int }); ok {
		if counts := reporter.RetentionBlockedFiles(); counts != nil {
			blocked = counts
		}
	}
	if len(items) == 0 {
		ch <- prometheus.MustNewConstMetric(c.retentionBlockedDesc, prometheus.GaugeValue, 0, "")
		if c.recoveryWindow {
			ch <- prometheus.MustNewConstMetric(c.recoveryBreaksDesc, prometheus.GaugeValue, 0, "")
			ch <- prometheus.MustNewConstMetric(c.recoveryEarliestDesc, prometheus.GaugeValue, 0, "")
		}
		c.collectSourceSwitchovers(ch, items)
		return
	}
	for _, task := range items {
		ch <- prometheus.MustNewConstMetric(c.retentionBlockedDesc, prometheus.GaugeValue, float64(blocked[task.ID]), task.ID)
	}
	if c.recoveryWindow {
		c.collectRecovery(ch, items, now)
	}
	c.collectSourceSwitchovers(ch, items)
}

func (c *apiMetricsCollector) collectRecovery(ch chan<- prometheus.Metric, items []tasks.Task, now time.Time) {
	breaksEmitted := false
	ageEmitted := false
	for _, task := range items {
		window, err := c.tasks.RecoveryWindow(task.ID)
		if !c.sourceRead(ch, task.ID, "recovery_window", err) {
			continue
		}
		ch <- prometheus.MustNewConstMetric(c.recoveryBreaksDesc, prometheus.GaugeValue, float64(len(window.Breaks)), task.ID)
		breaksEmitted = true
		if window.Earliest == nil {
			continue
		}
		age := now.Sub(*window.Earliest).Seconds()
		if age < 0 {
			age = 0
		}
		ch <- prometheus.MustNewConstMetric(c.recoveryEarliestDesc, prometheus.GaugeValue, age, task.ID)
		ageEmitted = true
	}
	if !breaksEmitted {
		ch <- prometheus.MustNewConstMetric(c.recoveryBreaksDesc, prometheus.GaugeValue, 0, "")
	}
	if !ageEmitted {
		ch <- prometheus.MustNewConstMetric(c.recoveryEarliestDesc, prometheus.GaugeValue, 0, "")
	}
}

func (c *apiMetricsCollector) collectSourceSwitchovers(ch chan<- prometheus.Metric, items []tasks.Task) {
	reader, ok := c.tasks.(interface {
		SourceChain(string) (tasks.SourceChain, error)
	})
	if !ok || len(items) == 0 {
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, 0, "", tasks.SwitchOutcomeContinued)
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, 0, "", tasks.SwitchOutcomeStopped)
		return
	}
	emitted := false
	for _, task := range items {
		chain, err := reader.SourceChain(task.ID)
		if err != nil {
			continue
		}
		// A repeated check of one move counts once, and a stop the task
		// has left (it runs again) no longer counts as stopped.
		continued, stopped := chain.OutcomeCounts()
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, float64(continued), task.ID, tasks.SwitchOutcomeContinued)
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, float64(stopped), task.ID, tasks.SwitchOutcomeStopped)
		emitted = true
	}
	if !emitted {
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, 0, "", tasks.SwitchOutcomeContinued)
		ch <- prometheus.MustNewConstMetric(c.sourceSwitchDesc, prometheus.GaugeValue, 0, "", tasks.SwitchOutcomeStopped)
	}
}

func countUploadFailures(taskSvc taskService, items []tasks.Task) int64 {
	if counter, ok := taskSvc.(interface{ CountUploadFailures() (int64, error) }); ok {
		total, err := counter.CountUploadFailures()
		if err == nil {
			return total
		}
	}

	var uploadFailuresTotal int64
	for _, task := range items {
		files, err := taskSvc.ListFiles(task.ID, allFilesLimit)
		if err != nil {
			continue
		}
		for _, file := range files {
			if strings.EqualFold(file.UploadState, "UPLOAD_FAILED") {
				uploadFailuresTotal++
			}
		}
	}
	return uploadFailuresTotal
}

func newMetricsHandler(taskSvc taskService, recoveryWindow bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items, err := taskSvc.ListClusterObservation(r.Context())
		collector := newAPIMetricsCollector(taskSvc, items, recoveryWindow)
		collector.listErr = err
		// Collect the task metrics first: their source reads report findings,
		// and finding_open below must show them in this same scrape.
		registry := prometheus.NewRegistry()
		registry.MustRegister(processRuntimeCollectors...)
		registry.MustRegister(precollect(collector))
		if source, ok := taskSvc.(findingMetricsSource); ok {
			registry.MustRegister(newFindingCollector(source, r.Context()))
		}
		if source, ok := taskSvc.(verifyMetricsSource); ok {
			registry.MustRegister(newVerifyCollector(source))
		}
		if source, ok := taskSvc.(healthMetricsSource); ok {
			registry.MustRegister(newHealthCollector(source))
		} else {
			registry.MustRegister(newHealthCollector(nil))
		}
		promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(w, r)
	})
}

// precollected replays metrics gathered once, up front.
type precollected struct {
	descs   []*prometheus.Desc
	metrics []prometheus.Metric
}

func precollect(c prometheus.Collector) *precollected {
	out := &precollected{}
	dch := make(chan *prometheus.Desc, 64)
	go func() { c.Describe(dch); close(dch) }()
	for d := range dch {
		out.descs = append(out.descs, d)
	}
	mch := make(chan prometheus.Metric, 256)
	go func() { c.Collect(mch); close(mch) }()
	for m := range mch {
		out.metrics = append(out.metrics, m)
	}
	return out
}

func (p *precollected) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range p.descs {
		ch <- d
	}
}

func (p *precollected) Collect(ch chan<- prometheus.Metric) {
	for _, m := range p.metrics {
		ch <- m
	}
}
