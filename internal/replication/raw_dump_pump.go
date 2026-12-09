package replication

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"binlog_server/internal/tasks"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

var (
	errRawReopened     = errors.New("raw dump reopened")
	rawIdlePollForTest time.Duration
)

// pumpRaw runs the direct single-goroutine streaming loop for rawDumpStreamer,
// supporting both Async group commit and Batched Semi-Sync group-commit ACKs.
func (l *runLoop) pumpRaw() error {
	stopProbe := l.startSourceGTIDProbe()
	defer stopProbe()

	for {
		st, ok := l.dump.streamer.(*rawDumpStreamer)
		if !ok {
			return l.pump(!l.task.Source.SemiSync)
		}
		err := l.pumpRawSession(st)
		if errors.Is(err, errSwitchRestart) {
			if err := l.reopenAfterSwitch(); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, errRawReopened) {
			continue
		}
		return streamEnded(l.ctx, err)
	}
}

func (l *runLoop) nextRawWaitTimeout(st *rawDumpStreamer) (wait time.Duration, flushed bool, err error) {
	if !st.semiSyncActive && l.seg.hasStagedCommits() {
		rem := l.seg.groupCommitRemaining()
		if rem <= 0 {
			return 0, true, l.seg.flushGroupCommit()
		}
		return rem, false, nil
	}
	if l.seg != nil && l.seg.hasUnsaved && checkpointBatchWindow > 0 {
		rem := l.seg.unsavedCheckpointRemaining()
		if rem <= 0 {
			return 0, true, l.seg.flushCheckpointAsync()
		}
		if rawIdlePollForTest > 0 && rawIdlePollForTest < rem {
			return rawIdlePollForTest, false, nil
		}
		return rem, false, nil
	}
	if rawIdlePollForTest > 0 {
		return rawIdlePollForTest, false, nil
	}
	return idlePollInterval, false, nil
}

func (l *runLoop) handleRawReadTimeout(st *rawDumpStreamer, lastRead func() time.Time, flushAndACK func() error, pendingACK bool) error {
	if silent := l.r.now().Sub(lastRead()); silent >= l.r.dumpReadTimeout() {
		l.r.signalFail(tasks.Finding{TaskID: l.task.ID, Kind: tasks.FindingDumpStalled, Severity: tasks.FindingWarning,
			Detail: fmt.Sprintf("dump received nothing, not even a heartbeat, for %s at %s:%d; reconnecting", silent.Truncate(time.Second), l.seg.name, l.seg.pos)})
		l.dump.stalled = true
		return dumpStalled(fmt.Sprintf("dump silent for %s at %s:%d", silent.Truncate(time.Second), l.seg.name, l.seg.pos))
	}
	if pendingACK {
		return flushAndACK()
	}
	if !st.semiSyncActive && l.seg.hasStagedCommits() {
		return l.seg.flushGroupCommit()
	}
	if l.seg != nil && l.seg.hasUnsaved && checkpointBatchWindow > 0 && l.seg.unsavedCheckpointRemaining() <= 0 {
		return l.seg.flushCheckpointAsync()
	}
	l.runIdleTipProbe(lastRead)
	return nil
}

