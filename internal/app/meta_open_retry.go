package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"

	"binlog_server/internal/config"
	"binlog_server/internal/meta"
	"binlog_server/internal/replication"
	"binlog_server/internal/tasks"
)

// metaStoreOpenBudget 是启动期调度重试的预算：重启撞上元数据闪断时
// 进程应原地等过这个窗口而不是直接退出（退出只会让 supervisor 拉起后再撞死）。
var metaStoreOpenBudget = 90 * time.Second

// openMetaStoreForRun 在元数据瞬时错误上退避重试，直到预算耗尽或出现永久错误。
// DSN/认证/schema 类错误立即返回；预算耗尽仍返回最后一个瞬时错误，让进程照旧退出。
func openMetaStoreForRun(ctx context.Context, cfg config.Config) (appMetaStore, error) {
	deadline := time.Now().Add(metaStoreOpenBudget)
	attempt := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		store, err := newAppMetaStoreForRun(cfg)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if store != nil {
				_ = store.Close()
			}
			return nil, ctxErr
		}
		if err == nil || !transientMetaOpen(err) {
			return store, err
		}
		attempt++
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, err
		}
		wait := time.Duration(attempt) * time.Second
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		if wait > remaining {
			wait = remaining
		}
		log.Printf("meta store open failed transiently; retrying attempt=%d err=%v", attempt, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if !time.Now().Before(deadline) {
			return nil, err
		}
	}
}

// Classify the cause, since the cluster probe wraps every failure with "session timeout flavor".
func transientMetaOpen(err error) bool {
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	// Auth and syntax/access-rule errors can contain arbitrary user and schema names.
	if dbErr, ok := err.(*mysqlDriver.MySQLError); ok {
		switch string(dbErr.SQLState[:2]) {
		case "28", "42":
			return false
		}
	}
	return os.IsTimeout(err) || meta.IsTransientMySQLError(err)
}

// metaStoreRunOptions 把打开的 meta 池同时注入调度器（任务/检查点/事件/文件/finding
// 存储）与 runner（checkpoint/file metadata），集群模式下再挂租约运行时。
func metaStoreRunOptions(mysqlStore appMetaStore, cluster bool, opts []tasks.Option, runnerOpts []replication.RunnerOption) ([]tasks.Option, []replication.RunnerOption, tasks.LeaseManager) {
	opts = append(opts, tasks.WithStore(mysqlStore))
	opts = append(opts, tasks.WithCheckpointReader(mysqlStore))
	opts = append(opts, tasks.WithEventStore(mysqlStore))
	opts = append(opts, tasks.WithFileStore(mysqlStore))
	if findingStore, ok := mysqlStore.(tasks.FindingStore); ok {
		opts = append(opts, tasks.WithFindingStore(findingStore))
	}
	runnerOpts = append(runnerOpts, replication.WithCheckpointStore(mysqlStore))
	runnerOpts = append(runnerOpts, replication.WithFileMetaStore(mysqlStore))
	var leaseManager tasks.LeaseManager
	if cluster {
		leaseManager = newClusterLeaseRuntimeForRun(mysqlStore)
		if column, ok := mysqlStore.(interface{ PendingDumpColumn() bool }); ok && !column.PendingDumpColumn() {
			log.Printf("%s", tasks.ClusterDumpFenceSchemaMessage)
		}
	}
	return opts, runnerOpts, leaseManager
}

// standaloneStoreRunOptions wires in-memory checkpoints and, when object upload
// is configured, a disk-backed sealed-file catalog for standalone mode without
// a metadata database.
func standaloneStoreRunOptions(cfg config.Config, uploadConfigured bool, opts []tasks.Option, runnerOpts []replication.RunnerOption) ([]tasks.Option, []replication.RunnerOption) {
	cpStore := tasks.NewMemoryCheckpointStore()
	opts = append(opts, tasks.WithCheckpointReader(cpStore))
	runnerOpts = append(runnerOpts, replication.WithCheckpointStore(cpStore))
	if uploadConfigured && strings.TrimSpace(cfg.DataDir) != "" {
		catalog := tasks.NewFileCatalogStore(cfg.DataDir)
		opts = append(opts, tasks.WithFileStore(catalog))
		runnerOpts = append(runnerOpts, replication.WithFileMetaStore(catalog))
	}
	return opts, runnerOpts
}

// acquireWorkerRegistrationForRun claims exclusive ownership of resolvedWorkerID
// in worker_registrations and starts the background renew loop. Standalone with
// meta_dsn uses the persisted per-data_dir node ID as session_id so a same-node
// crash restart re-acquires immediately while a second standalone instance with
// a different data_dir is rejected on startup.
func acquireWorkerRegistrationForRun(
	ctx context.Context,
	runCtx context.Context,
	runCancel context.CancelFunc,
	cfg config.Config,
	mysqlStore appMetaStore,
	resolvedWorkerID string,
	ownershipLost *atomic.Bool,
) (func(), error) {
	var (
		sessionID string
		err       error
	)
	if !isClusterMode(cfg) && strings.TrimSpace(cfg.DataDir) != "" {
		sessionID, err = standaloneWorkerSessionID(cfg.DataDir)
	} else {
		sessionID, err = generateWorkerSessionID()
	}
	if err != nil {
		return nil, err
	}
	registrationTTL := effectiveWorkerRegistrationTTL(cfg)
	ok, err := mysqlStore.AcquireWorkerRegistration(ctx, resolvedWorkerID, sessionID, registrationTTL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("worker_id is already in use: %s", resolvedWorkerID)
	}

	registrationCtx, registrationCancel := context.WithCancel(context.Background())
	go startWorkerRegistrationRenewLoop(
		registrationCtx,
		mysqlStore,
		resolvedWorkerID,
		sessionID,
		effectiveWorkerRegistrationRenewInterval(cfg, registrationTTL),
		registrationTTL,
		func() {
			ownershipLost.Store(true)
			runCancel()
		},
	)
	go func() {
		<-runCtx.Done()
		registrationCancel()
	}()
	cleanup := func() {
		registrationCancel()
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := mysqlStore.ReleaseWorkerRegistration(releaseCtx, resolvedWorkerID, sessionID); err != nil {
			log.Printf("worker registration release failed worker=%s session=%s err=%v", resolvedWorkerID, sessionID, err)
		}
	}
	return cleanup, nil
}

// standaloneWorkerSessionID derives a stable registration session ID for a
// standalone instance on a given host and data_dir: an immediate crash-restart
// on the same host+directory reuses the same session ID, while copying data_dir
// (including .node_id) to another path or host produces a distinct session ID.
func standaloneWorkerSessionID(dataDir string) (string, error) {
	nodeID, err := tasks.LoadOrCreateNodeID(dataDir)
	if err != nil {
		return "", err
	}
	cleanDir := strings.TrimSpace(dataDir)
	if absDir, absErr := filepath.Abs(cleanDir); absErr == nil {
		cleanDir = absDir
	} else {
		cleanDir = filepath.Clean(cleanDir)
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(nodeID + "\x00" + strings.TrimSpace(host) + "\x00" + cleanDir))
	return "standalone-" + hex.EncodeToString(sum[:16]), nil
}
