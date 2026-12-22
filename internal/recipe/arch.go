package recipe

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
)

// hostArch is the architecture the agent selects artifacts for: the one it
// was built for, which is the userland it runs in. A variable so tests can
// play another device.
var hostArch = runtime.GOARCH

// knownArches are the Linux architectures Go builds for, in its own names. A
// name outside them is a typo — aarch64 for arm64, x86_64 for amd64 — and is
// refused: taken at its word, it would match no device and drop the artifact.
var knownArches = []string{"386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le", "mipsle", "ppc64", "ppc64le", "riscv64", "s390x"}

// archAliases are the names uname -m prints, with the name to write instead.
var archAliases = map[string]string{"x86_64": "amd64", "aarch64": "arm64", "armv7l": "arm", "armv6l": "arm", "i686": "386", "i386": "386"}

func validateArchNames(r *Recipe) error {
	for _, a := range r.Artifacts {
		if a.Arch == "" || slices.Contains(knownArches, a.Arch) {
			continue
		}
		if alias, ok := archAliases[a.Arch]; ok {
			return fmt.Errorf("artifact %q: arch %q is the kernel's name; write %q", a.URI, a.Arch, alias)
		}
		return fmt.Errorf("artifact %q: unknown arch %q; use Go's names: %s", a.URI, a.Arch, strings.Join(knownArches, ", "))
	}
	return nil
}

// selectArch keeps the artifacts this device runs: those with no arch, and
// those for its own. A recipe that names architectures and none of them is
// this device's is refused, not installed without its binary.
func selectArch(r *Recipe, host string) error {
	var kept []Artifact
	var offered []string
	matched := false
	for _, a := range r.Artifacts {
		switch {
		case a.Arch == "":
			kept = append(kept, a)
		case a.Arch == host:
			kept = append(kept, a)
			matched = true
		case !slices.Contains(offered, a.Arch):
			offered = append(offered, a.Arch)
		}
	}
	if !matched && len(offered) > 0 {
		return fmt.Errorf("no artifact for this device's architecture (%s); the recipe has them for %s", host, strings.Join(offered, ", "))
	}
	r.Artifacts = kept
	return nil
}
