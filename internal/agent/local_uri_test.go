package agent

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/dataset"
	"github.com/carlosprados/keystone/internal/recipe"
)

// TestAnAirGappedDatasetComesFromDisk: manifest and payload both on the
// device (a USB stick), no server anywhere. This is what the air-gapped
// example promises; before file:// only the manifest could be local.
func TestAnAirGappedDatasetComesFromDisk(t *testing.T) {
	t.Chdir(t.TempDir())
	usb, err := filepath.Abs("usb")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(usb, 0o755)
	data := []byte("00:00:0C Cisco\n")
	payload := tarGzOf(t, "oui.csv", data)
	writeFile(t, filepath.Join(usb, "oui.tar.gz"), string(payload))
	writeFile(t, filepath.Join(usb, "manifest.toml"), fmt.Sprintf(`schema = 1
name = "oui"
version = "v1"
published = %s

[artifact]
uri = "file://%s/oui.tar.gz"
sha256 = "%s"
size = %d
`, time.Now().UTC().Format(time.RFC3339), usb, artifact.SHA256Bytes(payload), len(payload)))

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	_, changed, err := a.resolveDataset(context.Background(), dataset.Spec{Name: "oui", Manifest: "file://" + usb + "/manifest.toml"})
	if err != nil || !changed {
		t.Fatalf("resolve: changed %v err %v", changed, err)
	}
	got, err := os.ReadFile(filepath.Join(a.datasets.VersionDir("oui", "v1"), "oui.csv"))
	if err != nil || string(got) != string(data) {
		t.Fatalf("dataset content %q err %v, want %q", got, err, data)
	}
}

// TestAFileArtifactIsHeldToTheSamePolicy: in secure mode a file:// artifact
// needs its sha256 and signature like any other, and a signature that does
// not verify refuses it. The transport changes, the trust does not.
func TestAFileArtifactIsHeldToTheSamePolicy(t *testing.T) {
	dir := t.TempDir()
	art := filepath.Join(dir, "app.bin")
	writeFile(t, art, "build 1")
	writeFile(t, art+".sig", "not a signature")
	writeFile(t, filepath.Join(dir, "leaf.pem"), "not a certificate")
	uri := "file://" + art

	gate := &Agent{}
	for _, adef := range []recipe.Artifact{
		{URI: uri},
		{URI: uri, SHA256: artifact.SHA256Bytes([]byte("build 1"))},
	} {
		if err := gate.ensureAndVerifyArtifact(t.Context(), t.TempDir(), t.TempDir(), adef); err == nil {
			t.Errorf("%+v: accepted without sha256 and signature", adef)
		}
	}

	a := &Agent{trustPool: x509.NewCertPool()}
	err := a.ensureAndVerifyArtifact(t.Context(), t.TempDir(), t.TempDir(), recipe.Artifact{
		URI: uri, SHA256: artifact.SHA256Bytes([]byte("build 1")),
		SigURI: uri + ".sig", CertURI: "file://" + filepath.Join(dir, "leaf.pem"),
	})
	if err == nil || !strings.Contains(err.Error(), "signature verify failed") {
		t.Errorf("a file:// artifact with a bad signature: err %v, want a signature failure", err)
	}
}
