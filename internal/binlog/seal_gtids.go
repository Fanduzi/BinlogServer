package binlog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	goreplication "github.com/go-mysql-org/go-mysql/replication"
)

const (
	sealGTIDsFile      = ".seal-gtids-v1"
	sealGTIDsLimit     = 64 << 20
	sealGTIDsCompactAt = 4 << 20
	sealGTIDsMagic     = "BSGJ1\n"
)

type sealGTIDRecord struct {
	Name  string          `json:"n"`
	Stamp sealedGTIDStamp `json:"s"`
	GTIDs string          `json:"g"`
}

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

func encodeSealGTIDLine(name string, e sealedGTIDEntry) ([]byte, error) {
	body, err := json.Marshal(sealGTIDRecord{Name: name, Stamp: e.Stamp, GTIDs: e.GTIDs})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	line := make([]byte, 0, sha256.Size*2+1+len(body)+1)
	line = hex.AppendEncode(line, sum[:])
	line = append(line, ' ')
	line = append(line, body...)
	line = append(line, '\n')
	return line, nil
}

func loadSealGTIDs(dir string) sealGTIDIndex {
	f, err := Open(filepath.Join(dir, sealGTIDsFile))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, sealGTIDsLimit+1))
	if err != nil || len(b) == 0 || len(b) > sealGTIDsLimit {
		return nil
	}
	// Journal format: "BSGJ1\n" followed by "<sha256-hex> <json>\n" lines.
	// Every line must end with '\n' and pass its SHA-256 check; any corruption
	// or truncation rejects the index so restart falls back to disk scan.
	if bytes.HasPrefix(b, []byte(sealGTIDsMagic)) {
		rest := b[len(sealGTIDsMagic):]
		if len(rest) > 0 && rest[len(rest)-1] != '\n' {
			return nil
		}
		idx := sealGTIDIndex{}
		for len(rest) > 0 {
			nl := bytes.IndexByte(rest, '\n')
			if nl < 0 {
				return nil
			}
			line := rest[:nl]
			rest = rest[nl+1:]
			if len(line) < sha256.Size*2+2 || line[sha256.Size*2] != ' ' {
				return nil
			}
			var want [sha256.Size]byte
			if _, err := hex.Decode(want[:], line[:sha256.Size*2]); err != nil {
				return nil
			}
			payload := line[sha256.Size*2+1:]
			got := sha256.Sum256(payload)
			if !bytes.Equal(want[:], got[:]) {
				return nil
			}
			var rec sealGTIDRecord
			if err := json.Unmarshal(payload, &rec); err != nil || strings.TrimSpace(rec.Name) == "" {
				return nil
			}
			idx[rec.Name] = sealedGTIDEntry{Stamp: rec.Stamp, GTIDs: rec.GTIDs}
		}
		return idx
	}
	// Legacy v1 whole-file snapshot: [32B sha256][JSON map].
	if len(b) < sha256.Size {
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

// appendSealGTIDSingle appends one verified record to an existing BSGJ1 journal
// in O(1) without reading the directory or rewriting previous entries.
func appendSealGTIDSingle(path, name string, e sealedGTIDEntry) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, nil
	}
	if info.Size() < int64(len(sealGTIDsMagic)) || info.Size() >= sealGTIDsCompactAt {
		return false, nil
	}
	rf, err := os.Open(path)
	if err != nil {
		return false, nil
	}
	var magic [len(sealGTIDsMagic)]byte
	_, rerr := io.ReadFull(rf, magic[:])
	cerr := rf.Close()
	if rerr != nil || cerr != nil || string(magic[:]) != sealGTIDsMagic {
		return false, nil
	}
	line, err := encodeSealGTIDLine(name, e)
	if err != nil {
		return false, err
	}
	wf, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := wf.Write(line); err != nil {
		return false, errors.Join(err, wf.Close())
	}
	if err := syncData(wf); err != nil {
		return false, errors.Join(err, wf.Close())
	}
	return true, wf.Close()
}

// appendSealGTID appends one verified record to .seal-gtids-v1 in O(1) during
// hot-path rotation, falling back to full compaction if the journal does not
// exist yet or has reached sealGTIDsCompactAt.
func appendSealGTID(dir, name string, e sealedGTIDEntry) error {
	sealGTIDsMu.Lock()
	path := filepath.Join(dir, sealGTIDsFile)
	appended, err := appendSealGTIDSingle(path, name, e)
	sealGTIDsMu.Unlock()
	if err != nil {
		return err
	}
	if appended {
		return nil
	}
	return updateSealGTIDs(dir, sealGTIDIndex{name: e}, "")
}

// updateSealGTIDs publishes a compacted, live-only journal snapshot atomically.
func updateSealGTIDs(dir string, add sealGTIDIndex, forget string) error {
	sealGTIDsMu.Lock()
	defer sealGTIDsMu.Unlock()
	path := filepath.Join(dir, sealGTIDsFile)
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
	var buf bytes.Buffer
	buf.WriteString(sealGTIDsMagic)
	for _, f := range files {
		if e, ok := idx[f.Name()]; ok && !f.IsDir() {
			line, err := encodeSealGTIDLine(f.Name(), e)
			if err != nil {
				return err
			}
			buf.Write(line)
		}
	}
	if buf.Len() > sealGTIDsLimit {
		return os.Remove(path)
	}
	f, err := os.CreateTemp(dir, sealGTIDsFile+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	defer func() { _ = f.Close() }()
	if _, err := f.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := syncData(f); err != nil {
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
	return appendSealGTID(filepath.Dir(path), name, entry)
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
