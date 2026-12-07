package binlog

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FileStamp is what a cached read of a file is valid for.
type FileStamp struct {
	Size  int64
	MTime time.Time
	CTime int64 // nanoseconds; 0 where the OS does not report it
}

// NoteSegmentTouch records one segment visit. StampOf calls it, and the
// count is the same WalkOps counter as Stat, Open and ReadDir.
func NoteSegmentTouch() { noteWalk() }

// SegmentTouches is WalkOps: stamps plus the filesystem calls of the walk.
func SegmentTouches() int64 { return WalkOps() }

// ResetSegmentTouches zeroes the walk counter.
func ResetSegmentTouches() { ResetWalkOps() }

// StampOf is the stamp of info. Each call counts as one segment visit.
func StampOf(info os.FileInfo) FileStamp {
	NoteSegmentTouch()
	return FileStamp{Size: info.Size(), MTime: info.ModTime(), CTime: changeTime(info)}
}

// Equal reports the same size, mtime and ctime.
func (s FileStamp) Equal(o FileStamp) bool {
	return s.Size == o.Size && s.MTime.Equal(o.MTime) && s.CTime == o.CTime
}

// stampCacheCap bounds each cache. A full cache is cleared rather than
// tracked per entry: segments that retention removed would otherwise stay
// forever, and refilling costs one read per live segment.
const stampCacheCap = 1 << 14

type stampEntry[T any] struct {
	stamp FileStamp
	v     T
}

type stampCache[T any] struct {
	mu sync.Mutex
	m  map[string]stampEntry[T]
}

func (c *stampCache[T]) get(key string, st FileStamp) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || !e.stamp.Equal(st) {
		var zero T
		return zero, false
	}
	return e.v, true
}

func (c *stampCache[T]) put(key string, st FileStamp, v T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= stampCacheCap {
		c.m = map[string]stampEntry[T]{}
	}
	c.m[key] = stampEntry[T]{stamp: st, v: v}
}

func (c *stampCache[T]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

func (c *stampCache[T]) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

func (c *stampCache[T]) forgetPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
}

// ForgetFile drops every stamp-cached read of path. The stamp cannot see an
// in-place rewrite that lands within one ctime tick with the mtime kept
// (coarse kernel clock); the rehasher, which read the bytes, calls this when
// a segment's sha verdict flips so the next read parses the file again.
func ForgetFile(path string) {
	positionsCache.forget(path)
	contentsCache.forget(path)
	summaryCache.forget(path)
	sealedCorruptCache.forget(path)
	windowSegmentCache.forgetPrefix(path + "\x00")
	damageCache.forgetPrefix(path + "\x00")
	sealSumsCache.forget(path)
	sealSumsCache.forget(filepath.Join(filepath.Dir(path), SealSumsFileName))
	forgetSealedGTIDs(path)
}
