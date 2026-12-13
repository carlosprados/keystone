package agent

import (
	"fmt"
	"os"
	"testing"
)

// TestMain fails the run if any test left a runtime/ directory in the
// package: the agent keeps its state relative to the working directory, so a
// test that builds an Agent without t.Chdir(t.TempDir()) writes into the
// source tree, and the next test to build one finds that state and resumes
// from it.
func TestMain(m *testing.M) {
	code := m.Run()
	if _, err := os.Stat("runtime"); err == nil {
		fmt.Fprintln(os.Stderr, "FAIL: a test wrote runtime/ into the package directory; build Agents under t.Chdir(t.TempDir())")
		_ = os.RemoveAll("runtime")
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// newTestAgent builds an Agent in a directory of its own, and closes it before
// the test's working directory is restored: an Agent left open keeps
// persisting its state, relative to whatever directory is current by then.
func newTestAgent(t *testing.T, opts Options) *Agent {
	t.Helper()
	t.Chdir(t.TempDir())
	a := New(opts)
	t.Cleanup(func() { _ = a.Close() })
	return a
}
