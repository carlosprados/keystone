package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestCloseWaitsForTheResume: an agent closed while it is still re-applying
// the last plan returns only once that resume has ended. Left running, the
// resume kept writing state after Close, into whatever directory was current
// by then: in the tests, the source tree.
func TestCloseWaitsForTheResume(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	t.Chdir(dir)

	recipePath := filepath.Join(dir, "svc.recipe.toml")
	writeRecipeWithInstall := func(script string) {
		writeFile(t, recipePath, `
[metadata]
name = "com.example.svc"
version = "1.0.0"

[lifecycle.install]
script = "`+script+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
	}
	writeRecipeWithInstall("true")
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"svc\"\nrecipe = \""+recipePath+"\"\n")

	first := New(Options{InsecureSkipVerify: true})
	if err := first.ApplyPlan(plan, false); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// The next start resumes the plan, and its changed install script holds
	// the resume until the agent's context ends.
	writeRecipeWithInstall("touch installing; sleep 30")
	// The resume's last steps take a while, so a Close that does not wait
	// returns before them.
	var ended atomic.Bool
	prev := resumeEnded
	resumeEnded = func() { time.Sleep(300 * time.Millisecond); ended.Store(true) }
	t.Cleanup(func() { resumeEnded = prev })
	second := New(Options{InsecureSkipVerify: true})
	if !second.ResumesPlan() {
		t.Fatal("the second agent does not resume the plan")
	}
	workDir := filepath.Join(componentsRoot, "com.example.svc", "1.0.0")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(workDir, "installing")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the resume never reached the install script")
		}
		time.Sleep(20 * time.Millisecond)
	}

	start := time.Now()
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= resumeCloseWait {
		t.Errorf("Close took %s: the resume did not end with the agent's context", took)
	}
	if !ended.Load() {
		t.Fatal("Close returned while the resume was still running")
	}
}

// TestAnEndedContextStopsTheWholeScript: a hook that started a child is
// stopped with it when its context ends. Killing only the shell left the
// child running and holding the output pipe, and the call waited for it.
func TestAnEndedContextStopsTheWholeScript(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runShellWithOutput(ctx, dir, "sleep 30 & echo $! > child; wait")
	if err == nil {
		t.Fatal("a script cut short by its context reported success")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the call returned after %s, waiting on the script's child", took)
	}
	b, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the script's child %d is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestCloseEndsADownloadInTheResume: an agent closed while its resume is
// fetching an artifact from a link that has gone quiet ends the download and
// returns. The download used to ignore the agent's context, and Close gave up
// on the resume only when its own wait ran out.
func TestCloseEndsADownloadInTheResume(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	t.Chdir(dir)

	var stall atomic.Bool
	requested := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !stall.Load() {
			_, _ = w.Write([]byte("v1"))
			return
		}
		w.Header().Set("Content-Length", "1048576")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case requested <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	}))
	defer srv.Close()

	recipePath := filepath.Join(dir, "svc.recipe.toml")
	writeRecipe := func(file string) {
		writeFile(t, recipePath, `
[metadata]
name = "com.example.svc"
version = "1.0.0"

[[artifacts]]
uri = "`+srv.URL+`/`+file+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
	}
	writeRecipe("app-1.bin")
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"svc\"\nrecipe = \""+recipePath+"\"\n")

	first := New(Options{InsecureSkipVerify: true})
	if err := first.ApplyPlan(plan, false); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// The next start resumes the plan, and the artifact it now names is not
	// cached: the resume waits on the quiet link.
	stall.Store(true)
	writeRecipe("app-2.bin")
	var ended atomic.Bool
	prev := resumeEnded
	resumeEnded = func() { ended.Store(true) }
	t.Cleanup(func() { resumeEnded = prev })
	second := New(Options{InsecureSkipVerify: true})
	if !second.ResumesPlan() {
		t.Fatal("the second agent does not resume the plan")
	}
	select {
	case <-requested:
	case <-time.After(10 * time.Second):
		t.Fatal("the resume never asked for the artifact")
	}

	start := time.Now()
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= resumeCloseWait {
		t.Errorf("Close took %s: the download did not end with the agent's context", took)
	}
	if !ended.Load() {
		t.Fatal("Close returned while the resume was still downloading")
	}
}
