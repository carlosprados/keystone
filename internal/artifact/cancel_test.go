package artifact

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestACancelledDownloadKeepsItsProgress: a download whose context ends
// returns at once, not when its own timeout runs out, and leaves the bytes it
// had for the next attempt to resume from. Removed, a download that takes
// longer than the timeout started from zero every time and never finished.
func TestACancelledDownloadKeepsItsProgress(t *testing.T) {
	body := []byte(strings.Repeat("keystone", 4096))
	half := len(body) / 2
	var sentHalf = make(chan struct{})
	var stall atomic.Bool
	stall.Store(true)
	var resumedFrom atomic.Int64
	resumedFrom.Store(-1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			start = n
			resumedFrom.Store(int64(n))
			w.Header().Set("Content-Range", "bytes "+strconv.Itoa(n)+"-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-n))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		if !stall.Load() {
			_, _ = w.Write(body[start:])
			return
		}
		_, _ = w.Write(body[:half])
		w.(http.Flusher).Flush()
		close(sentHalf)
		// A link that has gone quiet: no more bytes until the client gives up.
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()

	cache := t.TempDir()
	uri := srv.URL + "/app.bin"
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-sentHalf; time.Sleep(200 * time.Millisecond); cancel() }()

	start := time.Now()
	_, _, err := Ensure(ctx, cache, uri, sumOf(body), time.Minute, HTTPOptions{})
	if err == nil {
		t.Fatal("a cancelled download reported success")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Ensure returned %s after its context ended", took)
	}
	if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("the error does not say the download was cancelled: %v", err)
	}
	partials, _ := filepath.Glob(filepath.Join(cache, "*.partial"))
	if len(partials) != 1 {
		t.Fatalf("the cancelled download left %d partial files, want 1", len(partials))
	}
	if fi, _ := os.Stat(partials[0]); fi.Size() != int64(half) {
		t.Fatalf("the partial file holds %d bytes, want %d", fi.Size(), half)
	}

	stall.Store(false)
	path, _, err := Ensure(t.Context(), cache, uri, sumOf(body), time.Minute, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resumedFrom.Load(); got != int64(half) {
		t.Errorf("the next download asked from byte %d, want %d", got, half)
	}
	if b, _ := os.ReadFile(path); string(b) != string(body) {
		t.Error("the resumed download does not hold the artifact's bytes")
	}
}
