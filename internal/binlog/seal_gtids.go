// Package binlog provides module-level functionality for binlog.
// input: sealed segment bytes, identity/change stamps and a task directory
// output: a disposable, checksummed per-segment resume index written after seal or a successful cold scan; only unchanged, verified segments supply GTIDs or skip the startup damage walk
// pos: the disk-backed fast path for Ledger.SealedStored and its startup damage guards
// note: if this file changes, update this header and module README.md.
package binlog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

const sealGTIDsFile = ".seal-gtids-v1"
const sealGTIDsLimit = 16 << 20

type sealedGTIDStamp struct {
	Size, MTime, CTime int64
	Dev, Ino           uint64
}

type sealedGTIDEntry struct {
	Stamp sealedGTIDStamp
	GTIDs string
}

type sealGTIDIndex map[string]sealedGTIDEntry

// shortcut: same-stamp rewrites or silent media corruption require the byte rehasher, not a metadata hit.
func sealedStamp(info os.FileInfo) (sealedGTIDStamp, bool) {
	dev, ino := resumeFileID(info)
	st := sealedGTIDStamp{info.Size(), info.ModTime().UnixNano(), changeTime(info), dev, ino}
	return st, info.Mode().IsRegular() && st.CTime != 0 && st.Ino != 0
}

func (e sealedGTIDEntry) match(info os.FileInfo) (GTIDSet, bool) {
	st, ok := sealedStamp(info)
	if !ok || st != e.Stamp {
		return nil, false
	}
	set, err := ParseGTIDSet(e.GTIDs)
	return set, err == nil && set.String() == e.GTIDs
}

func loadSealGTIDs(dir string) sealGTIDIndex {
	f, err := Open(filepath.Join(dir, sealGTIDsFile))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, sealGTIDsLimit+1))
	if err != nil || len(b) < sha256.Size || len(b) > sealGTIDsLimit {
		return nil
	}
	body := b[sha256.Size:]
	sum := sha256.Sum256(body)
	if !bytes.Equal(b[:sha256.Size], sum[:]) {
		return nil
	}
	var idx sealGTIDIndex
	if err := json.Unmarshal(body, &idx); err != nil {
		return nil
	}
	return idx
}

var sealGTIDsMu sync.Mutex

// updateSealGTIDs publishes a whole snapshot: a crash or concurrent writer
// may lose cache entries, but never exposes a partial GTID claim.
func updateSealGTIDs(dir string, add sealGTIDIndex, forget string) error {
	sealGTIDsMu.Lock()
	defer sealGTIDsMu.Unlock()
	idx := loadSealGTIDs(dir)
	if forget != "" {
		if _, ok := idx[forget]; !ok {
			return nil
		}
		delete(idx, forget)
	}
	if idx == nil {
		idx = sealGTIDIndex{}
	}
	for name, e := range add {
		idx[name] = e
	}
	files, err := ReadDir(dir)
	if err != nil {
		return err
	}
	live := make(sealGTIDIndex, len(idx))
	for _, f := range files {
		if e, ok := idx[f.Name()]; ok && !f.IsDir() {
			live[f.Name()] = e
		}
	}
	body, err := json.Marshal(live)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, sealGTIDsFile)
	if len(body)+sha256.Size > sealGTIDsLimit {
		return os.Remove(path)
	}
	f, err := os.CreateTemp(dir, sealGTIDsFile+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	defer func() { _ = f.Close() }()
	sum := sha256.Sum256(body)
	if _, err := f.Write(append(sum[:], body...)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func forgetSealedGTIDs(path string) {
	name := filepath.Base(path)
	if named, ok := ClassifySegment(name); !ok || named.Open {
		return
	}
	dir := filepath.Dir(path)
	if err := updateSealGTIDs(dir, nil, name); err != nil {
		if removeErr := os.Remove(filepath.Join(dir, sealGTIDsFile)); removeErr != nil && !os.IsNotExist(removeErr) {
			log.Printf("sealed resume index invalidate %s: update: %v, remove: %v", path, err, removeErr)
		}
	}
}

// RecordSealedGTIDs is best effort: an unindexable or unrecorded seal
// continues to use the existing disk scanners on restart.
func RecordSealedGTIDs(path string) error {
	name := filepath.Base(path)
	named, ok := ClassifySegment(name)
	if !ok || named.Open {
		return nil
	}
	_, entry, _, scanned := readSealedGTIDs(LedgerSegment{Name: name, Named: named, Path: path}, sealedGTIDEntry{})
	if !scanned {
		return nil
	}
	return updateSealGTIDs(filepath.Dir(path), sealGTIDIndex{name: entry}, "")
}

// readSealedGTIDs returns either a stamp-validated hit or a newly verified
// summary. Do not persist the permissive scanner's result for a damaged file.
func readSealedGTIDs(seg LedgerSegment, cached sealedGTIDEntry) (set GTIDSet, entry sealedGTIDEntry, ok, scanned bool) {
	info, err := Stat(seg.Path)
	if err != nil {
		return nil, entry, false, false
	}
	stamp, valid := sealedStamp(info)
	if !valid {
		return nil, entry, false, false
	}
	f, err := Open(seg.Path)
	if err != nil {
		return nil, entry, false, false
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, entry, false, false
	}
	if current, ok := sealedStamp(opened); !ok || current != stamp {
		return nil, entry, false, false
	}
	if set, ok := cached.match(opened); ok {
		return set, entry, true, false
	}

	var prev uint32
	var bad, crc bool
	inspect := func(hdr, body []byte) {
		pos := binary.LittleEndian.Uint32(hdr[13:17])
		if pos != 0 {
			bad = bad || pos < prev
			prev = pos
		}
		switch goreplication.EventType(hdr[4]) {
		case goreplication.FORMAT_DESCRIPTION_EVENT:
			crc = crc || (len(body) <= 1<<20 && fdChecksum(body))
		case goreplication.ROTATE_EVENT:
			_, stray := strayRotateTarget(seg.Named.Source, body, crc)
			bad = bad || stray
		}
	}
	_, summary, err := scanSegment(bufio.NewReaderSize(f, 256<<10), stamp.Size, true, false, inspect)
	if err != nil || bad {
		return nil, entry, false, false
	}
	after, err := Stat(seg.Path)
	if err != nil {
		return nil, entry, false, false
	}
	if current, ok := sealedStamp(after); !ok || current != stamp {
		return nil, entry, false, false
	}
	return summary.GTIDs, sealedGTIDEntry{stamp, summary.GTIDs.String()}, true, true
}

func (l *Ledger) sealedIndex() sealGTIDIndex {
	if !l.loadedSealGTIDs {
		l.sealGTIDs = loadSealGTIDs(l.dir)
		l.loadedSealGTIDs = true
	}
	return l.sealGTIDs
}

func (l *Ledger) indexedUndamaged(seg LedgerSegment) bool {
	if seg.Named.Open {
		return false
	}
	entry, ok := l.sealedIndex()[seg.Name]
	if !ok {
		return false
	}
	info, err := Stat(seg.Path)
	if err != nil {
		return false
	}
	_, ok = entry.match(info)
	return ok
}
