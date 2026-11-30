package binlog

import (
	"bufio"
	"io"
	"os"
)

// headerReader walks headers in small-event streams without a read and a seek
// per event. Large row bodies can still be skipped without reading their bytes.
type headerReader struct {
	*bufio.Reader
	file *os.File
}

func newHeaderReader(file *os.File, size int64) headerReader {
	return headerReader{bufio.NewReaderSize(file, int(min(size, 256<<10))), file}
}

func (r headerReader) skip(n int64) error {
	if n <= int64(r.Size()) {
		_, err := r.Discard(int(n))
		return err
	}
	_, err := r.file.Seek(n-int64(r.Buffered()), io.SeekCurrent)
	r.Reset(r.file)
	return err
}
