package cli

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/manifest"
	"github.com/carlosprados/keystone/internal/signing"
	"github.com/spf13/cobra"
)

func manifestDeltaCommand() *cobra.Command {
	var basePath, outPath string

	cmd := &cobra.Command{
		Use:   "delta --base <previous-file> <new-file>",
		Short: "Make the patch that turns the previous version of a dataset file into this one",
		Args:  cobra.ExactArgs(1),
		Long: `Write a bsdiff+zstd patch from --base to the new file, the format the agent
applies, and check that it rebuilds the new file before writing it.

Patch the file the dataset carries (cve.db), not the archive that ships it: one
changed byte reshuffles a gzip stream, so a patch between two .tar.gz files is
nearly as big as the file. Publish the patch next to the artifact and name it in
the manifest with ` + "`manifest new --delta-uri`" + `.

Generating needs several times the size of --base in memory: run it on the
publishing host, not on a device.

Purely local: no agent is contacted.`,
		Example: `  keystonectl manifest delta --base prev/cve.db --out cve-20261209.patch new/cve.db`,
		RunE: runs(func(_ *cobra.Command, args []string) error {
			base, err := os.ReadFile(basePath)
			if err != nil {
				return err
			}
			target, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			patch, err := artifact.GenerateDelta(base, target)
			if err != nil {
				return err
			}
			out := outPath
			if out == "" {
				out = args[0] + ".patch"
			}
			if err := os.WriteFile(out, patch, 0o644); err != nil {
				return err
			}
			fmt.Printf("wrote %s: %d bytes, for a %d-byte file (%.2f%%)\n",
				out, len(patch), len(target), 100*float64(len(patch))/float64(max(len(target), 1)))
			return nil
		}),
	}
	cmd.Flags().StringVar(&basePath, "base", "", "The file as the previous publication carried it")
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "Where to write the patch (default: <new-file>.patch)")
	_ = cmd.MarkFlagRequired("base")
	return cmd
}

// deltaFlags are manifest new's way to declare a delta.
type deltaFlags struct {
	uri, server, base, from string
}

func (f *deltaFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.uri, "delta-uri", "", "Where the patch for this publication is (see manifest delta)")
	cmd.Flags().StringVar(&f.server, "delta-server", "", "A delta server answering <server>/delta/<base>/<target>, instead of --delta-uri")
	cmd.Flags().StringVar(&f.base, "delta-base", "", "The dataset file as the previous publication carried it, the patch's starting point")
	cmd.Flags().StringVar(&f.from, "delta-from", "", "Version label of the previous publication, for people")
}

// build returns the [delta] block, or nil when no delta was asked for.
func (f *deltaFlags) build(artifactFile, artifactURI string) (*manifest.Delta, error) {
	if f.uri == "" && f.server == "" && f.base == "" && f.from == "" {
		return nil, nil
	}
	if f.base == "" {
		return nil, errors.New("a delta needs --delta-base: the file the patch starts from")
	}
	name, sum, err := payloadFile(artifactFile, artifactURI)
	if err != nil {
		return nil, fmt.Errorf("a delta rebuilds the payload's only file: %w", err)
	}
	baseSum, err := signing.DigestFile(f.base)
	if err != nil {
		return nil, err
	}
	return &manifest.Delta{
		URI: f.uri, Server: f.server, From: f.from,
		File: name, BaseSHA256: fmt.Sprintf("%x", baseSum), SHA256: sum,
	}, nil
}

// payloadFile names the one file an agent ends up with from this payload, and
// its digest: the only member of a tar or tar.gz, or the file itself, staged
// under the last segment of its URI.
func payloadFile(file, uri string) (name, sum string, err error) {
	if !artifact.LooksLikeArchive(file) {
		u, err := url.Parse(uri)
		if err != nil {
			return "", "", err
		}
		d, err := signing.DigestFile(file)
		if err != nil {
			return "", "", err
		}
		return path.Base(u.Path), fmt.Sprintf("%x", d), nil
	}

	f, err := os.Open(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	var r io.Reader = f
	if !strings.HasSuffix(file, ".tar") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", "", fmt.Errorf("%s: only tar, tar.gz or a plain file can carry a delta: %w", file, err)
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", file, err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return "", "", fmt.Errorf("%s holds %s, which is not a regular file", file, h.Name)
		}
		if name != "" {
			return "", "", fmt.Errorf("%s holds more than one file (%s, %s)", file, name, h.Name)
		}
		name = strings.TrimPrefix(path.Clean(h.Name), "./")
		if err := manifest.ValidateFileName(name); err != nil {
			return "", "", fmt.Errorf("%s: the file must sit at the top of the archive: %w", file, err)
		}
		hash := newSHA256()
		if _, err := io.Copy(hash, tr); err != nil {
			return "", "", err
		}
		sum = fmt.Sprintf("%x", hash.Sum(nil))
	}
	if name == "" {
		return "", "", fmt.Errorf("%s holds no file", file)
	}
	return name, sum, nil
}

func newSHA256() hash.Hash { return sha256.New() }