func (l *runLoop) pumpRawSession(st *rawDumpStreamer) error {
	l.seg.batchedSemiSync = st.semiSyncActive
	defer func() {
		l.seg.batchedSemiSync = false
		releaseRawDumpReader(st.br)
		st.br = nil
	}()

	mark := l.r.recvMark(l.task.ID, st)
	stopWatch := make(chan struct{})
	ckptFatalCh := l.seg.asyncCheckpointFatalCh()
	go func() {
		select {
		case <-l.ctx.Done():
			st.abort()
		case <-ckptFatalCh:
			st.abort()
		case <-stopWatch:
		}
	}()
	defer close(stopWatch)

	lastRead := func() time.Time {
		if at := l.r.socketLast(l.task.ID); !at.IsZero() {
			return at
		}
		return mark.last()
	}

	var (
		pendingACK    bool
		pendingACKPos gomysql.Position
		batchTxns     int
	)

	flushAndACK := func() error {
		if err := l.seg.flushGroupCommit(); err != nil {
			return err
		}
		if pendingACK {
			if err := st.replySemiSyncACK(pendingACKPos); err != nil {
				return classifySourceError(err)
			}
			pendingACK = false
			batchTxns = 0
		}
		return nil
	}

	readTimeout := l.r.dumpReadTimeout()

	for {
		if ckptErr := l.seg.asyncCheckpointErr(); ckptErr != nil {
			return ckptErr
		}
		if st.br.Buffered() == 0 {
			if pendingACK {
				if err := flushAndACK(); err != nil {
					return err
				}
			}
			wait, flushed, err := l.nextRawWaitTimeout(st)
			if err != nil {
				return err
			}
			if flushed {
				continue
			}
			if err := st.waitNextByte(wait, readTimeout); err != nil {
				if l.ctx.Err() != nil {
					return l.ctx.Err()
				}
				if ckptErr := l.seg.asyncCheckpointErr(); ckptErr != nil {
					return ckptErr
				}
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					if err := l.handleRawReadTimeout(st, lastRead, flushAndACK, pendingACK); err != nil {
						return err
					}
					continue
				}
				return l.handleRawStreamError(err, lastRead)
			}
		}

		ev, needACK, eof, err := st.readNextEvent()
		if err != nil {
			if l.ctx.Err() != nil {
				return l.ctx.Err()
			}
			if ckptErr := l.seg.asyncCheckpointErr(); ckptErr != nil {
				return ckptErr
			}
			return l.handleRawStreamError(err, lastRead)
		}
		if eof || ev == nil {
			continue
		}
		l.dump.reconnects = 0
		l.dump.sawEvent = true
		if !mark.isResolved() && mark.touch(l.r.now()) {
			l.r.signalOK(l.task.ID, tasks.FindingDumpStalled, "")
		}

		// Flush & ACK any prior file's pending semi-sync commits before a rotate
		// switches files so the ACK names the file those positions belong to.
		if ev.Header.EventType == replication.ROTATE_EVENT && pendingACK {
			if err := flushAndACK(); err != nil {
				return err
			}
		}

		if err := l.handleEvent(ev); err != nil {
			return err
		}

		if needACK {
			pendingACK = true
			pendingACKPos = st.nextPos
			batchTxns++
			if st.br.Buffered() == 0 || batchTxns >= semiSyncMaxBatchTxns || len(l.seg.pendingBytes) >= groupCommitMaxBytes || isSemiSyncBoundaryEvent(ev.Header.EventType) {
				if err := flushAndACK(); err != nil {
					return err
				}
			}
		}
	}
}

func isSemiSyncBoundaryEvent(t replication.EventType) bool {
	return t == replication.ROTATE_EVENT || t == replication.HEARTBEAT_EVENT || t == replication.HEARTBEAT_LOG_EVENT_V2
}

func (l *runLoop) runIdleTipProbe(lastRead func() time.Time) {
	budget := tipProbeTimeout
	if left := l.r.dumpReadTimeout() - l.r.now().Sub(lastRead()); left < budget {
		budget = max(left, 100*time.Millisecond)
	}
	tip := l.r.confirmIdleAtTip(l.ctx, l.task.Source, l.seg.name, l.seg.pos, budget)
	l.atTip = tip
	if l.r.progressReporter != nil {
		eventAt := time.Time{}
		if tip {
			eventAt = time.Now().UTC()
		}
		l.r.progressReporter.ReportReplicationProgress(l.task.ID, eventAt, l.seg.name, l.seg.pos, tip)
	}
}

func (l *runLoop) handleRawStreamError(err error, lastRead func() time.Time) error {
	if silent := l.r.now().Sub(lastRead()); silent >= l.r.dumpReadTimeout()-l.r.stallSlack() {
		l.r.signalFail(tasks.Finding{TaskID: l.task.ID, Kind: tasks.FindingDumpStalled, Severity: tasks.FindingWarning,
			Detail: fmt.Sprintf("dump received nothing, not even a heartbeat, for %s at %s:%d; reconnecting: %v", silent.Truncate(time.Second), l.seg.name, l.seg.pos, err)})
		l.dump.stalled = true
		return dumpStalled(fmt.Sprintf("dump silent for %s at %s:%d: %v", silent.Truncate(time.Second), l.seg.name, l.seg.pos, err))
	}
	if switched := l.r.noteStreamErrorIdentity(l.ctx, l.task, l.session, l.executed.current(), l.seg.name, l.seg.pos, l.seg.seal); switched != nil {
		return switched
	}
	if !l.dump.sawEvent && !l.dump.gtidFallbackUsed && l.start.Mode == tasks.StartModeFilePos && mysqlError1236(err) && strings.TrimSpace(l.gtidFallback) != "" {
		if fbErr := l.fallbackToGTID(); fbErr != nil {
			return fbErr
		}
		return errRawReopened
	}
	classified := classifySourceError(err)
	if tasks.IsSourceUnreachable(classified) && l.dump.reconnects < maxDumpReconnectAttempts {
		l.dump.reconnects++
		if waitErr := waitDumpReconnect(l.ctx); waitErr != nil {
			return waitErr
		}
		if reopenErr := l.reopenDurableDump(); reopenErr != nil {
			return reopenErr
		}
		return errRawReopened
	}
	return resumePurgedWithoutGTID(classified, l.start.Mode, l.gtidFallback)
}
