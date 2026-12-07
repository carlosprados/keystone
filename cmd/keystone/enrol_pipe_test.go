package main

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTheBootstrapCanComeThroughAPipe: a bootstrap handed over through a
// pipe, as `--bootstrap <(kpx get …)` does to keep the fleet's token off the
// disk, can be read once. The subcommand used to read it to learn its
// version and then again to act on it; the second open waited for a writer
// that never came, before any timeout applied and without a word in the log.
func TestTheBootstrapCanComeThroughAPipe(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"tok-1","entity_key":"pi-1","kind":"ingest","token":"wos_secret"}`)
	}))
	t.Cleanup(srv.Close)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	go func() {
		fmt.Fprintf(w, `{"version":2,"claimUrl":%q,"claimToken":"wos_fleet_claim_token","tenant":"acme"}`, srv.URL+"/claim")
		w.Close()
	}()
	bootstrap := fmt.Sprintf("/dev/fd/%d", r.Fd()) // what <(…) hands over

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	dir := filepath.Join(t.TempDir(), "enrol")
	done := make(chan int, 1)
	go func() {
		done <- runEnrol([]string{"--bootstrap", bootstrap, "--dir", dir, "--device", "pi-1", "--allow-http", "--timeout", "5s"})
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("enrol exit = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("enrol hung reading the bootstrap a second time")
	}
	if _, err := os.Stat(filepath.Join(dir, "current", "device.token")); err != nil {
		t.Fatalf("no token stored: %v", err)
	}
	// A pipe has no file to delete; saying the token is still there would
	// send the operator looking for one.
	if strings.Contains(logged.String(), "not removed") {
		t.Fatalf("enrol warned about the pipe as if it were a file left behind:\n%s", logged.String())
	}
}
