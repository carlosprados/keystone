package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/carlosprados/keystone/internal/dataset"
	"github.com/carlosprados/keystone/internal/manifest"
)

// TestDatasetCacheKeepsOnlyTheCurrentPayload: every refresh downloads a new
// payload into the dataset's cache, and the cache used to keep them all until
// the next apply. A device that refreshes daily and is rarely redeployed grew
// it without bound.
func TestDatasetCacheKeepsOnlyTheCurrentPayload(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	t.Cleanup(srv.Close)

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })
	spec := dataset.Spec{Name: "oui"}
	for _, v := range []string{"oui-1.csv", "oui-2.csv"} {
		sum := sha256.Sum256([]byte("/" + v))
		m := &manifest.Manifest{Name: "oui", Artifact: manifest.Artifact{URI: srv.URL + "/" + v, SHA256: hex.EncodeToString(sum[:])}}
		if err := a.materialiseDataset(t.Context(), spec, m, filepath.Join("runtime", "datasets", "oui", v)); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
	}

	cache := filepath.Join("runtime", "artifacts", datasetCacheRoot, "oui")
	if _, err := os.Stat(filepath.Join(cache, "oui-1.csv")); err == nil {
		t.Error("the previous payload is still cached")
	}
	if _, err := os.Stat(filepath.Join(cache, "oui-2.csv")); err != nil {
		t.Errorf("the current payload is not cached: %v", err)
	}
	if _, err := os.Stat(filepath.Join("runtime", "datasets", "oui", "oui-1.csv", "oui-1.csv")); err != nil {
		t.Errorf("pruning the cache took the previous version's own copy with it: %v", err)
	}
}
