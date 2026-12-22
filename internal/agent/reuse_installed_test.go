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
	"time"

	"github.com/carlosprados/keystone/internal/recipe"
)

func sha256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// artifactServer serves body until expired is set, then answers 403, as a
// signed URL past its expiry does. It counts every request.
func artifactServer(t *testing.T, body []byte) (*httptest.Server, *atomic.Bool, *atomic.Int32) {
	t.Helper()
	var expired atomic.Bool
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if expired.Load() {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &expired, &hits
}

// TestAResumeStartsTheInstalledCopyWhenTheCacheIsGone is the lab's case: an
// agent upgraded on a device whose artifact cache an earlier GC had deleted
// resumed the plan, downloaded the artifact again from a signed URL that had
// expired, got 403, and left the component failed with its binary intact in
// the working directory. Now the installed copy, which has the recipe's
// sha256, is used and put back into the cache, and nothing is asked of the
// server.
func TestAResumeStartsTheInstalledCopyWhenTheCacheIsGone(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	body := []byte("#!/bin/sh\nexec sleep 60\n")
	srv, expired, hits := artifactServer(t, body)

	recipePath := filepath.Join(dir, "wolverine.recipe.toml")
	writeFile(t, recipePath, `
[metadata]
name = "wolverine"
version = "0.2.4"

[[artifacts]]
uri = "`+srv.URL+`/wolverine?exp=1797697683&sig=abc"
sha256 = "`+sha256Hex(body)+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["./wolverine"]
`)
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"wolverine\"\nrecipe = \""+recipePath+"\"\n")

	first := New(Options{InsecureSkipVerify: true})
	if err := first.ApplyPlan(plan, false); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	cache := filepath.Join("runtime", "artifacts", "wolverine", "0.2.4")
	if err := os.RemoveAll(cache); err != nil {
		t.Fatal(err)
	}
	expired.Store(true)
	hits.Store(0)

	second := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = second.Close() })
	if !second.ResumesPlan() {
		t.Fatal("the agent does not resume the plan")
	}
	deadline := time.Now().Add(15 * time.Second)
	for state := ""; state != "running"; {
		for _, c := range second.GetComponents() {
			if c.Name == "wolverine" {
				state = c.State
			}
		}
		if state == "failed" || time.Now().After(deadline) {
			t.Fatalf("the resumed component is %q, not running", state)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the resume asked the server %d times for an artifact it had installed", n)
	}
	if !hasCachedCopy(filepath.Join(cache, stagedCacheName), srv.URL+"/wolverine?exp=1797697683&sig=abc") {
		t.Error("the installed copy was not put back into the cache")
	}
}

// TestAnInstalledCopyThatDiffersIsNotReused: only the recipe's own bytes are.
func TestAnInstalledCopyThatDiffersIsNotReused(t *testing.T) {
	dir := t.TempDir()
	artDir, workDir := filepath.Join(dir, "art"), filepath.Join(dir, "work")
	_ = os.MkdirAll(workDir, 0o755)
	writeFile(t, filepath.Join(workDir, "app"), "tampered")
	adef := recipe.Artifact{URI: "https://example.com/app", SHA256: sha256Hex([]byte("v1"))}
	if reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("a copy with another sha256 was reused")
	}
	adef.SHA256 = ""
	writeFile(t, filepath.Join(workDir, "app"), "v1")
	if reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("an artifact with no sha256 to check against was reused")
	}
}

// TestAnUnpackedArtifactIsReusedOnlyWhenRecorded: an unpacked directory
// cannot be hashed back to its archive, so it is reused only when the
// working directory records the archive's sha256 and its unpack marker.
func TestAnUnpackedArtifactIsReusedOnlyWhenRecorded(t *testing.T) {
	dir := t.TempDir()
	artDir, workDir := filepath.Join(dir, "art"), filepath.Join(dir, "work")
	_ = os.MkdirAll(workDir, 0o755)
	sha := sha256Hex([]byte("archive"))
	adef := recipe.Artifact{URI: "https://example.com/app.tar.gz?sig=x", SHA256: sha, Unpack: true}
	writeFile(t, filepath.Join(workDir, ".unpacked-app.tar.gz"), "2026-12-12T06:26:32Z")
	if reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("reused with no record of what the directory was installed from")
	}
	writeFile(t, filepath.Join(workDir, workDirIdentityFile), sha256Hex([]byte("other"))+"\n")
	if reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("reused although the record names another sha256")
	}
	writeFile(t, filepath.Join(workDir, workDirIdentityFile), sha+"\n")
	if !reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("not reused although the record and the marker are there")
	}
	_ = os.Remove(filepath.Join(workDir, ".unpacked-app.tar.gz"))
	if reuseInstalledArtifact(artDir, workDir, adef) {
		t.Fatal("reused without its unpack marker")
	}
}
