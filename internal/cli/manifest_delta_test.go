package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/manifest"
)

func writeTarGz(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, b := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(b)
	}
	_ = tw.Close()
	_ = gz.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// publishDelta lays out yesterday's and today's cve.db and today's payload,
// the way a publisher has them.
func publishDelta(t *testing.T) (dir string, old, new []byte) {
	t.Helper()
	t.Setenv("KEYSTONE_TRUST_BUNDLE", "")
	t.Setenv("KEYSTONE_LEAF_CERT", "")
	dir = t.TempDir()
	old = bytes.Repeat([]byte("CVE-2026-0001 vendor product 9.8\n"), 2000)
	new = append(append([]byte{}, old...), []byte("CVE-2026-0002 acme plc 7.5\n")...)
	_ = os.WriteFile(filepath.Join(dir, "old.db"), old, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "cve.db"), new, 0o644)
	writeTarGz(t, filepath.Join(dir, "cve.tar.gz"), map[string][]byte{"cve.db": new})
	return dir, old, new
}

// TestManifestNewWithoutADeltaIsUnchanged: the first publication has no base,
// and a publisher that passes no --delta-* flag gets the manifest it always got.
func TestManifestNewWithoutADeltaIsUnchanged(t *testing.T) {
	dir, _, _ := publishDelta(t)
	out := filepath.Join(dir, "m.toml")
	if err := runCLI("manifest", "new", "--name", "cve", "--uri", "https://h/cve.tar.gz", "-o", out, filepath.Join(dir, "cve.tar.gz")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), "[delta]") {
		t.Fatalf("a manifest with no delta asked for declares one:\n%s", b)
	}
}

// TestAPublishedDeltaRebuildsThePayloadFile is the publisher's whole path:
// the patch manifest delta writes, declared by manifest new, rebuilds the file
// the payload carries, checked against the digest the manifest records.
func TestAPublishedDeltaRebuildsThePayloadFile(t *testing.T) {
	dir, old, new := publishDelta(t)
	patch := filepath.Join(dir, "cve.patch")
	if err := runCLI("manifest", "delta", "--base", filepath.Join(dir, "old.db"), "-o", patch, filepath.Join(dir, "cve.db")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "m.toml")
	if err := runCLI("manifest", "new", "--name", "cve", "--uri", "https://h/cve.tar.gz", "-o", out,
		"--delta-uri", "https://h/cve.patch", "--delta-base", filepath.Join(dir, "old.db"), "--delta-from", "v1",
		filepath.Join(dir, "cve.tar.gz")); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(out)
	if err != nil {
		t.Fatalf("the manifest written does not parse: %v", err)
	}
	d := m.Delta
	if d == nil || d.File != "cve.db" || d.From != "v1" || d.URI != "https://h/cve.patch" {
		t.Fatalf("delta block = %+v", d)
	}
	if d.BaseSHA256 != artifact.SHA256Bytes(old) || d.SHA256 != artifact.SHA256Bytes(new) {
		t.Fatal("the delta's digests are not those of the two files")
	}
	p, _ := os.ReadFile(patch)
	got, err := artifact.ApplyDelta(d.Format, old, p, d.SHA256)
	if err != nil || !bytes.Equal(got, new) {
		t.Fatalf("the published patch does not rebuild the new file: %v", err)
	}
}

// TestADeltaNeedsAPayloadWithOneFile: the patch rebuilds one file, so a
// payload with two would install differently by delta and by download.
func TestADeltaNeedsAPayloadWithOneFile(t *testing.T) {
	dir, _, new := publishDelta(t)
	two := filepath.Join(dir, "two.tar.gz")
	writeTarGz(t, two, map[string][]byte{"cve.db": new, "README": []byte("x")})
	err := runCLI("manifest", "new", "--name", "cve", "--uri", "https://h/two.tar.gz", "-o", filepath.Join(dir, "m.toml"),
		"--delta-uri", "https://h/p", "--delta-base", filepath.Join(dir, "old.db"), two)
	if err == nil || !strings.Contains(err.Error(), "more than one file") {
		t.Fatalf("err = %v, want a refusal naming the extra file", err)
	}
}
