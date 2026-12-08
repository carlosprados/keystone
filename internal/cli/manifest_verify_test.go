package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(args ...string) error {
	root := NewRootCommand()
	root.SetArgs(args)
	root.SilenceUsage, root.SilenceErrors = true, true
	return root.Execute()
}

// newManifest writes an unsigned manifest for a small artifact and returns its path.
func newManifest(t *testing.T) string {
	t.Helper()
	t.Setenv("KEYSTONE_TRUST_BUNDLE", "")
	t.Setenv("KEYSTONE_LEAF_CERT", "")
	dir := t.TempDir()
	art := filepath.Join(dir, "feed.tar")
	if err := os.WriteFile(art, []byte("feed"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "feed.manifest.toml")
	if err := runCLI("manifest", "new", "--name", "com.example.feed", "--uri", "https://example.com/feed.tar",
		"--published", "2026-08-15T03:00:00Z", "-o", out, art); err != nil {
		t.Fatalf("manifest new: %v", err)
	}
	return out
}

// TestHalfAVerificationFails: `manifest verify --trust-bundle` with no
// certificate used to print "signature NOT checked" and exit 0. A CI job reads
// the exit status, so that was indistinguishable from a signature that
// verified; the documented walkthrough did exactly that every night.
func TestHalfAVerificationFails(t *testing.T) {
	m := newManifest(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"trust bundle, no certificate", []string{"--trust-bundle", "ca.pem"}, "nothing was verified"},
		{"certificate, no trust bundle", []string{"--cert", "signer.pem"}, "nothing was verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runCLI(append(append([]string{"manifest", "verify"}, tc.args...), m)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a failure saying %q", err, tc.want)
			}
		})
	}

	t.Run("bundle from the environment, no certificate", func(t *testing.T) {
		t.Setenv("KEYSTONE_TRUST_BUNDLE", "ca.pem")
		if err := runCLI("manifest", "verify", m); err == nil {
			t.Fatal("a trust bundle set in the environment and no certificate verified nothing and passed")
		}
	})
}

// TestDocumentOnlyCheckStillPasses: with neither a certificate nor a trust
// bundle, nothing was asked of the signature, and checking the document and
// --since alone is a legitimate use.
func TestDocumentOnlyCheckStillPasses(t *testing.T) {
	m := newManifest(t)
	if err := runCLI("manifest", "verify", "--since", "2026-08-14T03:00:00Z", m); err != nil {
		t.Fatalf("document-only check failed: %v", err)
	}
}
