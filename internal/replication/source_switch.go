// Package replication provides module-level functionality for replication.
// input: the stint chain recorded for a task directory (one line per stint; a failback A, B, A is three lines), the identity now reached at the task host:port, and that server's GTID executed and purged sets
// output: a plan that seals the previous stint's open segment (moved onto the current epoch first; a trailing unfinished transaction is cut before the rename, so the sealed bytes hold complete transactions only) and continues with COM_BINLOG_DUMP_GTID under a new stint prefix ({identity}, or {identity}~{n} when the chain returns to that server), or a permanent SOURCE_SWITCHOVER error naming both identities that leaves the open segment open so a later Start resumes or decides again; a dump error before the next event, including MySQL 1236, uses the same plan
// pos: VIP switch decision used by the replication runner before a byte from the new server is written
// note: if this file changes, update this header and module README.md.
package replication

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"binlog_server/internal/binlog"
	"binlog_server/internal/tasks"
)

const (
	sourceChainFile   = ".source-chain"
	sourceResumeGTID  = ".source-resume-gtid"
	sourceSwitchEvent = "SOURCE_SWITCHOVER"
)

// errSwitchRestart tells the dump loop to open a GTID dump on the new server.
// The event that discovered the switch is not written.
var errSwitchRestart = fmt.Errorf("restart dump after source switch")

// switchGTIDProbe reads GTID_SUBSET / GTID_SUBTRACT on the server at host:port.
type switchGTIDProbe interface {
	ProbeSwitchGTID(ctx context.Context, source tasks.SourceConfig, ours string) (haveOurs bool, missing string, missingPurged bool, err error)
}

// sourceSession is the identity this dump is allowed to append to.
// original is the first server, whose files keep the source basename.
// active is the server the open segment belongs to. chain is one line per
// stint: a failback A, B, A has three lines. A later stint's files are named
// {prefix}.{source basename}, where the prefix is tasks.SourceStintPrefixes:
// the identity on that server's first stint, {identity}~{n} on its n-th, so a
// failback never reuses a name the server wrote before the switch.
type sourceSession struct {
	// dir is the directory that holds this task's segments. Takeover keeps
	// writing there, so the identity chain lives next to those files and
	// does not create a second task directory on the new worker.
	dir        string
	original   string
	active     string
	chain      []string
	seenConn   uint32
	resumeGTID string
}

// activePrefix is the file-name prefix of the last stint. The first stint has none.
func (s *sourceSession) activePrefix() string {
	return chainActivePrefix(s.chain)
}

func (s *sourceSession) diskName(serverFile string) string {
	return diskSourceName(s.activePrefix(), serverFile)
}

func (s *sourceSession) serverName(name string) string {
	return serverBinlogName(name, s.chain)
}

func (s *sourceSession) owns(name string) bool {
	return nameBelongs(name, s.chain, s.activePrefix())
}

func chainActivePrefix(chain []string) string {
	if len(chain) == 0 {
		return ""
	}
	prefixes := tasks.SourceStintPrefixes(chain)
	return prefixes[len(prefixes)-1]
}

// diskSourceName adds the stint prefix to a source binlog name. An empty
// prefix (the first stint) keeps the name.
func diskSourceName(prefix, serverFile string) string {
	serverFile = strings.TrimSpace(serverFile)
	if serverFile == "" || prefix == "" {
		return serverFile
	}
	if strings.HasPrefix(serverFile, prefix+".") {
		return serverFile
	}
	return prefix + "." + serverFile
}

// serverBinlogName removes the longest stint prefix of chain from name.
func serverBinlogName(name string, chain []string) string {
	name = strings.TrimSpace(name)
	best := ""
	for _, prefix := range tasks.SourceStintPrefixes(chain) {
		if prefix != "" && strings.HasPrefix(name, prefix+".") && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return name
	}
	return strings.TrimPrefix(name, best+".")
}

// nameBelongs reports that name was written on the stint with this prefix.
func nameBelongs(name string, chain []string, prefix string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if prefix == "" {
		return serverBinlogName(name, chain) == name
	}
	return strings.HasPrefix(name, prefix+".") && serverBinlogName(name, chain) == strings.TrimPrefix(name, prefix+".")
}

