package binlog

import (
	"fmt"
	"testing"
	"time"
)

func TestStampCache_LRUEvictsOldestInsteadOfWipingHotEntries(t *testing.T) {
	c := stampCache[int]{cap: 3}
	st := FileStamp{Size: 10, MTime: time.Unix(1_700_000_000, 0)}

	c.put("k1", st, 1)
	c.put("k2", st, 2)
	c.put("k3", st, 3)

	// Touch k1 so k2 becomes the least-recently-used key.
	if got, ok := c.get("k1", st); !ok || got != 1 {
		t.Fatalf("get k1 = (%d, %v), want (1, true)", got, ok)
	}

	// Inserting k4 must evict only k2 while keeping hot keys k1 and k3 intact.
	c.put("k4", st, 4)
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3", c.len())
	}
	if _, ok := c.get("k2", st); ok {
		t.Fatal("expected least-recently-used k2 to be evicted")
	}
	for _, tc := range []struct {
		key  string
		want int
	}{{"k1", 1}, {"k3", 3}, {"k4", 4}} {
		if got, ok := c.get(tc.key, st); !ok || got != tc.want {
			t.Fatalf("get %s = (%d, %v), want (%d, true)", tc.key, got, ok, tc.want)
		}
	}

	// Sustained churn past cap must stay bounded at cap without full wipes.
	for i := 5; i <= 20; i++ {
		c.put(fmt.Sprintf("k%d", i), st, i)
	}
	if c.len() != 3 {
		t.Fatalf("len after churn = %d, want 3", c.len())
	}
	if got, ok := c.get("k20", st); !ok || got != 20 {
		t.Fatalf("newest key missing after churn: (%d, %v)", got, ok)
	}
}
