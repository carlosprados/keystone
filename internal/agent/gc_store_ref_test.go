package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// TestTheGCKeepsTheCacheOfARecipeNamedFromTheStore: a plan that names its
// recipe by store reference ("name:version"), as a campaign does, keeps that
// version's artifact cache after the apply. The GC loaded the reference as a
// file path, failed, left the version out of what it keeps, and deleted the
// cache of the component it had just installed: the next install of it — the
// resume after an agent upgrade, say — had to download it again.
func TestTheGCKeepsTheCacheOfARecipeNamedFromTheStore(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	bin := []byte("wolverine 0.2.4")
	src := filepath.Join(dir, "wolverine")
	writeFile(t, src, string(bin))
	sum := sha256.Sum256(bin)

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	if _, _, err := a.AddRecipe(`
[metadata]
name = "wolverine"
version = "0.2.4"

[[artifacts]]
uri = "file://`+src+`"
sha256 = "`+hex.EncodeToString(sum[:])+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`, false); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"wolverine\"\nrecipe = \"wolverine:0.2.4\"\n")
	if err := a.ApplyPlan(plan, false); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join("runtime", "artifacts", "wolverine", "0.2.4")
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("the apply deleted the cache of the version it runs: %v", err)
	}
}
