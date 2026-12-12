package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/carlosprados/keystone/internal/adapter"
)

// TestPruneWorkDirsRemovesOnlyVersionsOutOfThePlan: every version directory
// the plan does not run goes, a recipe directory emptied by that goes with it,
// and anything the agent did not make (a file, a symlink, a dot-entry) stays.
func TestPruneWorkDirsRemovesOnlyVersionsOutOfThePlan(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"app/1.0.0", "app/0.9.0", "gone/1.0.0", ".hidden/1.0.0", "app/.keep"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, d, "payload"), "x")
	}
	writeFile(t, filepath.Join(root, "app", "notes.txt"), "x")
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, "app", "0.8.0")); err != nil {
		t.Fatal(err)
	}

	pruneWorkDirs(root, map[string]struct{}{"app/1.0.0": {}})

	for path, want := range map[string]bool{
		"app/1.0.0":     true,
		"app/.keep":     true,
		"app/notes.txt": true,
		"app/0.8.0":     true,
		".hidden/1.0.0": true,
		"app/0.9.0":     false,
		"gone":          false,
	} {
		_, err := os.Lstat(filepath.Join(root, path))
		if got := err == nil; got != want {
			t.Errorf("%s present=%v, want %v", path, got, want)
		}
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("the symlink's target was touched: %v", err)
	}
}

// TestAnUpdateRemovesThePreviousVersionsWorkDir: an update that works leaves
// only the new version's working directory, and one that fails and is rolled
// back removes nothing the restored version runs from.
func TestAnUpdateRemovesThePreviousVersionsWorkDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	fastStablePoll(t)

	dir := t.TempDir()
	chdir(t, dir)

	recipeFor := func(version, script string) string {
		p := filepath.Join(dir, "svc-"+version+".recipe.toml")
		writeFile(t, p, `
[metadata]
name = "com.example.svc"
version = "`+version+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "`+script+`"]

[lifecycle.run.health]
check = "cmd:true"
interval = "200ms"
timeout = "1s"
failure_threshold = 2
stable_for = "1s"
`)
		return p
	}
	plan := func(name, recipePath string) string {
		p := filepath.Join(dir, name+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+recipePath+"\"\n")
		return p
	}
	workDir := func(version string) string {
		return filepath.Join(componentsRoot, "com.example.svc", version)
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	if err := a.ApplyPlan(plan("v1", recipeFor("1.0.0", "exec sleep 60")), false); err != nil {
		t.Fatalf("apply 1.0.0: %v", err)
	}
	if !exists(workDir("1.0.0")) {
		t.Fatal("1.0.0 has no working directory after its apply")
	}

	if err := a.ApplyPlan(plan("v2", recipeFor("2.0.0", "exec sleep 60")), false); err != nil {
		t.Fatalf("apply 2.0.0: %v", err)
	}
	if exists(workDir("1.0.0")) {
		t.Error("1.0.0's working directory survived the update to 2.0.0")
	}
	if !exists(workDir("2.0.0")) {
		t.Fatal("2.0.0 has no working directory after its apply")
	}
	// The rollback reinstalls 2.0.0 and would recreate an empty directory, so
	// what proves nothing was removed is a file only the first install had.
	witness := filepath.Join(workDir("2.0.0"), "witness")
	writeFile(t, witness, "x")

	err := a.ApplyPlan(plan("v3", recipeFor("3.0.0", "sleep 0.5; exit 1")), false)
	if got := adapter.OutcomeOf(err); got != adapter.OutcomeRolledBack {
		t.Fatalf("outcome = %q (err %v), want rolled_back", got, err)
	}
	if !exists(witness) {
		t.Error("the failed apply removed 2.0.0's working directory, which the rollback then restored empty")
	}
	if exists(workDir("3.0.0")) {
		t.Error("the failed 3.0.0's working directory survived the rollback")
	}
}

// TestARepublishedVersionIsUnpackedAgain: a build republished under the same
// version with a different sha256 must run, not the one it replaced. The cache
// noticed the new sha256 and downloaded it, but the working directory kept the
// unpack marker of the old build, so the old binary kept running and nothing
// said so.
func TestARepublishedVersionIsUnpackedAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)

	var archive atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive.Load().([]byte))
	}))
	t.Cleanup(srv.Close)

	planFor := func(build string) string {
		tgz := tarGz(t, "build.txt", []byte(build))
		archive.Store(tgz)
		sum := sha256.Sum256(tgz)
		r := filepath.Join(dir, "svc-"+build+".recipe.toml")
		writeFile(t, r, `
[metadata]
name = "com.example.svc"
version = "1.0.0"

[[artifacts]]
uri = "`+srv.URL+`/svc.tar.gz"
sha256 = "`+hex.EncodeToString(sum[:])+`"
unpack = true

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
		p := filepath.Join(dir, "plan-"+build+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+r+"\"\n")
		return p
	}
	built := func() string {
		b, err := os.ReadFile(filepath.Join(componentsRoot, "com.example.svc", "1.0.0", "build.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	for _, build := range []string{"first build", "rebuilt, same version"} {
		if err := a.ApplyPlan(planFor(build), false); err != nil {
			t.Fatalf("apply %q: %v", build, err)
		}
		if got := built(); got != build {
			t.Errorf("after applying %q the working directory holds %q", build, got)
		}
	}
}

// TestAWorkDirWithNoRecordIsLeftAlone: a working directory from an agent that
// did not record its artifacts is kept, not wiped: wiping it would re-run the
// install script of every component the first time it restarts after an
// agent upgrade. One with a record that does not match is emptied.
func TestAWorkDirWithNoRecordIsLeftAlone(t *testing.T) {
	legacy := t.TempDir()
	writeFile(t, filepath.Join(legacy, ".installed"), "x")
	if err := resetStaleWorkDir(legacy, "aaaa\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(legacy, ".installed")); err != nil {
		t.Errorf("a working directory with no record was wiped: %v", err)
	}

	stale := t.TempDir()
	writeFile(t, filepath.Join(stale, ".installed"), "x")
	recordWorkDir(stale, "aaaa\n")
	if err := resetStaleWorkDir(stale, "aaaa\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stale, ".installed")); err != nil {
		t.Errorf("a working directory installed from the same artifacts was wiped: %v", err)
	}
	if err := resetStaleWorkDir(stale, "bbbb\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a working directory installed from other artifacts was kept (err %v)", err)
	}
}
