package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/dataset"
)

// deltaFeed serves a dataset publication: its manifest, a patch and the full
// payload, and records which of them were asked for.
type deltaFeed struct {
	mu       sync.Mutex
	files    map[string][]byte
	requests map[string]int
}

func (f *deltaFeed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests[r.URL.Path]++
	b, ok := f.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(b)
}

func (f *deltaFeed) asked(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[path]
}

func tarGzOf(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(content)
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// db returns n bytes that differ from the same call with another salt only in
// a few places, the way two days of a vulnerability database do.
func db(n int, salt string) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i/7)
	}
	copy(b[n/3:], salt)
	return b
}

type deltaCase struct {
	t                 *testing.T
	a                 *Agent
	feed              *deltaFeed
	url               string
	old, new, payload []byte
}

// newDeltaCase installs version v1 of the dataset "cve" (a single cve.db) and
// publishes v2 with a delta from it. patch is what the feed serves as the
// patch; nil serves the right one.
func newDeltaCase(t *testing.T, patch []byte) *deltaCase {
	t.Helper()
	t.Chdir(t.TempDir())
	c := &deltaCase{t: t, old: db(64<<10, "day one"), new: db(64<<10, "day two, with new entries")}
	c.payload = tarGzOf(t, "cve.db", c.new)
	if patch == nil {
		var err error
		if patch, err = artifact.GenerateDelta(c.old, c.new); err != nil {
			t.Fatal(err)
		}
	}
	c.feed = &deltaFeed{files: map[string][]byte{"/cve.tar.gz": c.payload, "/cve.patch": patch}, requests: map[string]int{}}
	srv := httptest.NewServer(c.feed)
	t.Cleanup(srv.Close)
	c.url = srv.URL

	c.a = New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = c.a.Close() })
	dir, err := c.a.datasets.Prepare("cve", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cve.db"), c.old, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.a.datasets.Activate("cve", "v1"); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *deltaCase) publish(delta string) {
	c.feed.files["/manifest.toml"] = []byte(fmt.Sprintf(`schema = 1
name = "cve"
version = "v2"
published = %s

[artifact]
uri = "%s/cve.tar.gz"
sha256 = "%s"
size = %d
%s`, time.Now().UTC().Format(time.RFC3339), c.url, artifact.SHA256Bytes(c.payload), len(c.payload), delta))
}

func (c *deltaCase) deltaBlock() string {
	return fmt.Sprintf(`
[delta]
uri = "%s/cve.patch"
from = "v1"
file = "cve.db"
base_sha256 = "%s"
sha256 = "%s"
`, c.url, artifact.SHA256Bytes(c.old), artifact.SHA256Bytes(c.new))
}

// refresh resolves v2 and returns what ended up in its cve.db.
func (c *deltaCase) refresh() []byte {
	c.t.Helper()
	_, changed, err := c.a.resolveDataset(context.Background(), dataset.Spec{Name: "cve", Manifest: c.url + "/manifest.toml"})
	if err != nil {
		c.t.Fatalf("refresh: %v", err)
	}
	if !changed {
		c.t.Fatal("refresh found nothing new")
	}
	got, err := os.ReadFile(filepath.Join(c.a.datasets.VersionDir("cve", "v2"), "cve.db"))
	if err != nil {
		c.t.Fatal(err)
	}
	return got
}

// TestADatasetIsRebuiltFromItsPatch: a device holding yesterday's version
// fetches today's patch and never the payload.
func TestADatasetIsRebuiltFromItsPatch(t *testing.T) {
	c := newDeltaCase(t, nil)
	c.publish(c.deltaBlock())
	if got := c.refresh(); !bytes.Equal(got, c.new) {
		t.Fatal("the rebuilt cve.db is not the new version")
	}
	if n := c.feed.asked("/cve.tar.gz"); n != 0 {
		t.Errorf("the full payload was downloaded %d time(s) although the patch applied", n)
	}
	if n := c.feed.asked("/cve.patch"); n != 1 {
		t.Errorf("the patch was asked for %d time(s), want 1", n)
	}
}

// Every way a delta can be wrong ends in the full download, and the version
// installed is the right one: a delta can save bandwidth, never install
// something the manifest did not sign.
func TestADeltaThatCannotBeUsedFallsBackToTheFullPayload(t *testing.T) {
	for _, tc := range []struct {
		name  string
		patch []byte
		setup func(c *deltaCase) string
	}{
		{"the device skipped a version, so its base is another file", nil, func(c *deltaCase) string {
			_ = os.WriteFile(filepath.Join(c.a.datasets.VersionDir("cve", "v1"), "cve.db"), db(64<<10, "day zero"), 0o644)
			return c.deltaBlock()
		}},
		{"the patch is not there", nil, func(c *deltaCase) string {
			delete(c.feed.files, "/cve.patch")
			return c.deltaBlock()
		}},
		{"the patch rebuilds something else", mustPatch(t, db(64<<10, "day one"), db(64<<10, "forged")), func(c *deltaCase) string {
			return c.deltaBlock()
		}},
		{"the patch is not a patch", []byte("garbage"), func(c *deltaCase) string {
			return c.deltaBlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newDeltaCase(t, tc.patch)
			c.publish(tc.setup(c))
			if got := c.refresh(); !bytes.Equal(got, c.new) {
				t.Fatal("the version installed is not the one the manifest signed")
			}
			if n := c.feed.asked("/cve.tar.gz"); n != 1 {
				t.Errorf("the full payload was downloaded %d time(s), want 1", n)
			}
		})
	}
}

// TestAFirstInstallDownloadsTheWholePayload: with nothing installed there is
// no base, whatever the manifest declares.
func TestAFirstInstallDownloadsTheWholePayload(t *testing.T) {
	c := newDeltaCase(t, nil)
	if err := os.RemoveAll(c.a.datasets.Dir("cve")); err != nil {
		t.Fatal(err)
	}
	c.publish(c.deltaBlock())
	if got := c.refresh(); !bytes.Equal(got, c.new) {
		t.Fatal("wrong content")
	}
	if n := c.feed.asked("/cve.patch"); n != 0 {
		t.Errorf("a patch was fetched with no base to apply it to")
	}
}

func mustPatch(t *testing.T, base, target []byte) []byte {
	t.Helper()
	p, err := artifact.GenerateDelta(base, target)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
