package replication

import (
	"context"
	"testing"
	"time"

	"binlog_server/internal/tasks"
)

type caughtUpReporter struct {
	fakeRunnerProgressReporter
	caughtUp []string
}

func (c *caughtUpReporter) ReportSourceCaughtUp(taskID string) {
	c.caughtUp = append(c.caughtUp, taskID)
}

func TestHeartbeatReportsSourceCaughtUp(t *testing.T) {
	rep := &caughtUpReporter{}
	r := NewMySQLRunner(t.TempDir(), WithProgressReporter(rep))
	l := &runLoop{r: r, ctx: context.Background(), task: tasks.Task{ID: "7"}, runStart: &runStart{}, seg: &openSegment{name: "mysql-bin.000004", pos: 1200}}
	if err := l.onHeartbeat(time.Time{}); err != nil {
		t.Fatalf("onHeartbeat: %v", err)
	}
	if len(rep.caughtUp) != 1 || rep.caughtUp[0] != "7" {
		t.Fatalf("caught-up reports %v, want one for task 7", rep.caughtUp)
	}
	if len(rep.reports) != 1 || rep.reports[0].file != "mysql-bin.000004" || rep.reports[0].pos != 1200 {
		t.Fatalf("progress reports %+v, want the heartbeat's progress report kept", rep.reports)
	}
}