type switchAction int

const (
	switchSame switchAction = iota
	switchAdopt
	switchContinue
	switchStop
)

type switchPlan struct {
	action  switchAction
	message string
	detail  string
}

// planSourceSwitch decides whether a VIP that now reaches a different server
// can continue. captured means this task already has a checkpoint or a local
// event. ours is the executed GTID set. haveOurs, missing, and missingPurged
// come from the new server. probed is false when those three were not read.
func planSourceSwitch(flavor, oldID, newID, ours string, captured, probed, haveOurs bool, missing string, missingPurged bool, file string, pos uint32) switchPlan {
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	ours = strings.TrimSpace(ours)
	if oldID == "" || oldID == newID {
		return switchPlan{action: switchSame}
	}
	detail := switchDetail(oldID, newID, ours, file, pos)
	if !captured && ours == "" {
		return switchPlan{
			action:  switchAdopt,
			message: fmt.Sprintf("source switched from %s to %s before any transaction was stored; continuing with the configured start", oldID, newID),
			detail:  detail,
		}
	}
	if !strings.EqualFold(strings.TrimSpace(flavor), "mysql") {
		return switchPlan{
			action:  switchStop,
			message: switchStopMessage(oldID, newID, "MariaDB has no usable GTID path for a source switch"),
			detail:  detail,
		}
	}
	if ours == "" {
		return switchPlan{
			action:  switchStop,
			message: switchStopMessage(oldID, newID, "This backup has no GTID set, so the old source file and position cannot be applied to the new source"),
			detail:  detail,
		}
	}
	if !probed {
		return switchPlan{
			action:  switchStop,
			message: switchStopMessage(oldID, newID, "The new source GTID state could not be read"),
			detail:  detail,
		}
	}
	if !haveOurs {
		return switchPlan{
			action:  switchStop,
			message: switchStopMessage(oldID, newID, "The new primary is missing transactions this backup already has"),
			detail:  detail,
		}
	}
	if strings.TrimSpace(missing) != "" && missingPurged {
		return switchPlan{
			action:  switchStop,
			message: switchStopMessage(oldID, newID, "The new primary has purged transactions this backup does not have yet, so they cannot be copied"),
			detail:  detail,
		}
	}
	at := ours
	if file != "" && pos != 0 {
		at = fmt.Sprintf("%s:%d gtid_set=%s", file, pos, ours)
	}
	return switchPlan{
		action:  switchContinue,
		message: fmt.Sprintf("source switched from %s to %s at %s; continuing from the executed GTID set", oldID, newID, at),
		detail:  detail,
	}
}

func switchStopMessage(oldID, newID, why string) string {
	return fmt.Sprintf("source switched from %s to %s. %s. Start a new task against the new primary and keep this backup. This task will not mix the two servers.", oldID, newID, why)
}

func switchDetail(oldID, newID, gtid, file string, pos uint32) string {
	return fmt.Sprintf("old=%s new=%s gtid_set=%s file=%s pos=%d", oldID, newID, gtid, file, pos)
}

func (r *MySQLRunner) emitSwitch(taskID string, plan switchPlan) {
	if r == nil || plan.message == "" {
		return
	}
	r.dumpMu.Lock()
	fn := r.onSourceSwitch
	r.dumpMu.Unlock()
	if fn == nil {
		return
	}
	fn(taskID, tasks.SourceSwitchNotice{
		Message:   plan.message,
		Detail:    plan.detail,
		Continued: plan.action == switchContinue || plan.action == switchAdopt,
	})
}

func (r *MySQLRunner) sourceDir(taskID string) string {
	if r == nil || strings.TrimSpace(r.dataDir) == "" || strings.TrimSpace(taskID) == "" {
		return ""
	}
	return filepath.Join(r.dataDir, taskID)
}

