package binlog

import (
	"io"
	"sync"
	"time"
)

type syncFile interface {
	Write(p []byte) (n int, err error)
	Sync() error
}

// Writer 把 event 写入文件，并在 fsync 成功后推进 checkpoint。
type Writer struct {
	mu         sync.Mutex
	file       syncFile
	current    Checkpoint
	pending    Checkpoint
	hasPending bool
}

// NewWriter 创建一个带初始 checkpoint 的 Writer。
func NewWriter(file syncFile, initial Checkpoint) *Writer {
	return &Writer{
		file:    file,
		current: initial,
	}
}

// Append 先写入 event，再暂存对应的 next checkpoint。
func (w *Writer) Append(event []byte, next Checkpoint) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	n, err := w.file.Write(event)
	if err != nil {
		return err
	}
	if n != len(event) {
		return io.ErrShortWrite
	}
	w.pending = next
	w.hasPending = true
	return nil
}

// FlushAndCheckpoint 执行 fdatasync/fsync，并在成功后提交 pending checkpoint。
func (w *Writer) FlushAndCheckpoint() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := syncData(w.file); err != nil {
		return err
	}
	if w.hasPending {
		next := w.pending
		next.UpdatedAt = time.Now()
		w.current = next
		w.hasPending = false
	}
	return nil
}

// AppendAndSync 在同一把锁下完成批量写入、fdatasync 落盘与 checkpoint 推进。
func (w *Writer) AppendAndSync(data []byte, next Checkpoint) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(data) > 0 {
		n, err := w.file.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
		w.pending = next
		w.hasPending = true
	}
	if err := syncData(w.file); err != nil {
		return err
	}
	if w.hasPending {
		cp := w.pending
		cp.UpdatedAt = time.Now()
		w.current = cp
		w.hasPending = false
	}
	return nil
}

// CurrentCheckpoint 返回当前已提交的 checkpoint。
func (w *Writer) CurrentCheckpoint() Checkpoint {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}
