package recipe

import (
	"errors"
	"fmt"
	"os"

	"github.com/carlosprados/keystone/internal/validate"
	toml "github.com/pelletier/go-toml/v2"
)

// Load reads a TOML recipe from disk into a Recipe struct.
func Load(path string) (*Recipe, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := parseAndValidate(b)
	if err != nil {
		return nil, err
	}
	if err := selectArch(r, hostArch); err != nil {
		return nil, fmt.Errorf("invalid recipe: %w", err)
	}
	return r, nil
}

// Unmarshal parses a TOML recipe from bytes.
func Unmarshal(b []byte) (*Recipe, error) {
	return parseAndValidate(b)
}

// parseAndValidate decodes a recipe and enforces the path-safety of its
// metadata and the JSON-Schema contract. Schema errors are returned (no longer
// best-effort/discarded), so malformed recipes are rejected before they can
// drive process/container execution.
//
// Unknown keys are recorded on the Recipe rather than rejected: the authoring
// path fails on them, the runtime path logs them. See validate.DecodeTOML for
// the two failure modes that split.
func parseAndValidate(b []byte) (*Recipe, error) {
	var r Recipe
	unknown, err := validate.DecodeTOML(b, &r)
	if err != nil {
		return nil, err
	}
	r.UnknownFields = unknown
	if err := validateMetadata(&r); err != nil {
		return nil, err
	}
	var generic map[string]any
	if err := toml.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	if err := validate.ValidateRecipeMap(generic); err != nil {
		return nil, fmt.Errorf("invalid recipe: %w", err)
	}
	if err := validateFileURIs(&r); err != nil {
		return nil, fmt.Errorf("invalid recipe: %w", err)
	}
	if err := validateArchNames(&r); err != nil {
		return nil, fmt.Errorf("invalid recipe: %w", err)
	}
	return &r, nil
}

// validateFileURIs refuses a malformed file:// URI when the recipe loads,
// where it is cheap to fix, instead of at install time on a device.
func validateFileURIs(r *Recipe) error {
	var uris []string
	for _, a := range r.Artifacts {
		uris = append(uris, a.URI, a.SigURI, a.CertURI)
	}
	for _, d := range r.Datasets {
		uris = append(uris, d.Manifest, d.SigURI, d.CertURI)
	}
	for _, u := range uris {
		if _, _, err := validate.FileURIPath(u); err != nil {
			return err
		}
	}
	return nil
}

// validateMetadata enforces that name and version are present and safe to use
// as filesystem path components. name/version flow into store filenames and
// runtime/{components,artifacts}/<name>/<version> paths, so rejecting traversal
// here closes those path-injection vectors at the parsing boundary.
func validateMetadata(r *Recipe) error {
	if r.Metadata.Name == "" || r.Metadata.Version == "" {
		return errors.New("invalid recipe: missing metadata.name or version")
	}
	if err := validate.ValidatePathSegment("recipe metadata.name", r.Metadata.Name); err != nil {
		return fmt.Errorf("invalid recipe: %w", err)
	}
	if err := validate.ValidatePathSegment("recipe metadata.version", r.Metadata.Version); err != nil {
		return fmt.Errorf("invalid recipe: %w", err)
	}
	return nil
}