func loadSourceChain(dir string) []string {
	if dir == "" {
		return nil
	}
	body, err := os.ReadFile(filepath.Join(dir, sourceChainFile))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func loadResumeGTID(dir string) string {
	if dir == "" {
		return ""
	}
	body, err := os.ReadFile(filepath.Join(dir, sourceResumeGTID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

func writeSourceChain(dir string, chain []string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, sourceChainFile), strings.Join(chain, "\n")+"\n")
}

func writeResumeGTID(dir, gtid string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, sourceResumeGTID), strings.TrimSpace(gtid)+"\n")
}

func clearResumeGTID(dir string) {
	if dir == "" {
		return
	}
	_ = os.Remove(filepath.Join(dir, sourceResumeGTID))
}

func writeAtomic(path, body string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// appendIdentity starts a new stint. A server already earlier in the chain
// (a failback) is a new stint with its own prefix. Only the current server
// again is not a new stint.
func appendIdentity(chain []string, id string) []string {
	id = strings.TrimSpace(id)
	if id == "" {
		return chain
	}
	if len(chain) > 0 && chain[len(chain)-1] == id {
		return chain
	}
	out := make([]string, 0, len(chain)+1)
	out = append(out, chain...)
	return append(out, id)
}

// prepareSourceIdentity records the first server, or decides a switch before
// the writer opens. A continue result replaces start with the executed GTID set.
// A stop result seals an open segment from the old server and returns SOURCE_SWITCHOVER.
func (r *MySQLRunner) prepareSourceIdentity(ctx context.Context, task tasks.Task, connected string, start tasks.StartConfig, stored binlog.Checkpoint, checkpointExists bool, gtidFallback string, freshLatest bool, segmentDir string) (*sourceSession, tasks.StartConfig, error) {
	connected = strings.TrimSpace(connected)
	dir := segmentDir
	if dir == "" {
		dir = r.sourceDir(task.ID)
	}
	chain := loadSourceChain(dir)
	session := &sourceSession{dir: dir, active: connected, chain: chain}
	if len(chain) > 0 {
		session.original = chain[0]
	}
	if len(chain) == 0 {
		session.original = connected
		session.chain = []string{connected}
		if err := writeSourceChain(dir, session.chain); err != nil {
			return nil, start, err
		}
		return session, start, nil
	}
	recorded := chain[len(chain)-1]
	session.active = recorded
	// A FILE_POS resume is only meaningful in the file space of the source
	// that wrote it: file numbering is per-server and a checkpoint position
	// recorded under another identity lands past uncovered events (attempt-21
	// R2 anchored mid-000278 on the new source and skipped 7849 committed
	// GTIDs forever). When the resume file's stint owner is not the connected
	// source, the GTID set is the only honest resume — it names stored
	// coverage directly and cannot skip forward.
	if start.Mode == tasks.StartModeFilePos && start.File != "" {
		if idx := tasks.SourceStintOf(start.File, chain); idx >= 0 && chain[idx] != connected && strings.TrimSpace(gtidFallback) != "" {
			start = tasks.StartConfig{Mode: tasks.StartModeGTID, GTIDSet: strings.TrimSpace(gtidFallback)}
		}
	}
	if recorded == connected {
		marker := loadResumeGTID(dir)
		session.resumeGTID = marker
		if marker != "" && !session.owns(start.File) {
			if err := r.sealForeignOpens(ctx, task, dir, session.chain); err != nil {
				return nil, start, err
			}
			start = tasks.StartConfig{Mode: tasks.StartModeGTID, GTIDSet: marker}
			return session, start, nil
		}
		if marker != "" && session.owns(start.File) {
			clearResumeGTID(dir)
			session.resumeGTID = ""
		}
		session.active = recorded
		return session, start, nil
	}

	_, _, local := binlog.DurableResume(r.dataDir, task.ID)
	captured := local || (checkpointExists && strings.TrimSpace(stored.File) != "")
	ours := strings.TrimSpace(gtidFallback)
	if ours == "" && task.Start.Mode == tasks.StartModeGTID {
		ours = strings.TrimSpace(task.Start.GTIDSet)
	}
	file, pos := stored.File, stored.Pos
	if file == "" {
		file, pos = start.File, start.Pos
	}
	// The switch event names the source binlog, not the stint prefix on disk.
	file = serverBinlogName(file, chain)
	if !captured && ours == "" && freshLatest {
		plan := planSourceSwitch(task.Source.Flavor, recorded, connected, "", false, false, false, "", false, file, pos)
		session.chain = appendIdentity(chain, connected)
		session.original = session.chain[0]
		session.active = connected
		if err := writeSourceChain(dir, session.chain); err != nil {
			return nil, start, err
		}
		r.emitSwitch(task.ID, plan)
		return session, start, nil
	}
	plan, err := r.decideSwitch(ctx, task, recorded, connected, ours, true, file, pos)
	if err != nil {
		return nil, start, err
	}
	if plan.action == switchStop {
		if sealErr := r.sealForeignOpens(ctx, task, dir, chain); sealErr != nil {
			return nil, start, sealErr
		}
		r.emitSwitch(task.ID, plan)
		return nil, start, tasks.NewPermanentError(tasks.CodeSourceSwitchover, plan.message)
	}
	// Seal against the chain with the new stint: the previous stint's open
	// segment (left open by a stop, or by a crash) is sealed under its owner.
	// Keeping it open lost it, because the new stint opens a new epoch and
	// cleanupStaleOpenFiles drops every other epoch's open file.
	next := appendIdentity(chain, connected)
	if err := r.sealForeignOpens(ctx, task, dir, next); err != nil {
		return nil, start, err
	}
	session.chain = next
	session.original = session.chain[0]
	session.active = connected
	session.resumeGTID = ours
	if err := writeSourceChain(dir, session.chain); err != nil {
		return nil, start, err
	}
	if err := writeResumeGTID(dir, ours); err != nil {
		return nil, start, err
	}
	r.emitSwitch(task.ID, plan)
	return session, tasks.StartConfig{Mode: tasks.StartModeGTID, GTIDSet: ours}, nil
}

func (r *MySQLRunner) decideSwitch(ctx context.Context, task tasks.Task, oldID, newID, ours string, captured bool, file string, pos uint32) (switchPlan, error) {
	flavor := strings.TrimSpace(task.Source.Flavor)
	if flavor == "" {
		flavor = "mysql"
	}
	probed, haveOurs, missing, missingPurged := false, false, "", false
	if strings.EqualFold(flavor, "mysql") && strings.TrimSpace(ours) != "" {
		var err error
		haveOurs, missing, missingPurged, err = r.probeSwitch(ctx, task.Source, ours)
		if err != nil {
			return switchPlan{}, err
		}
		probed = true
	}
	return planSourceSwitch(flavor, oldID, newID, ours, captured, probed, haveOurs, missing, missingPurged, file, pos), nil
}

func (r *MySQLRunner) probeSwitch(ctx context.Context, source tasks.SourceConfig, ours string) (bool, string, bool, error) {
	prober, ok := r.fetcher.(switchGTIDProbe)
	if !ok || r.fetcher == nil {
		return false, "", false, fmt.Errorf("source does not report GTID state")
	}
	have, missing, purged, err := prober.ProbeSwitchGTID(ctx, source, ours)
	if err != nil {
		return false, "", false, classifySourceError(err)
	}
	return have, missing, purged, nil
}

// noteDumpIdentity runs before an event is written.
// A new connection to the same server continues.
// A different server seals the open segment, then either restarts a GTID dump
// or returns SOURCE_SWITCHOVER. The event itself is left unwritten.
func (r *MySQLRunner) noteDumpIdentity(ctx context.Context, task tasks.Task, session *sourceSession, syncer binlogSyncer, ours, file string, pos uint32, seal func(owner string) error) error {
	if session == nil || syncer == nil {
		return nil
	}
	id := dumpConnectionID(syncer)
	if id == 0 || id == session.seenConn {
		return nil
	}
	if r.fetcher == nil {
		return nil
	}
	next, err := r.fetcher.FetchServerUUID(ctx, task.Source)
	if err != nil {
		return classifySourceError(err)
	}
	next = strings.TrimSpace(next)
	if next == "" || next == session.active {
		session.seenConn = id
		return nil
	}
	return r.applySwitch(ctx, task, session, next, ours, file, pos, seal)
}

// noteStreamErrorIdentity runs when the dump returns an error before the next
// event. MySQL 1236 from a new primary is a source switch, not a purged binlog
// on the server that wrote the open segment. The same identity, an empty
// answer, or a failed read leaves the original error unchanged.
func (r *MySQLRunner) noteStreamErrorIdentity(ctx context.Context, task tasks.Task, session *sourceSession, ours, file string, pos uint32, seal func(owner string) error) error {
	if session == nil || r.fetcher == nil {
		return nil
	}
	next, err := r.fetcher.FetchServerUUID(ctx, task.Source)
	if err != nil {
		return nil
	}
	next = strings.TrimSpace(next)
	if next == "" || next == session.active {
		return nil
	}
	return r.applySwitch(ctx, task, session, next, ours, file, pos, seal)
}

func (r *MySQLRunner) applySwitch(ctx context.Context, task tasks.Task, session *sourceSession, next, ours, file string, pos uint32, seal func(owner string) error) error {
	plan, err := r.decideSwitch(ctx, task, session.active, next, ours, true, file, pos)
	if err != nil {
		return err
	}
	if plan.action == switchStop {
		// A stop keeps the open segment open, like a stop found at connect
		// time. The checkpoint still names it, so a later Start can resume it
		// (the address points back at this server) or decide again; sealing it
		// here left that checkpoint on a file that is no longer open, and every
		// later Start failed with SEGMENT_NOT_ON_WORKER.
		r.emitSwitch(task.ID, plan)
		return tasks.NewPermanentError(tasks.CodeSourceSwitchover, plan.message)
	}
	owner := session.active
	if owner == "" {
		owner = session.original
	}
	if seal != nil {
		if err := seal(owner); err != nil {
			return err
		}
	}
	dir := session.dir
	if dir == "" {
		dir = r.sourceDir(task.ID)
	}
	session.chain = appendIdentity(session.chain, next)
	if session.original == "" && len(session.chain) > 0 {
		session.original = session.chain[0]
	}
	session.active = next
	session.resumeGTID = ours
	session.seenConn = 0
	if err := writeSourceChain(dir, session.chain); err != nil {
		return err
	}
	if err := writeResumeGTID(dir, ours); err != nil {
		return err
	}
	r.emitSwitch(task.ID, plan)
	return errSwitchRestart
}

// sealForeignOpens seals open segments that do not belong to the last stint
// of chain. The object key uses the identity of the stint that wrote the file.
func (r *MySQLRunner) sealForeignOpens(ctx context.Context, task tasks.Task, dir string, chain []string) error {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	active := chainActivePrefix(chain)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		named, ok := binlog.ClassifySegment(entry.Name())
		if !ok || !named.Open {
			continue
		}
		if len(chain) > 0 && nameBelongs(named.Source, chain, active) {
			continue
		}
		owner := ""
		if i := tasks.SourceStintOf(named.Source, chain); i >= 0 {
			owner = chain[i]
		}
		path := filepath.Join(dir, entry.Name())
		// A stop leaves the open segment on the epoch that wrote it; a later
		// Start runs on a new epoch. Move it onto this epoch first, as a
		// resume does, so the seal (and the lease check) uses this epoch.
		if task.Epoch > 0 && named.Epoch != task.Epoch {
			moved := filepath.Join(dir, openFileName(named.Source, task.Epoch))
			if _, err := os.Stat(moved); err == nil {
				return fmt.Errorf("open segment %s and %s both exist", entry.Name(), filepath.Base(moved))
			} else if !os.IsNotExist(err) {
				return err
			}
			if err := os.Rename(path, moved); err != nil {
				return err
			}
			path = moved
		}
		if err := r.sealOpenSegmentFile(ctx, task, path, owner); err != nil {
			return err
		}
	}
	return nil
}

