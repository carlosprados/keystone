package validate

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// FileURIPath returns the path a file:// URI names. ok is false, with no
// error, for any URI that is not file://, so callers pass every other scheme
// on to their usual transport.
//
// Only one form is accepted: file:///an/absolute/clean/path. A host
// (file://server/x) would mean a network share the agent cannot reach as a
// file; a relative or unclean path (file:x, file:///a/../b) depends on the
// working directory or hides where it points; a query or fragment means
// nothing to a file. Each is refused by name rather than guessed at, because
// a recipe is the place to find out, not the device.
func FileURIPath(uri string) (path string, ok bool, err error) {
	if !strings.HasPrefix(strings.ToLower(uri), "file:") {
		return "", false, nil
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", true, fmt.Errorf("file URI %q: %w", uri, err)
	}
	switch {
	case u.Opaque != "":
		return "", true, fmt.Errorf("file URI %q: the path must be absolute, as file:///path", uri)
	case u.Host != "":
		return "", true, fmt.Errorf("file URI %q: a host is not supported; use file:///path for a file on the device", uri)
	case u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return "", true, fmt.Errorf("file URI %q: a query or fragment is not supported", uri)
	case !filepath.IsAbs(u.Path):
		return "", true, fmt.Errorf("file URI %q: the path must be absolute, as file:///path", uri)
	case filepath.Clean(u.Path) != u.Path:
		return "", true, fmt.Errorf("file URI %q: the path must be clean (no '..', '.', '//' or trailing '/'), as %s", uri, filepath.Clean(u.Path))
	}
	return u.Path, true, nil
}
