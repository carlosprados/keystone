package artifact

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEnforceCacheLimitReadsEveryIndex: the cache keeps one index per
// directory (a recipe version, its .staged copy, a dataset), and the budget
// used to read a single index at the root that nothing ever wrote, so it never
// evicted anything. It must see them all, evict the oldest first, and leave
// alone what the plan in force uses even when that alone is over budget.
func TestEnforceCacheLimitReadsEveryIndex(t *testing.T) {
	root := t.TempDir()
	put := func(dir, name string, size int, age time.Duration) string {
		t.Helper()
		d := filepath.Join(root, dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		idx, _ := LoadIndex(d)
		idx.Put(IndexEntry{URI: "https://x/" + name, Path: p, Size: int64(size), Updated: time.Now().Add(-age)})
		if err := idx.Save(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inUse := put("com.app/2.0.0/.staged", "app-2", 100, time.Hour)       // oldest, but in use
	oldest := put("com.app/1.0.0/.staged", "app-1", 100, 30*time.Minute) // a leftover
	newer := put("com.other/1.0.0", "other.tar.gz", 100, time.Minute)    // a leftover

	over, err := EnforceCacheLimit(root, 250, map[string]struct{}{"com.app/2.0.0": {}})
	if err != nil || over != 0 {
		t.Fatalf("over=%d err=%v, want 0 nil", over, err)
	}
	for p, want := range map[string]bool{inUse: true, oldest: false, newer: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s kept=%v, want %v", p, err == nil, want)
		}
	}
	if idx, _ := LoadIndex(filepath.Dir(oldest)); len(idx.M) != 0 {
		t.Errorf("the evicted entry is still indexed: %v", idx.M)
	}

	// What is in use alone over budget: reported, not evicted.
	over, _ = EnforceCacheLimit(root, 50, map[string]struct{}{"com.app/2.0.0": {}, "com.other/1.0.0": {}})
	if over != 150 {
		t.Fatalf("over=%d, want 150", over)
	}
	for _, p := range []string{inUse, newer} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s in use was evicted", p)
		}
	}
}

// TestPruneIndexKeepsOnlyTheNamedEntry: a dataset's cache needs its current
// payload only.
func TestPruneIndexKeepsOnlyTheNamedEntry(t *testing.T) {
	dir := t.TempDir()
	idx, _ := LoadIndex(dir)
	for _, n := range []string{"v1", "v2"} {
		p := filepath.Join(dir, n)
		_ = os.WriteFile(p, []byte(n), 0o644)
		idx.Put(IndexEntry{URI: "https://x/" + n, Path: p})
	}
	_ = idx.Save()

	PruneIndex(dir, "https://x/v2")

	if _, err := os.Stat(filepath.Join(dir, "v1")); err == nil {
		t.Error("v1 still on disk")
	}
	if _, err := os.Stat(filepath.Join(dir, "v2")); err != nil {
		t.Error("v2 was removed")
	}
	if got, _ := LoadIndex(dir); len(got.M) != 1 {
		t.Errorf("index has %d entries, want 1", len(got.M))
	}
}
