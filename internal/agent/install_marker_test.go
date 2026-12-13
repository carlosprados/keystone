package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestACorrectedInstallScriptRunsUnderTheSameVersion: wolverine 0.2.4 shipped
// with an install script that only ran chmod, then again, same name and
// version, with the one that writes its configuration. The marker from the
// first install skipped the second; the component started unconfigured, hit
// its restart limit, and had nothing to roll back to.
func TestACorrectedInstallScriptRunsUnderTheSameVersion(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)

	planWith := func(name, script string) string {
		r := filepath.Join(dir, name+".recipe.toml")
		writeFile(t, r, `
[metadata]
name = "com.example.svc"
version = "0.2.4"

[lifecycle.install]
script = "`+script+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
		p := filepath.Join(dir, "plan-"+name+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+r+"\"\n")
		return p
	}
	ran := func() string {
		b, _ := os.ReadFile(filepath.Join(componentsRoot, "com.example.svc", "0.2.4", "ran"))
		return string(b)
	}

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	steps := []struct{ plan, script, want string }{
		{"wrong", "echo chmod >> ran", "chmod\n"},
		{"fixed", "echo init >> ran", "chmod\ninit\n"},
		{"fixed-again", "echo init >> ran", "chmod\ninit\n"}, // same script: not again
	}
	for _, s := range steps {
		if err := a.ApplyPlan(planWith(s.plan, s.script), false); err != nil {
			t.Fatalf("apply %s: %v", s.plan, err)
		}
		if got := ran(); got != s.want {
			t.Errorf("after %s the install scripts that ran are %q, want %q", s.plan, got, s.want)
		}
	}
}

// TestAMarkerFromAnOlderAgentCountsAsInstalled: markers written before the
// script was recorded hold a timestamp only. Treating them as stale would run
// every component's install again on the first apply after an upgrade.
func TestAMarkerFromAnOlderAgentCountsAsInstalled(t *testing.T) {
	dir := t.TempDir()
	if !installNeeded(dir, "x") {
		t.Fatal("no marker: the script must run")
	}
	writeFile(t, filepath.Join(dir, installMarkerFile), "2026-12-12T20:16:00Z")
	if installNeeded(dir, "x") {
		t.Error("a marker from an older agent made the script run again")
	}
	markInstalled(dir, "x")
	if installNeeded(dir, "x") {
		t.Error("the script that was recorded runs again")
	}
	if !installNeeded(dir, "y") {
		t.Error("a different script did not run")
	}
}
