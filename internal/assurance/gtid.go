package assurance

import (
	"binlog_server/internal/binlog"
)

// summaryGTIDHole is a transaction committed after the last event stored in
// prev and before next, derived from each segment's interval summary. A
// capture that starts mid-file keeps that file's header, so sequences between
// the header and the first stored event are not a hole.
func summaryGTIDHole(prev, next binlog.SegmentSummary) bool {
	if !prev.HasPrevious && prev.EventCount == 0 && !next.HasPrevious && next.EventCount == 0 {
		return false
	}
	if next.HasPrevious {
		nextSet, err := binlog.ParseGTIDSet(next.Previous)
		if err != nil {
			return false
		}
		if !nextSet.Contains(prev.GTIDs) {
			return true
		}
		return previousContainsBeyondSet(nextSet, prev.GTIDs)
	}
	return setSeqHole(prev.GTIDs, next.GTIDs)
}

// summarySwitchHole is a transaction the new server had before its first
// stored file that the chain holds nowhere, derived from interval summaries.
func summarySwitchHole(stored, before binlog.GTIDSet, next binlog.SegmentSummary) bool {
	if !next.HasPrevious {
		return setSeqHole(before, next.GTIDs)
	}
	header, err := binlog.ParseGTIDSet(next.Previous)
	if err != nil {
		return false
	}
	return !stored.Contains(header)
}

// previousContainsBeyondSet reports whether prev contains a sequence strictly
// beyond any key's maximum stored sequence in events.
func previousContainsBeyondSet(prev, events binlog.GTIDSet) bool {
	for uuid, ranges := range events {
		if len(ranges) == 0 {
			continue
		}
		if prev.Has(uuid, ranges[len(ranges)-1].Hi+1) {
			return true
		}
	}
	return false
}

// summaryIntraHole finds the lowest missing interior sequence inside set:
// sorted, merged ranges make every interior gap the space between two ranges.
func summaryIntraHole(set binlog.GTIDSet) (string, int64, bool) {
	var foundUUID string
	var foundSeq int64
	found := false
	for uuid, ranges := range set {
		if len(ranges) < 2 {
			continue
		}
		missing := ranges[0].Hi + 1
		if !found || missing < foundSeq || (missing == foundSeq && uuid < foundUUID) {
			found, foundUUID, foundSeq = true, uuid, missing
		}
	}
	return foundUUID, foundSeq, found
}

// setSeqHole reports a key whose next set starts more than one sequence above
// the prev set's maximum.
func setSeqHole(prev, next binlog.GTIDSet) bool {
	for uuid, prs := range prev {
		nrs, ok := next[uuid]
		if !ok || len(prs) == 0 || len(nrs) == 0 {
			continue
		}
		if nrs[0].Lo > prs[len(prs)-1].Hi+1 {
			return true
		}
	}
	return false
}
