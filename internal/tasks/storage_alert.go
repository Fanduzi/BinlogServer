package tasks

import (
	"context"
	"strings"

	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
)

// AttachStorageAlert returns a copy of task with StorageAlert set from the
// storage-health verdict (storage_health.go), using the stored checkpoint
// for the missing set. Out-of-order GTIDs, a hole filled by a later
// segment, and a gap left by retention do not set it. The scheduler's stored
// task is not written. A directory that cannot be read leaves the alert unset.
func (s *Scheduler) AttachStorageAlert(ctx context.Context, task Task) Task {
	if s == nil {
		return task
	}
	if _, ok := taskBinlogDir(s.dataDir, task.ID); !ok {
		return task
	}
	claimed := ""
	if s.checkpointReader != nil && ctx != nil {
		cp, found, err := s.checkpointReader.LoadCheckpoint(ctx, task.ID)
		if err == nil && found {
			claimed = strings.TrimSpace(cp.GTIDSet)
		}
	}
	health := s.storageHealth(task, claimed)
	problem := health.Problem
	switch health.Kind {
	case StorageOK:
		return task
	case StorageLegacyFailback:
		problem.Valid = s.validBefore(task, problem.Segment)
	case StorageDamaged:
		// A task failed by an older build keeps that build's wording until the
		// next Start. Show the current STORAGE_INCONSISTENT text instead.
		if task.State == StateFailed && strings.HasPrefix(strings.TrimSpace(task.LastError), CodeStorageInconsistent+":") {
			task.LastError = CodeStorageInconsistent + ": " + problem.Message
		}
	}
	task.StorageAlert = storageAlertOf(problem)
	return task
}

// StartGTIDText is the task's start gtid_set in GTID start mode and "" otherwise.
func StartGTIDText(task Task) string {
	if task.Start.Mode != StartModeGTID {
		return ""
	}
	return strings.TrimSpace(task.Start.GTIDSet)
}

func storageAlertOf(problem binlog.StorageProblem) *StorageAlert {
	return &StorageAlert{
		Code:           CodeStorageInconsistent,
		Message:        problem.Message,
		Segment:        problem.Segment,
		Detail:         problem.Detail,
		MissingGTIDs:   problem.Missing,
		ValidSegments:  problem.Valid,
		RestartGTIDSet: problem.Restart,
	}
}

// validBefore lists the replay files of task before segment, from disk.
func (s *Scheduler) validBefore(task Task, segment string) []string {
	files, err := listTaskBinlogFilesOnDisk(s.dataDir, task.ID, segmentInventoryLimit)
	if err != nil {
		return nil
	}
	kept := keepBeforeSegment(files, SelectReplayFiles(files), segment)
	out := make([]string, 0, len(kept))
	for _, file := range kept {
		out = append(out, segmentInventoryBasename(file))
	}
	return out
}

// SelectReplayFilesFor is SelectReplayFiles without the damaged segment and
// every segment after it. warning says what was left out. A task without
// damage gets SelectReplayFiles unchanged and an empty warning.
func (s *Scheduler) SelectReplayFilesFor(task Task, files []BinlogFile) ([]BinlogFile, string) {
	health := s.storageHealth(task, "")
	return health.replayCut(files, SelectReplayFiles(files)), health.ReplayWarning()
}

// keepBeforeSegment is assurance.KeepBefore over chosen: the files that sort
// before the damaged segment in replay order, without any copy of its
// binlog index. An empty damaged keeps chosen unchanged.
func keepBeforeSegment(inventory, chosen []BinlogFile, damaged string) []BinlogFile {
	if damaged == "" {
		return chosen
	}
	mark := BinlogFile{FilePath: damaged}
	for _, file := range inventory {
		if segmentInventoryBasename(file) == damaged {
			mark = file
			break
		}
	}
	gen := segmentGenerations(inventory)
	markKey := binlogSegmentKey(mark)
	links := make([]assurance.Link, len(chosen))
	for i, file := range chosen {
		key := binlogSegmentKey(file)
		links[i] = assurance.Link{
			Name:      segmentInventoryBasename(file),
			SameIndex: key.ok && markKey.ok && segmentIndexKey(key) == segmentIndexKey(markKey),
			Before:    segmentGenerationLess(file, mark, gen),
		}
	}
	keep := assurance.KeepBefore(links, damaged)
	out := make([]BinlogFile, 0, len(keep))
	for _, i := range keep {
		out = append(out, chosen[i])
	}
	return out
}

// ReplayWarning is the replay warning for a task with a storage problem and
// "" otherwise.
func (s *Scheduler) ReplayWarning(task Task) string {
	return s.storageHealth(task, "").ReplayWarning()
}
