package assurance

import (
	"strings"
	"testing"
	"time"
)

func TestCover_UnreadableSegmentsReportBreakNotEmptyChain(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	segs := []CoverSegment{
		{Name: "mysql-bin.000001", Source: "mysql-bin.000001", Readable: false},
	}
	breaks := []Break{{
		Files:  []string{"mysql-bin.000001"},
		Reason: "segment is local-only on unreachable worker worker-a (not uploaded to object storage)",
	}}
	for _, tc := range []struct {
		name string
		q    CoverQuery
	}{
		{"at", CoverQuery{At: &base}},
		{"latest", CoverQuery{Latest: true}},
		{"gtid", CoverQuery{GTID: coverUUID + ":1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mustCover(t, segs, tc.q, breaks)
			if got.Covered {
				t.Fatalf("expected uncovered, got %+v", got)
			}
			if got.Reason == coverEmpty {
				t.Fatalf("must not report empty chain when segments are unreadable: %+v", got)
			}
			if !strings.Contains(got.Reason, "unreachable worker worker-a") {
				t.Fatalf("expected worker break reason, got %q", got.Reason)
			}
		})
	}
}

func TestCover_TrailingUnreadableTailAndPrecheck(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	segs := []CoverSegment{
		coverSeg("mysql-bin.000001", base, 3, 1),
		{Name: "mysql-bin.000002.open.e1", Source: "mysql-bin.000002", Readable: false},
	}
	tailReason := "segment is local-only on unreachable worker worker-a (not uploaded to object storage)"
	breaks := []Break{{
		Files:  []string{"mysql-bin.000002.open.e1"},
		Reason: tailReason,
	}}

	inside := base.Add(10 * time.Second)
	gotInside := mustCover(t, segs, CoverQuery{At: &inside}, breaks)
	if !gotInside.Covered || len(gotInside.Segments) != 1 {
		t.Fatalf("inside readable prefix failed: %+v", gotInside)
	}
	pre, ok := TrailingGapPrecheck(segs, gotInside)
	if !ok || pre.ID != "local_tail" || pre.Result != "yellow" || !strings.Contains(pre.Description, "unreachable worker worker-a") {
		t.Fatalf("unexpected trailing gap precheck: ok=%v pre=%+v", ok, pre)
	}

	gotLatest := mustCover(t, segs, CoverQuery{Latest: true}, breaks)
	if !gotLatest.Covered || gotLatest.StopAt == nil || gotLatest.StopAt.Segment != "mysql-bin.000001" {
		t.Fatalf("latest should stop at latest readable segment: %+v", gotLatest)
	}

	after := base.Add(5 * time.Minute)
	gotAfter := mustCover(t, segs, CoverQuery{At: &after}, breaks)
	if gotAfter.Covered || !strings.Contains(gotAfter.Reason, tailReason) {
		t.Fatalf("after readable prefix should cite tail break: %+v", gotAfter)
	}

	missingGTID := mustCover(t, segs, CoverQuery{GTID: coverUUID + ":99"}, breaks)
	if missingGTID.Covered || !strings.Contains(missingGTID.Reason, coverGTIDMissing) || !strings.Contains(missingGTID.Reason, tailReason) {
		t.Fatalf("missing gtid with unreadable tail should surface tail warning: %+v", missingGTID)
	}
}
