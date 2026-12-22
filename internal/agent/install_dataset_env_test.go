package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/artifact"
)

// TestTheInstallScriptFindsTheDatasets: datasets are fetched before the
// install script so that it can ingest them, but only the run process was
// given the KEYSTONE_DATASET_* variables. The script had no way to find what
// had been fetched for it.
func TestTheInstallScriptFindsTheDatasets(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)

	data := []byte("00:00:0C Cisco\n")
	payload := tarGzOf(t, "oui.csv", data)
	writeFile(t, filepath.Join(dir, "oui.tar.gz"), string(payload))
	writeFile(t, filepath.Join(dir, "manifest.toml"), fmt.Sprintf(`schema = 1
name = "oui"
version = "v1"
published = %s

[artifact]
uri = "file://%s/oui.tar.gz"
sha256 = "%s"
size = %d
`, time.Now().UTC().Format(time.RFC3339), dir, artifact.SHA256Bytes(payload), len(payload)))

	r := filepath.Join(dir, "svc.recipe.toml")
	writeFile(t, r, `
[metadata]
name = "com.example.svc"
version = "1.0.0"

[[datasets]]
name     = "oui"
manifest = "file://`+dir+`/manifest.toml"

[lifecycle.install]
script = "cp \"$KEYSTONE_DATASET_OUI/oui.csv\" ingested"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
	p := filepath.Join(dir, "plan.toml")
	writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+r+"\"\n")

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	if err := a.ApplyPlan(p, false); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(componentsRoot, "com.example.svc", "1.0.0", "ingested"))
	if err != nil || string(got) != string(data) {
		t.Fatalf("the install script ingested %q (err %v), want %q", got, err, data)
	}
}
