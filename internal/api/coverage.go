package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"binlog_server/internal/tasks"
)

func (s *Server) handleCoverageAction(w http.ResponseWriter, r *http.Request, taskID, action string) {
	switch action {
	case "coverage":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleTaskCoverage(w, r, taskID)
	case "restore-plan":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRestorePlan(w, r, taskID)
	default:
		http.NotFound(w, r)
	}
}

// handleTaskCoverage godoc
// @Summary Check backup coverage for one task
// @Description Evaluates whether a task's retained binlog chain covers a UTC timestamp (at) or a single MySQL GTID (gtid). Returns 501 Not Implemented in cluster mode.
// @Tags Tasks
// @Produce json
// @Param id path string true "Task ID"
// @Param at query string false "UTC timestamp (YYYY-MM-DD HH:MM:SS or RFC3339). Exclusive with gtid."
// @Param gtid query string false "Single MySQL GTID (server_uuid:seq). Exclusive with at."
// @Success 200 {object} assurance.CoverResult
// @Failure 400 {string} string "invalid at, invalid gtid, at or gtid is required, at and gtid cannot both be set, or gtid coverage is not supported for this flavor"
// @Failure 404 {string} string "task not found"
// @Failure 405 {string} string "method not allowed"
// @Failure 501 {string} string "coverage is not supported in cluster mode yet"
// @Failure 500 {string} string
// @Router /api/tasks/{id}/coverage [get]
func (s *Server) handleTaskCoverage(w http.ResponseWriter, r *http.Request, taskID string) {
	q, err := coverageQuery(r.URL.Query().Get("at"), r.URL.Query().Get("gtid"), false)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	cov, err := s.tasks.Coverage(taskID, q)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cov)
}

// handleSourceCoverage godoc
// @Summary Check backup coverage across tasks for a source
// @Description Evaluates whether retained binlog chains for every task matching source (host:port) cover a UTC timestamp (at) or a single MySQL GTID (gtid). Returns 501 Not Implemented in cluster mode.
// @Tags Tasks
// @Produce json
// @Param source query string true "Source host:port (use [addr]:port for IPv6)"
// @Param at query string false "UTC timestamp (YYYY-MM-DD HH:MM:SS or RFC3339). Exclusive with gtid."
// @Param gtid query string false "Single MySQL GTID (server_uuid:seq). Exclusive with at."
// @Success 200 {object} tasks.SourceCoverage
// @Failure 400 {string} string "invalid source, invalid at, invalid gtid, at or gtid is required, at and gtid cannot both be set, or gtid coverage is not supported for this flavor"
// @Failure 405 {string} string "method not allowed"
// @Failure 501 {string} string "coverage is not supported in cluster mode yet"
// @Failure 500 {string} string
// @Router /api/coverage [get]
func (s *Server) handleSourceCoverage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, port, err := splitCoverageSource(r.URL.Query().Get("source"))
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	q, err := coverageQuery(r.URL.Query().Get("at"), r.URL.Query().Get("gtid"), false)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	got, err := s.tasks.CoverageBySource(host, port, q)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

type restorePlanRequest struct {
	At             string `json:"at,omitempty"`
	GTID           string `json:"gtid,omitempty"`
	Latest         bool   `json:"latest,omitempty"`
	FullBackupGTID string `json:"full_backup_gtid,omitempty"`
}

// handleRestorePlan godoc
// @Summary Build a no-side-effect restore plan for one task
// @Description Builds a restore plan with prechecks, SHA-256 manifest, download/verify/apply steps, and restore.sh script. Set exactly one of at, gtid, or latest. Returns 501 Not Implemented in cluster mode.
// @Tags Tasks
// @Accept json
// @Produce json
// @Param id path string true "Task ID"
// @Param body body restorePlanRequest true "Restore target (exactly one of at, gtid, or latest) and optional full_backup_gtid"
// @Success 200 {object} tasks.RestorePlan
// @Failure 400 {string} string "invalid json, invalid at, invalid gtid, set exactly one of at, gtid, or latest, or gtid coverage is not supported for this flavor"
// @Failure 404 {string} string "task not found"
// @Failure 405 {string} string "method not allowed"
// @Failure 501 {string} string "coverage is not supported in cluster mode yet"
// @Failure 500 {string} string
// @Router /api/tasks/{id}/restore-plan [post]
func (s *Server) handleRestorePlan(w http.ResponseWriter, r *http.Request, taskID string) {
	var body restorePlanRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	q, err := coverageQuery(body.At, body.GTID, body.Latest)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	plan, err := s.tasks.RestorePlan(taskID, q, body.FullBackupGTID)
	if err != nil {
		writeCoverageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func coverageQuery(atRaw, gtidRaw string, latest bool) (tasks.CoverageQuery, error) {
	atRaw = strings.TrimSpace(atRaw)
	gtidRaw = strings.TrimSpace(gtidRaw)
	var q tasks.CoverageQuery
	if atRaw != "" {
		at, err := tasks.ParsePITRDatetime(atRaw)
		if err != nil {
			return tasks.CoverageQuery{}, tasks.ErrInvalidCoverageAt
		}
		q.At = &at
	}
	q.GTID = gtidRaw
	q.Latest = latest
	return q, nil
}

func splitCoverageSource(raw string) (string, int, error) {
	raw = strings.TrimSpace(raw)
	colon := strings.LastIndex(raw, ":")
	if colon <= 0 || colon == len(raw)-1 {
		return "", 0, tasks.ErrInvalidCoverageSource
	}
	host := strings.TrimSpace(raw[:colon])
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	port, err := strconv.Atoi(raw[colon+1:])
	if err != nil || host == "" || port < 1 || port > 65535 {
		return "", 0, tasks.ErrInvalidCoverageSource
	}
	return host, port, nil
}

func writeCoverageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tasks.ErrTaskNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, tasks.ErrCoverageUnsupported):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	case errors.Is(err, tasks.ErrCoverageQuery),
		errors.Is(err, tasks.ErrCoverageExclusive),
		errors.Is(err, tasks.ErrRestoreTarget),
		errors.Is(err, tasks.ErrInvalidCoverageAt),
		errors.Is(err, tasks.ErrInvalidCoverageGTID),
		errors.Is(err, tasks.ErrCoverageGTIDFlavor),
		errors.Is(err, tasks.ErrInvalidCoverageSource),
		errors.Is(err, tasks.ErrInvalidStopGTID):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		msg := err.Error()
		if msg == "invalid gtid" || msg == "at and gtid cannot both be set" || msg == "at or gtid is required" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		writeServerError(w, err)
	}
}
