package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func sumOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// TestAFileURIInstallsFromTheDevice: the file is copied into the cache, not
// linked, so the medium changing afterwards cannot change verified bytes; the
// sha256 is checked as for a download; and the cache serves it next time.
func TestAFileURIInstallsFromTheDevice(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "usb", "app.bin")
	_ = os.MkdirAll(filepath.Dir(src), 0o755)
	body := []byte("build 1")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cache")

	path, cached, err := Ensure(t.Context(), cache, "file://"+src, sumOf(body), time.Minute, HTTPOptions{})
	if err != nil || cached {
		t.Fatalf("Ensure: path %q cached %v err %v", path, cached, err)
	}
	var a, b syscall.Stat_t
	_ = syscall.Stat(src, &a)
	_ = syscall.Stat(path, &b)
	if a.Ino == b.Ino {
		t.Error("the cache links the source file instead of copying it")
	}

	if err := os.WriteFile(src, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, cached, err := Ensure(t.Context(), cache, "file://"+src, sumOf(body), time.Minute, HTTPOptions{}); err != nil || !cached {
		t.Errorf("second Ensure: cached %v err %v, want the verified copy from the cache", cached, err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(body) {
		t.Errorf("cached bytes changed with the medium: %q", got)
	}
}

// TestAFileURIIsVerifiedAndFailsFast: wrong bytes are refused like a bad
// download, and a missing file, a directory or a malformed URI fail at once,
// without the backoff a flaky network gets.
func TestAFileURIIsVerifiedAndFailsFast(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app.bin")
	_ = os.WriteFile(src, []byte("build 1"), 0o644)

	if _, _, err := Ensure(t.Context(), filepath.Join(dir, "c1"), "file://"+src, sumOf([]byte("other")), time.Minute, HTTPOptions{}); err == nil {
		t.Error("a file whose sha256 does not match was accepted")
	}
	for _, uri := range []string{
		"file://" + filepath.Join(dir, "missing.bin"),
		"file://" + dir,
		"file://host" + src,
		"file:///dev/zero",
	} {
		start := time.Now()
		_, _, err := Ensure(t.Context(), filepath.Join(dir, "c2"), uri, sumOf([]byte("x")), time.Minute, HTTPOptions{})
		if err == nil {
			t.Errorf("%s: accepted", uri)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v to fail; a local error must not be retried", uri, d)
		}
	}
}
