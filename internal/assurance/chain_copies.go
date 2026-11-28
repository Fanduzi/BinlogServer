// Package assurance provides module-level functionality for assurance.
// input: pairs of chain segments with their local paths and summaries
// output: same-content verdicts for I4/I6 copy checks: GTID intersection, event-position overlap, or byte-prefix equality of the local files
// pos: the content-identity helpers split out of chain.go to keep it under the file-size ceiling
// note: if this file changes, update this header and module README.md.
package assurance

import (
	"bytes"
	"io"
	"os"
	"path/filepath"

	"binlog_server/internal/binlog"
)

// sameBytesSpan reports that two sealed segments of one source file may
// hold the same events: either is unreadable (nothing proves otherwise), or
// their GTIDs intersect (MySQL, both sides with GTIDs), or their event
// position ranges overlap. A side with no GTIDs (junk, magic-only,
// header-only, zeros) is judged by positions, never by an empty intersection.
func (c *Chain) sameBytesSpan(a, b *Segment) bool {
	if a.Summary == nil || b.Summary == nil {
		return true
	}
	if c.mysql() && !a.Summary.GTIDs.IsEmpty() && !b.Summary.GTIDs.IsEmpty() {
		both := a.Summary.GTIDs.Minus(a.Summary.GTIDs.Minus(b.Summary.GTIDs))
		return !both.IsEmpty()
	}
	if c.in.Local == nil {
		return true
	}
	as, ae, aok := binlog.SegmentPositions(filepath.Join(c.in.Local.Dir(), a.Name))
	bs, be, bok := binlog.SegmentPositions(filepath.Join(c.in.Local.Dir(), b.Name))
	if !aok || !bok {
		return true
	}
	return as < be && bs < ae
}

// sameOpenCopy reports that a pair with an open member holds the same
// content (#372 openstale/openhand): their GTIDs intersect (MySQL, both
// sides with GTIDs), or one file's bytes are a prefix of the other's. An
// open file of a later epoch that continues the sealed one is not a copy.
func (c *Chain) sameOpenCopy(a, b *Segment) bool {
	if a.Summary != nil && b.Summary != nil && c.mysql() && !a.Summary.GTIDs.IsEmpty() && !b.Summary.GTIDs.IsEmpty() {
		both := a.Summary.GTIDs.Minus(a.Summary.GTIDs.Minus(b.Summary.GTIDs))
		return !both.IsEmpty()
	}
	if c.in.Local == nil || !a.Local || !b.Local {
		return false
	}
	// A preamble (format description, previous GTIDs) starts every copy of
	// a source file, including an open file that has just resumed it on a
	// later epoch and holds no transaction yet: that is not a second copy
	// (QA #404, after the legacy failback repair).
	for _, s := range []*Segment{a, b} {
		if s.Named.Open && binlog.HeaderEventsOnly(filepath.Join(c.in.Local.Dir(), s.Name)) {
			return false
		}
	}
	return bytePrefix(filepath.Join(c.in.Local.Dir(), a.Name), filepath.Join(c.in.Local.Dir(), b.Name))
}

// bytePrefix: the shorter file's bytes are the start of the longer one.
// minCopyBytes is the magic plus one v4 event header.
const minCopyBytes = 4 + 19

var binlogMagic = []byte{0xfe, 'b', 'i', 'n'}

func bytePrefix(pa, pb string) bool {
	fa, err := binlog.Open(pa)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := binlog.Open(pb)
	if err != nil {
		return false
	}
	defer fb.Close()
	// Both files must hold the magic and at least one event header: anything
	// shorter is an empty leftover or not a binlog, never a copy.
	for _, f := range []*os.File{fa, fb} {
		st, err := f.Stat()
		if err != nil || st.Size() < minCopyBytes {
			return false
		}
	}
	magic := make([]byte, 4)
	if _, err := fa.ReadAt(magic, 0); err != nil || !bytes.Equal(magic, binlogMagic) {
		return false
	}
	ba, bb := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		n := na
		if nb < n {
			n = nb
		}
		if !bytes.Equal(ba[:n], bb[:n]) {
			return false
		}
		if ea != nil || eb != nil {
			return n > 0 || (na == 0 && nb == 0)
		}
	}
}
