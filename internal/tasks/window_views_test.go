package tasks

import (
	"binlog_server/internal/assurance"
	"binlog_server/internal/binlog"
)

type segmentView struct {
	File     BinlogFile
	Span     EventSpan
	SpanOK   bool
	Log      binlog.SegmentGTIDLog
	Readable bool
}

func assessRecovery(views []segmentView, flavor string, objectStorage bool) (RecoveryWindow, error) {
	return assessRecoveryFrom(views, flavor, objectStorage, "")
}

func assessRecoveryFrom(views []segmentView, flavor string, objectStorage bool, startGTID string) (RecoveryWindow, error) {
	segs := make([]assurance.WindowSegment, 0, len(views))
	for _, v := range views {
		seg := windowSegmentOf(v.File)
		seg.Readable, seg.SpanOK, seg.First, seg.Last, seg.Log = v.Readable, v.SpanOK, v.Span.First, v.Span.Last, v.Log
		segs = append(segs, seg)
	}
	w, err := assurance.WindowOf(segs, flavor, objectStorage, startGTID)
	if err != nil {
		return RecoveryWindow{}, err
	}
	return recoveryWindowOf(w), nil
}
