package binlog

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestHeaderReaderResumesAfterLargeEvent(t *testing.T) {
	// Reading the header fetches part of the body. The seek for a large row
	// must account for those bytes or the next event header is lost.
	body := bytes.Repeat([]byte{0x7f}, 512<<10)
	path := filepath.Join(t.TempDir(), "segment")
	if err := os.WriteFile(path, append(append([]byte("header"), body...), "next"...), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	r := newHeaderReader(file, int64(10+len(body)))
	if err := r.skip(6); err != nil {
		t.Fatal(err)
	}
	if err := r.skip(int64(len(body))); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "next" {
		t.Fatalf("after large event got %q, err %v", got, err)
	}
}