func (r *MySQLRunner) sealOpenSegmentFile(ctx context.Context, task tasks.Task, path, owner string) error {
	if path == "" {
		return nil
	}
	// Cut a trailing unfinished transaction before sealing, the same way
	// reconcileOpenTail does on a resume: the GTID set the next dump requests
	// only covers complete transactions, so the source sends the unfinished
	// one again whole. A sealed segment that keeps those bytes counts its
	// GTID as stored and the re-sent copy reports SEGMENT_OVERLAP (h1run9
	// attempt-7: a-side mysql-bin.000127 sealed with GTID 3970180's header
	// and a cut Table_map; the b-side segment then stored it again).
	if tail, ok := binlog.ScanOpenTail(path); ok && tail.Truncate {
		info, statErr := os.Stat(path)
		switch {
		case statErr != nil || tail.CutOffset <= 0 || tail.CutOffset > info.Size():
		case func() bool { cutErr := truncateFile(path, tail.CutOffset); return cutErr != nil }():
			log.Printf("open tail truncate failed on seal task=%s path=%s offset=%d", task.ID, path, tail.CutOffset)
			r.signalFail(tasks.Finding{TaskID: task.ID, Kind: tasks.FindingOpenTailCutFailed, Subject: tail.File, Severity: tasks.FindingCritical,
				Detail: fmt.Sprintf("could not cut unfinished transaction %s at offset %d of %s while sealing on a source switch; the segment seals with the partial transaction and its GTID is counted stored", tail.PartialGTID, tail.CutOffset, path)})
		default:
			log.Printf("open tail cut unfinished transaction on seal task=%s path=%s gtid=%s offset=%d", task.ID, path, tail.PartialGTID, tail.CutOffset)
		}
	}
	// The name change (remove or seal) runs under the chain lock so a
	// health-evaluator snapshot never sees a catalog row naming the open
	// copy beside the sealed file it became (phantom SEGMENT_OVERLAP, h1run9).
	release := func() {}
	if r.chainGate != nil {
		release = r.chainGate.HoldChain(task.ID)
	}
	defer release()
	if !segmentHasEvents(path) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	start, end, ok := binlog.SegmentPositions(path)
	if !ok {
		start, end = 4, 4
	}
	created := time.Now()
	if info, err := os.Stat(path); err == nil {
		created = info.ModTime()
	}
	meta, err := r.sealLocalFile(ctx, task, owner, path, start, end, created, time.Now())
	if err != nil {
		return err
	}
	release()
	return r.uploadSealed(ctx, meta)
}

