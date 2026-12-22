package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestAnApplyFetchesOnlyThisArchitecture: with artifacts for two
// architectures, an apply installs the device's own and never asks for the
// other, whose URL here leads nowhere.
func TestAnApplyFetchesOnlyThisArchitecture(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	dir := t.TempDir()
	t.Chdir(dir)
	bin := []byte("built for " + runtime.GOARCH)
	src := filepath.Join(dir, "app-"+runtime.GOARCH)
	writeFile(t, src, string(bin))
	sum := sha256.Sum256(bin)

	recipePath := filepath.Join(dir, "app.recipe.toml")
	writeFile(t, recipePath, `
[metadata]
name = "com.example.app"
version = "1.0.0"

[[artifacts]]
uri = "http://127.0.0.1:1/app-`+other+`"
arch = "`+other+`"

[[artifacts]]
uri = "file://`+src+`"
sha256 = "`+hex.EncodeToString(sum[:])+`"
arch = "`+runtime.GOARCH+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"app\"\nrecipe = \""+recipePath+"\"\n")

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	if err := a.ApplyPlan(plan, false); err != nil {
		t.Fatalf("the apply failed, so it reached for the %s artifact: %v", other, err)
	}
	got, err := os.ReadFile(filepath.Join(componentsRoot, "com.example.app", "1.0.0", "app-"+runtime.GOARCH))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(bin) {
		t.Errorf("the workdir holds %q, want %q", got, bin)
	}
}
