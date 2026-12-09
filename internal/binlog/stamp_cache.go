package binlog

import (
	"container/list"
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

// StampOf is the stamp of info. Each call counts as one segment visit.
func StampOf(info os.FileInfo) FileStamp {
	NoteSegmentTouch()
	return FileStamp{Size: info.Size(), MTime: info.ModTime(), CTime: changeTime(info)}
}

// Equal reports the same size, mtime and ctime.
func (s FileStamp) Equal(o FileStamp) bool {
	return s.Size == o.Size && s.MTime.Equal(o.MTime) && s.CTime == o.CTime
}

// stampCacheCap bounds each cache via O(1) LRU eviction so exceeding the cap
// evicts only the oldest segment instead of wiping every hot entry at once.
const stampCacheCap = 1 << 14

type stampEntry[T any] struct {
	key   string
	stamp FileStamp
	v     T
}

type stampCache[T any] struct {
	mu  sync.Mutex
	cap int
	m   map[string]*list.Element
	lru *list.List
}

func (c *stampCache[T]) limit() int {
	if c.cap > 0 {
		return c.cap
	}
	return stampCacheCap
}

func (c *stampCache[T]) get(key string, st FileStamp) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		var zero T
		return zero, false
	}
	e := el.Value.(*stampEntry[T])
	if !e.stamp.Equal(st) {
		var zero T
		return zero, false
	}
	c.lru.MoveToFront(el)
	return e.v, true
}

func (c *stampCache[T]) put(key string, st FileStamp, v T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]*list.Element)
		c.lru = list.New()
	}
	if el, ok := c.m[key]; ok {
		e := el.Value.(*stampEntry[T])
		e.stamp = st
		e.v = v
		c.lru.MoveToFront(el)
		return
	}
	capLimit := c.limit()
	for len(c.m) >= capLimit {
		back := c.lru.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*stampEntry[T])
		delete(c.m, evicted.key)
		c.lru.Remove(back)
	}
	el := c.lru.PushFront(&stampEntry[T]{key: key, stamp: st, v: v})
	c.m[key] = el
}

func (c *stampCache[T]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

func (c *stampCache[T]) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		delete(c.m, key)
		c.lru.Remove(el)
	}
}

func (c *stampCache[T]) forgetPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, el := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
			c.lru.Remove(el)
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
	windowSummaryCache.forgetPrefix(path + "\x00")
	sealETagCache.forget(path)
	damageCache.forgetPrefix(path + "\x00")
	sealSumsCache.forget(path)
	sealSumsCache.forget(filepath.Join(filepath.Dir(path), SealSumsFileName))
	forgetSealedGTIDs(path)
}
