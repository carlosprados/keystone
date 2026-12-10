package state

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTheSnapshotIsOwnerOnly: it names the PIDs the agent kills on resume, so
// no other user may read or write it, even when a crashed write left a
// world-readable temp file behind.
func TestTheSnapshotIsOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(path+".tmp", []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(dir, Snapshot{}); err != nil {
		t.Fatalf("save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("snapshot mode = %o, want 600", mode)
	}
}
