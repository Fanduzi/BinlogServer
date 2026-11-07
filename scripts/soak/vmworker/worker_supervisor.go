//go:build linux

// Package main supervises the private VM's owned worker and bridge.
// input: /etc/soak/agent.json, owned block devices, loopback HTTP requests.
// output: worker/bridge/fault child lifecycle and SOAK_WORKER_AGENT_*/SOAK_*_CHILD_EXIT markers.
// pos: runtime agent main for the private VM worker stage; raw facts only.
// note: no verdict, SQL, manifest, or workload logic lives here.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	agentConfigPath = "/etc/soak/agent.json"
	workerConfig    = "/etc/soak/worker.yaml"
	bridgeConfig    = "/etc/soak/vsock.json"
	workerBinary    = "/bin/binlog-server"
	bridgeBinary    = "/bin/vsock-bridge"
	mountPoint      = "/data-a"
	ownerMarker     = mountPoint + "/.soak-worker-owner"
	workerDataDir   = mountPoint + "/worker"
	workerLogPath   = mountPoint + "/worker.stdout.log"
	listenAddr      = "127.0.0.1:8082"
	workerHealthURL = "http://127.0.0.1:8081/healthz"
)

var childEnv = []string{"PATH=/bin", "HOME=/", "TZ=UTC", "GOMEMLIMIT=384MiB"}

type agentState struct {
	cfg          agentConfig
	bootID       string
	rootReadOnly bool
	dataSerial   string
	life         *lifecycle
	workerCmd    *exec.Cmd
	bridgeCmd    *exec.Cmd
	fault        *faultJob
}

func (s *agentState) setErr(err error) { s.life.setErr(err) }

func workerReady() bool {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(workerHealthURL)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func statusHandler(st *agentState) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !bearerAuthorized(r.Header.Get("Authorization"), st.cfg.Token) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		l := st.life
		l.mu.Lock()
		payload := map[string]any{
			"run":            st.cfg.Run,
			"boot_id":        st.bootID,
			"worker_running": l.worker != nil && !l.worker.finished(),
			"data_mounted":   l.mounted && !l.unmounted,
		}
		var pid any
		if st.workerCmd != nil && st.workerCmd.Process != nil {
			pid = st.workerCmd.Process.Pid
		}
		payload["worker_pid"] = pid
		var wexit any
		if l.worker != nil && l.worker.exitCode != nil {
			wexit = *l.worker.exitCode
		}
		payload["worker_exit"] = wexit
		l.mu.Unlock()
		payload["ready"] = workerReady()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(payload)
	}
}

// emitExit prints exactly one final raw lifecycle line. It is deferred
// before any post-config return so every path emits it once.
func emitExit(st *agentState) {
	// Snapshot fault facts BEFORE taking life.mu to keep lock order.
	var faultStarted bool
	var faultExit any
	if st.fault != nil {
		st.fault.mu.Lock()
		faultStarted = st.fault.started
		if st.fault.child != nil && st.fault.child.finished() &&
			st.fault.child.exitCode != nil {
			faultExit = *st.fault.child.exitCode
		}
		st.fault.mu.Unlock()
	}
	l := st.life
	l.mu.Lock()
	payload := map[string]any{
		"run":            st.cfg.Run,
		"boot_id":        st.bootID,
		"root_read_only": st.rootReadOnly,
		"data_serial":    st.dataSerial,
		"data_unmounted": l.unmounted,
		"error":          l.lastError,
	}
	for k, v := range faultFields(st.cfg.Fault, faultStarted, faultExit) {
		payload[k] = v
	}
	if st.workerCmd != nil && st.workerCmd.Process != nil {
		payload["worker_pid"] = st.workerCmd.Process.Pid
	}
	if l.worker != nil && l.worker.exitCode != nil {
		payload["worker_exit"] = *l.worker.exitCode
	}
	if l.bridge != nil && l.bridge.exitCode != nil {
		payload["bridge_exit"] = *l.bridge.exitCode
	}
	l.mu.Unlock()
	line, _ := json.Marshal(payload)
	fmt.Printf("SOAK_WORKER_AGENT_EXIT %s\n", line)
}

// watchChild records a child's wait result and closes its done channel.
func watchChild(st *agentState, proc *childProc, cmd *exec.Cmd, assign func(*int), drained <-chan struct{}) {
	if drained != nil {
		<-drained
	}
	err := cmd.Wait()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	st.life.mu.Lock()
	assign(&code)
	proc.waitErr = err
	st.life.mu.Unlock()
	close(proc.done)
}

