package agent

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	sysrt "github.com/carlosprados/keystone/internal/runtime"
)

// TestReuseIsDecidedWhenTheComponentsLayerStarts: issue #14. Reconcile
// proposes keeping a component from cached state; the component confirms it
// against real liveness only when its own layer starts. Here "app" is
// unchanged, and the apply first stops the old version of an unrelated
// component, which takes two seconds to shut down. In that window app's probe
// turns unhealthy while its process and loop stay alive. Adopting it then
// would keep a sick instance; revoking without tearing it down would leave two
// instances fighting. The old one has to be gone before the new one starts.
func TestReuseIsDecidedWhenTheComponentsLayerStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)
	healthy := dir + "/healthy"
	writeFile(t, healthy, "")

	first := func(v int, shutdown string) string {
		path := fmt.Sprintf("first-%d.toml", v)
		writeFile(t, path, fmt.Sprintf(`
[metadata]
name = "com.test.first"
version = "%d.0.0"

[lifecycle.shutdown]
script = %q

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 300%d"]
`, v, shutdown, v))
		return path
	}
	writeFile(t, "app.toml", fmt.Sprintf(`
[metadata]
name = "com.test.app"
version = "1.0.0"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 3009"]

[lifecycle.run.health]
check = "cmd:test -f %s"
interval = "100ms"
timeout = "1s"
failure_threshold = 1
`, healthy))
	plan := func(firstRecipe string) string {
		return fmt.Sprintf("[[components]]\nname = \"first\"\nrecipe = %q\n\n[[components]]\nname = \"app\"\nrecipe = \"app.toml\"\n", firstRecipe)
	}

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	if err := a.ApplyPlanContent(plan(first(1, "sleep 2")), false); err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	oldPID := waitForPID(t, a, "app")
	t.Cleanup(func() { _ = syscall.Kill(-oldPID, syscall.SIGKILL) })

	applied := make(chan error, 1)
	go func() { applied <- a.ApplyPlanContent(plan(first(2, "true")), false) }()

	// The window: first's old version is shutting down.
	if err := os.Remove(healthy); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool { return !sysrt.IsProcessRunning(oldPID) },
		"app's old instance, unhealthy when its layer started, was not torn down")
	writeFile(t, healthy, "") // the fresh instance is healthy

	if err := <-applied; err != nil {
		t.Fatalf("apply v2: %v", err)
	}
	newPID := pidOf(t, a, "app")
	t.Cleanup(func() { _ = syscall.Kill(-newPID, syscall.SIGKILL) })
	if newPID == oldPID || !strings.HasSuffix(cmdlineOf(newPID), "sleep 3009") {
		t.Errorf("app runs pid %d (%q); want a fresh instance, the old one was %d", newPID, cmdlineOf(newPID), oldPID)
	}
}
