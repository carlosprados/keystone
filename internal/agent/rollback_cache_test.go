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

// TestRollbackNeedsNoNetwork: the version a rollback restores was running a
// moment ago, so its artifacts are on the device and the rollback must not
// fetch them again. It used to: the cache was collected after every apply,
// failed ones included, keeping only what the failed plan used. The previous
// version's cache went just before the rollback needed it, so a rollback
// without network, or with an expired artifact URL, ended in rollback_failed.
//
// The source goes away after the good version is installed. A rollback that
// still downloads fails here.
func TestRollbackNeedsNoNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	fastStablePoll(t)

	dir := t.TempDir()
	chdir(t, dir)

	payload := []byte("the previous version's artifact")
	sum := sha256.Sum256(payload)
	var gone atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if gone.Load() {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	recipeFor := func(version, artifact, script string) string {
		p := filepath.Join(dir, "svc-"+version+".recipe.toml")
		art := ""
		if artifact != "" {
			art = "[[artifacts]]\nuri = \"" + srv.URL + "/" + artifact + "\"\nsha256 = \"" + hex.EncodeToString(sum[:]) + "\"\n"
		}
		writeFile(t, p, `
[metadata]
name = "com.example.svc"
version = "`+version+`"
`+art+`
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
	goodPlan := plan("good", recipeFor("1.0.0", "svc-1.0.0.bin", "test -f svc-1.0.0.bin && exec sleep 60"))
	badPlan := plan("bad", recipeFor("2.0.0", "", "sleep 0.5; exit 1"))

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	if err := a.ApplyPlan(goodPlan, false); err != nil {
		t.Fatalf("good apply: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("good apply fetched the artifact %d times, want 1", hits.Load())
	}
	gone.Store(true)

	err := a.ApplyPlan(badPlan, false)
	if got := adapter.OutcomeOf(err); got != adapter.OutcomeRolledBack {
		t.Fatalf("outcome = %q (err %v), want rolled_back with the source gone", got, err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("the rollback went to the network: %d fetches, want 1", n)
	}
	if _, err := os.Stat(filepath.Join("runtime", "artifacts", "com.example.svc", "1.0.0")); err != nil {
		t.Fatalf("the restored version's cache is gone after the rollback: %v", err)
	}
}