// prepareMount validates ownership facts and mounts only /dev/vdb.
// Validation failures never force-unmount; foreign contents stay untouched.
func prepareMount(run string, onMounted func()) (string, error) {
	serial, err := os.ReadFile("/sys/block/vda/serial")
	if err != nil || !expectSerial(serial, run, "r") {
		return "", errors.New("root serial is not the owned disk")
	}
	serA, err := os.ReadFile("/sys/block/vdb/serial")
	if err != nil || !expectSerial(serA, run, "a") {
		return "", errors.New("data A serial is not the owned disk")
	}
	serB, err := os.ReadFile("/sys/block/vdc/serial")
	if err != nil || !expectSerial(serB, run, "b") {
		return "", errors.New("data B serial is not the owned disk")
	}
	var rootfs unix.Statfs_t
	if err := unix.Statfs("/", &rootfs); err != nil || rootfs.Flags&1 == 0 {
		return "", errors.New("root filesystem is not read-only")
	}
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		return "", err
	}
	if err := unix.Mount("/dev/vdb", mountPoint, "ext4", 0, ""); err != nil {
		return "", fmt.Errorf("mount data A: %w", err)
	}
	onMounted()
	var datafs unix.Statfs_t
	if err := unix.Statfs(mountPoint, &datafs); err != nil || datafs.Type != 0xEF53 {
		return "", errors.New("data A is not ext4")
	}
	capBytes := uint64(datafs.Blocks) * uint64(datafs.Bsize)
	// The floor keeps the provenance role (a fresh ext4 of the smallest
	// prepared image); the ceiling must cover whatever size prepare makes —
	// the clock task ingests at the live soak rate, so prepare now uses the
	// host requireImage maximum (attempt-13: 128MiB ENOSPC'd ~100s in at
	// 600 tps; attempt-15: this bound rejected the larger disk at boot).
	if capBytes < 112<<20 || capBytes > 2048<<20 {
		return "", fmt.Errorf("data A capacity %d outside 112MiB-2GiB", capBytes)
	}
	entries, err := os.ReadDir(mountPoint)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if freshEntries(names) {
		f, err := os.OpenFile(ownerMarker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		if _, err := f.WriteString(ownerMarkerContent(run)); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
	} else {
		info, err := os.Lstat(ownerMarker)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("data A is not owned by this run")
		}
		content, err := os.ReadFile(ownerMarker)
		if err != nil || validateOwnerMarker(content, run) != nil {
			return "", errors.New("data A is not owned by this run")
		}
	}
	if err := os.MkdirAll(workerDataDir, 0o755); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(serA)), nil
}

