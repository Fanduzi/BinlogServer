package tasks

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binlog_server/internal/binlog"

	"github.com/go-mysql-org/go-mysql/mysql"
	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

func buildBenchWindowSegment(tb testing.TB, when time.Time, prevEnd int64, startSeq, count int64) []byte {
	tb.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0xfe, 'b', 'i', 'n'})
	if prevEnd > 0 {
		set, err := mysql.ParseMysqlGTIDSet(fmt.Sprintf("%s:1-%d", gtidPITRUUID, prevEnd))
		if err != nil {
			tb.Fatal(err)
		}
		writeWindowEvent(&buf, when, goreplication.PREVIOUS_GTIDS_EVENT, set.Encode())
	}
	sid, err := hex.DecodeString(strings.ReplaceAll(gtidPITRUUID, "-", ""))
	if err != nil {
		tb.Fatal(err)
	}
	payload := make([]byte, 1+goreplication.SidLength+8)
	copy(payload[1:], sid)
	for i := int64(0); i < count; i++ {
		binary.LittleEndian.PutUint64(payload[1+goreplication.SidLength:], uint64(startSeq+i))
		writeWindowEvent(&buf, when.Add(time.Duration(i)*time.Millisecond), goreplication.GTID_EVENT, payload)
	}
	return buf.Bytes()
}

func setupRecoveryWindowBench(b *testing.B, numSegments int, txnsPerSegment int64) (*Scheduler, string, []string) {
	b.Helper()
	dir := b.TempDir()
	scheduler := NewScheduler(WithDataDir(dir))
	created, err := scheduler.CreateTaskFromSpec(
		"bench-window",
		"bench-window-key",
		&SourceConfig{Host: "127.0.0.1", Port: 3306, User: "repl", Password: "secret", Flavor: "mysql"},
		nil,
		nil,
	)
	if err != nil {
		b.Fatal(err)
	}
	taskDir := filepath.Join(dir, created.ID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		b.Fatal(err)
	}
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var seq int64 = 1
	paths := make([]string, 0, numSegments)
	for i := 1; i <= numSegments; i++ {
		prevEnd := seq - 1
		body := buildBenchWindowSegment(b, baseTime.Add(time.Duration(i)*time.Minute), prevEnd, seq, txnsPerSegment)
		name := fmt.Sprintf("mysql-bin.%06d", i)
		p := filepath.Join(taskDir, name)
		if err := os.WriteFile(p, body, 0o644); err != nil {
			b.Fatal(err)
		}
		paths = append(paths, p)
		seq += txnsPerSegment
	}
	return scheduler, created.ID, paths
}

func BenchmarkRecoveryWindow_100Segments_100kTxns_Cold(b *testing.B) {
	scheduler, taskID, paths := setupRecoveryWindowBench(b, 100, 1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for _, p := range paths {
			binlog.ForgetFile(p)
		}
		b.StartTimer()
		win, err := scheduler.RecoveryWindow(taskID)
		if err != nil {
			b.Fatal(err)
		}
		if !win.Continuous {
			b.Fatalf("expected continuous window, got breaks=%+v", win.Breaks)
		}
	}
}

func BenchmarkRecoveryWindow_100Segments_100kTxns_Warm(b *testing.B) {
	scheduler, taskID, _ := setupRecoveryWindowBench(b, 100, 1000)
	// Warm the cache once.
	if win, err := scheduler.RecoveryWindow(taskID); err != nil || !win.Continuous {
		b.Fatalf("warm failed: win=%+v err=%v", win, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		win, err := scheduler.RecoveryWindow(taskID)
		if err != nil {
			b.Fatal(err)
		}
		if !win.Continuous {
			b.Fatalf("expected continuous window, got breaks=%+v", win.Breaks)
		}
	}
}