// ProbeSwitchGTID reports whether ours is contained in @@gtid_executed and
// whether every transaction the server has that ours does not is still in the binlogs.
func (f *mysqlStatusFetcher) ProbeSwitchGTID(ctx context.Context, source tasks.SourceConfig, ours string) (bool, string, bool, error) {
	ours = strings.TrimSpace(ours)
	if !safeGTIDText(ours) {
		return false, "", false, fmt.Errorf("invalid gtid set")
	}
	conn, err := connectSource(ctx, source)
	if err != nil {
		return false, "", false, classifySourceError(err)
	}
	defer conn.Close()
	// The third result is true when ANY transaction absent from ours is
	// purged — even while other missing transactions are still available in
	// the binlogs (gtid_purged is a subset of gtid_executed).
	query := fmt.Sprintf(
		"SELECT GTID_SUBSET('%s', @@global.gtid_executed), GTID_SUBTRACT(@@global.gtid_executed, '%s'), GTID_SUBTRACT(@@global.gtid_purged, '%s') <> ''",
		ours, ours, ours,
	)
	result, err := conn.Execute(query)
	if err != nil {
		return false, "", false, classifySourceError(err)
	}
	if result == nil || result.Resultset == nil || result.Resultset.RowNumber() == 0 {
		return false, "", false, fmt.Errorf("empty gtid switch probe")
	}
	haveText, err := result.GetString(0, 0)
	if err != nil {
		return false, "", false, err
	}
	missing, err := result.GetString(0, 1)
	if err != nil {
		return false, "", false, err
	}
	purgedText, err := result.GetString(0, 2)
	if err != nil {
		return false, "", false, err
	}
	return strings.TrimSpace(haveText) == "1", strings.TrimSpace(missing), strings.TrimSpace(purgedText) == "1", nil
}

func safeGTIDText(s string) bool {
	if s == "" || len(s) > 1024*1024 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		case r == ':' || r == '-' || r == ',' || r == '\n' || r == ' ':
		default:
			return false
		}
	}
	return true
}
