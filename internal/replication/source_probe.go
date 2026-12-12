package replication

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"binlog_server/internal/tasks"

	sqlclient "github.com/go-mysql-org/go-mysql/client"
)

// sourceStartProber combines read-only startup checks (server identity and
// master status) onto a single source TCP connection so starting a task does
// not open separate connections per metadata query.
type sourceStartProber interface {
	ProbeSourceStart(ctx context.Context, source tasks.SourceConfig, requireStatus bool) (serverUUID string, status MasterStatus, statusOK bool, err error)
}

type startProbeResult struct {
	serverUUID   string
	start        tasks.StartConfig
	status       MasterStatus
	statusOK     bool
	statusProbed bool
}

func fetchServerUUIDOnConn(conn *sqlclient.Conn, flavor string) (string, error) {
	logBin, err := queryVariable(conn, "log_bin")
	if err != nil {
		return "", err
	}
	serverUUID, uuidErr := queryVariable(conn, "server_uuid")
	serverID, _ := queryVariable(conn, "server_id")
	domainID, _ := queryVariable(conn, "gtid_domain_id")
	return identityFromProbe(flavor, logBin, serverUUID, uuidErr, serverID, domainID)
}

// ProbeSourceStart reads source identity and current binlog status over one
// TCP connection. When requireStatus is false (FILE_POS/GTID), a master status
// error is non-fatal and returned as statusOK=false so startup still proceeds.
func (f *mysqlStatusFetcher) ProbeSourceStart(ctx context.Context, source tasks.SourceConfig, requireStatus bool) (string, MasterStatus, bool, error) {
	conn, err := connectSource(ctx, source)
	if err != nil {
		return "", MasterStatus{}, false, classifySourceError(err)
	}
	defer func() { _ = conn.Close() }()

	identity, err := fetchServerUUIDOnConn(conn, source.Flavor)
	if err != nil {
		return "", MasterStatus{}, false, classifySourceError(err)
	}
	endpoint := source.Host + ":" + strconv.FormatUint(uint64(source.Port), 10)
	status, statusErr := sourceBinlogStatus.read(endpoint, connStatusSQL{conn: conn})
	if statusErr != nil {
		if requireStatus {
			return "", MasterStatus{}, false, classifySourceError(statusErr)
		}
		return identity, MasterStatus{}, false, nil
	}
	return identity, status, true, nil
}

func (r *MySQLRunner) probeRunStart(ctx context.Context, task tasks.Task, requestedLatest bool) (startProbeResult, error) {
	var res startProbeResult
	var err error
	if prober, ok := r.fetcher.(sourceStartProber); ok {
		res.serverUUID, res.status, res.statusOK, err = prober.ProbeSourceStart(ctx, task.Source, requestedLatest)
		res.statusProbed = true
	} else {
		res.serverUUID, err = r.fetcher.FetchServerUUID(ctx, task.Source)
	}
	if err != nil {
		return startProbeResult{}, classifySourceError(err)
	}
	res.serverUUID = strings.TrimSpace(res.serverUUID)
	if res.serverUUID == "" {
		return startProbeResult{}, tasks.NewPermanentError(tasks.CodeSourceIdentityUnavailable, "empty source server_uuid")
	}
	if requestedLatest && res.statusOK {
		if res.status.File == "" || res.status.Pos == 0 {
			return startProbeResult{}, classifySourceError(fmt.Errorf("invalid master status: file=%q pos=%d", res.status.File, res.status.Pos))
		}
		res.start = tasks.StartConfig{
			Mode: tasks.StartModeFilePos,
			File: res.status.File,
			Pos:  res.status.Pos,
		}
		return res, nil
	}
	res.start, err = ResolveStart(ctx, task, r.fetcher)
	if err != nil {
		return startProbeResult{}, classifySourceError(err)
	}
	return res, nil
}
