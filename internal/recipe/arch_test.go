package recipe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const archRecipe = `
[metadata]
name = "com.example.cognix"
version = "1.0.0"

[[artifacts]]
uri = "https://example.com/cognix-amd64.tar.gz"
arch = "amd64"
unpack = true

[[artifacts]]
uri = "https://example.com/cognix-arm64.tar.gz"
arch = "arm64"
unpack = true

[[artifacts]]
uri = "https://example.com/config.tar.gz"
unpack = true

[lifecycle.run]
type = "process"

[lifecycle.run.exec]
command = "./cognix"
`

func loadAs(t *testing.T, arch, content string) (*Recipe, error) {
	t.Helper()
	prev := hostArch
	hostArch = arch
	t.Cleanup(func() { hostArch = prev })
	path := filepath.Join(t.TempDir(), "r.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func uris(r *Recipe) []string {
	var out []string
	for _, a := range r.Artifacts {
		out = append(out, a.URI)
	}
	return out
}

// TestADeviceGetsItsOwnArchitecture: one recipe serves every architecture; a
// device keeps the artifacts for its own and those that name none.
func TestADeviceGetsItsOwnArchitecture(t *testing.T) {
	for arch, want := range map[string]string{
		"arm64": "https://example.com/cognix-arm64.tar.gz https://example.com/config.tar.gz",
		"amd64": "https://example.com/cognix-amd64.tar.gz https://example.com/config.tar.gz",
	} {
		r, err := loadAs(t, arch, archRecipe)
		if err != nil {
			t.Fatalf("%s: %v", arch, err)
		}
		if got := strings.Join(uris(r), " "); got != want {
			t.Errorf("%s keeps %s, want %s", arch, got, want)
		}
	}
}

// TestADeviceTheRecipeDoesNotCoverIsRefused: a recipe that names
// architectures, none of them this device's, would install everything but
// the binary. It is refused, naming what the recipe does carry.
func TestADeviceTheRecipeDoesNotCoverIsRefused(t *testing.T) {
	_, err := loadAs(t, "riscv64", archRecipe)
	if err == nil {
		t.Fatal("a recipe with no artifact for riscv64 loaded on a riscv64 device")
	}
	for _, s := range []string{"riscv64", "amd64, arm64"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the error does not name %q: %v", s, err)
		}
	}
}

// TestAKernelArchNameIsRefused: uname -m says aarch64 where Go says arm64.
// Taken at its word it would match no device, so it is refused with the name
// to write instead — also on the path that only stores the recipe.
func TestAKernelArchNameIsRefused(t *testing.T) {
	content := strings.Replace(archRecipe, `arch = "arm64"`, `arch = "aarch64"`, 1)
	if _, err := Unmarshal([]byte(content)); err == nil || !strings.Contains(err.Error(), `write "arm64"`) {
		t.Fatalf("aarch64 was not refused with its Go name: %v", err)
	}
	content = strings.Replace(archRecipe, `arch = "arm64"`, `arch = "arm46"`, 1)
	if _, err := Unmarshal([]byte(content)); err == nil || !strings.Contains(err.Error(), "unknown arch") {
		t.Fatalf("a misspelt arch was not refused: %v", err)
	}
}

// TestARecipeWithoutArchIsUnchanged: every recipe written before the field.
func TestARecipeWithoutArchIsUnchanged(t *testing.T) {
	content := strings.ReplaceAll(archRecipe, "arch = ", "# arch = ")
	r, err := loadAs(t, "riscv64", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Artifacts) != 3 {
		t.Errorf("kept %d artifacts, want all 3", len(r.Artifacts))
	}
}
