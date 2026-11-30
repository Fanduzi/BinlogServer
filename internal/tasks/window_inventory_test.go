package tasks

import (
	"context"
	"fmt"
	"testing"
)

type windowCountingStore struct {
	*fakeFileStore
	lists int
}

func (s *windowCountingStore) ListBinlogFiles(ctx context.Context, id string, limit int) ([]BinlogFile, error) {
	s.lists++
	return s.fakeFileStore.ListBinlogFiles(ctx, id, limit)
}

func TestRecoveryWindowCatalogReadsIndependentOfSegmentCount(t *testing.T) {
	// Control-plane metrics scrape this window. An extra full catalog query per
	// segment makes scrape work grow quadratically as files accumulate.
	store := &windowCountingStore{fakeFileStore: newFakeFileStore()}
	s := NewScheduler(WithDataDir(t.TempDir()), WithFileStore(store))
	task, err := s.CreateTask("source", "source-key")
	if err != nil {
		t.Fatal(err)
	}
	reads := func(count int) int {
		store.files[task.ID] = nil
		for i := 1; i <= count; i++ {
			name := fmt.Sprintf("mysql-bin.%06d", i)
			store.files[task.ID] = append(store.files[task.ID], BinlogFile{TaskID: task.ID, FileName: name, FilePath: "/data/1/" + name, State: "SEALED"})
		}
		store.lists = 0
		if _, err := s.RecoveryWindow(task.ID); err != nil {
			t.Fatal(err)
		}
		return store.lists
	}
	small, large := reads(2), reads(100)
	t.Logf("catalog listings for 2 and 100 segments: %d and %d", small, large)
	if small == 0 || small != large {
		t.Fatalf("catalog listings for 2 and 100 segments: %d and %d", small, large)
	}
}