func run() (retErr error) {
	cfg, err := loadAgentConfig(agentConfigPath)
	if err != nil {
		return err
	}
	st := &agentState{cfg: cfg}
	l := &lifecycle{
		syncFn:    syscall.Sync,
		unmountFn: func() error { return unix.Unmount(mountPoint, 0) },
	}
	st.life = l
	defer func() {
		l.setErr(retErr)
		// A started clock child is joined BEFORE the ordered graceful
		// stop so no clock child outlives the agent; its wait result
		// joins the final error.
		if st.fault != nil {
			if cerr := st.fault.wait(25*time.Second, 3*time.Second); cerr != nil {
				l.setErr(cerr)
				retErr = errors.Join(retErr, cerr)
			}
		}
		retErr = errors.Join(retErr, l.gracefulStop())
		l.mu.Lock()
		if retErr == nil && l.lastError != "" {
			retErr = errors.New(l.lastError)
		}
		l.mu.Unlock()
		emitExit(st)
	}()

	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !cmdlineHasRun(string(cmdline), cfg.Run) {
		return errors.New("cmdline run does not match agent config")
	}
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || !validBootID(strings.TrimSpace(string(id))) {
		return errors.New("boot_id missing or malformed")
	}
	st.bootID = strings.TrimSpace(string(id))
	var rootfs unix.Statfs_t
	st.rootReadOnly = unix.Statfs("/", &rootfs) == nil && rootfs.Flags&1 != 0
	if st.dataSerial, err = prepareMount(cfg.Run, func() {
		l.mu.Lock()
		l.mounted = true
		l.mu.Unlock()
	}); err != nil {
		return err
	}

	// The fault child job exists only after every owned-disk/root/boot
	// fact has been validated; it is never started without an
	// authenticated POST. Only the boot-selected kind has a fixed probe
	// path and marker name; the other kind is never wired.
	faultProbe := map[string]string{
		"clock":    "/bin/clock-probe",
		"diskfull": "/bin/diskfull-probe",
	}
	faultMarker := map[string]string{
		"clock":    "SOAK_CLOCK_CHILD_EXIT",
		"diskfull": "SOAK_DISKFULL_CHILD_EXIT",
	}
	probePath, okPath := faultProbe[cfg.Fault]
	markerName, okMarker := faultMarker[cfg.Fault]
	if !okPath || !okMarker {
		return fmt.Errorf("unknown fault kind %q", cfg.Fault)
	}
	faultFactory := func() (*childProc, error) {
		cmd := exec.Command(probePath)
		cmd.Env = childEnv
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		proc := &childProc{
			name: cfg.Fault + "-probe",
			done: make(chan struct{}),
			// The probe is never signaled: its deferred cleanup must run.
			signal: func() error { return nil },
			kill:   cmd.Process.Kill,
		}
		go func() {
			werr := cmd.Wait()
			code := 0
			if werr != nil {
				if ee, ok := werr.(*exec.ExitError); ok {
					code = ee.ExitCode()
				} else {
					code = -1
				}
			}
			l.mu.Lock()
			proc.exitCode = &code
			proc.waitErr = werr
			l.mu.Unlock()
			// The provenance marker is emitted while done is still open
			// so a joined fault wait fully covers the marker writer.
			payload, _ := json.Marshal(map[string]any{
				"run": cfg.Run, "boot_id": st.bootID, "exit_code": code,
			})
			fmt.Printf("%s %s\n", markerName, payload)
			close(proc.done)
		}()
		return proc, nil
	}
	st.fault = newFaultJob(cfg, st.bootID, cfg.Fault, faultFactory)

	sched := &shutdownScheduler{}
	shutdownReq := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/status", statusHandler(st))
	mux.Handle("/shutdown", shutdownHandler(cfg, sched, shutdownReq))
	mux.HandleFunc("/faults/"+cfg.Fault, st.fault.handler)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       2 * time.Second,
	}
	listener, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		return fmt.Errorf("agent listen: %w", err)
	}
	// HTTP serving starts only after both children are installed; the bound
	// listener already exists so nothing races to the port meanwhile.
	serveErr := make(chan error, 1)
	serveDone := make(chan struct{})
	serving := false
	l.httpStop = func(ctx context.Context) error {
		stopErr := srv.Shutdown(ctx)
		closeErr := listener.Close()
		if errors.Is(closeErr, net.ErrClosed) {
			closeErr = nil
		}
		if stopErr != nil {
			stopErr = errors.Join(stopErr, srv.Close())
		}
		if serving {
			select {
			case <-serveDone:
			case <-ctx.Done():
				stopErr = errors.Join(stopErr, ctx.Err())
			}
		}
		return errors.Join(stopErr, closeErr)
	}

	bridge := exec.Command(bridgeBinary, bridgeConfig)
	bridge.Env = childEnv
	bridge.Stderr = os.Stderr
	bridgeOut, err := bridge.StdoutPipe()
	if err != nil {
		return err
	}
	if err := bridge.Start(); err != nil {
		return fmt.Errorf("bridge start: %w", err)
	}
	l.mu.Lock()
	st.bridgeCmd = bridge
	l.mu.Unlock()
	bridgeProc := &childProc{
		name:   "bridge",
		done:   make(chan struct{}),
		signal: func() error { return bridge.Process.Signal(unix.SIGUSR1) },
		kill:   bridge.Process.Kill,
	}
	l.mu.Lock()
	l.bridge = bridgeProc
	l.mu.Unlock()
	bridgeReady := make(chan error, 1)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(bridgeOut)
		for scanner.Scan() {
			line := scanner.Text()
			fmt.Println(line)
			if line == "SOAK_VSOCK_BRIDGE_READY" {
				select {
				case bridgeReady <- nil:
				default:
				}
			}
		}
		if err := scanner.Err(); err != nil {
			l.setErr(fmt.Errorf("bridge console: %w", err))
			_ = bridge.Process.Kill()
		}
	}()
	go watchChild(st, bridgeProc, bridge, func(c *int) {
		bridgeProc.exitCode = c
	}, scanDone)
	select {
	case err := <-bridgeReady:
		if err != nil {
			return err
		}
	case <-bridgeProc.done:
		return errors.New("bridge exited before ready")
	case <-time.After(15 * time.Second):
		return errors.New("bridge never became ready")
	}

	workerLog, err := os.OpenFile(workerLogPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	worker := exec.Command(workerBinary, "--config", workerConfig)
	worker.Env = childEnv
	worker.Stdout = workerLog
	worker.Stderr = workerLog
	if err := worker.Start(); err != nil {
		workerLog.Close()
		return fmt.Errorf("worker start: %w", err)
	}
	workerProc := &childProc{
		name:   "worker",
		done:   make(chan struct{}),
		signal: func() error { return worker.Process.Signal(syscall.SIGTERM) },
		kill:   worker.Process.Kill,
	}
	l.mu.Lock()
	st.workerCmd = worker
	l.worker = workerProc
	l.mu.Unlock()
	go watchChild(st, workerProc, worker, func(c *int) {
		workerProc.exitCode = c
	}, nil)
	if err := workerLog.Close(); err != nil {
		return err
	}

	serving = true
	go func() {
		defer close(serveDone)
		serveErr <- srv.Serve(listener)
	}()

	fmt.Println("SOAK_WORKER_AGENT_READY")
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	// Normal shutdown request performs the ordered cleanup and returns 0.
	// Signals and any unexpected child exit (including exit 0) mark failure
	// and run the same convergent cleanup before returning nonzero.
	return awaitStop(shutdownReq, signals, workerProc, bridgeProc, serveErr)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "worker-agent: %v\n", err)
		os.Exit(1)
	}
}
