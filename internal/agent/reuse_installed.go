package agent

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/recipe"
)

// reuseInstalledArtifact installs nothing when the artifact is missing from
// the cache but already installed in workDir with the sha256 the recipe
// declares, and reports whether it did so. False means "fetch it as usual".
//
// A cache can go while the component stays: up to v0.29.0 the GC deleted the
// cache of every recipe a plan named from the store, which is what a campaign
// sends. The next install — a resume after an agent upgrade, a restart, a
// rollback — then downloaded the artifact again, from a signed URL that by
// then had expired, and left a device with an intact binary unable to start.
//
// What vouches for the installed bytes is the recipe's sha256, the same
// digest a delta is verified against: the recipe is signature-verified, or
// came through the authenticated API. The artifact's detached signature is not
// fetched again; it was checked when these bytes were installed.
//
//   - A staged artifact is the file itself, so its digest is checked, and it is
//     linked back into the cache, where a rollback and the GC expect it.
//   - An unpacked one cannot be checked file by file. It is reused only when
//     the working directory records that it was installed from this sha256
//     and its unpack marker is there; otherwise it is downloaded.
func reuseInstalledArtifact(artDir, workDir string, adef recipe.Artifact) bool {
	sha := strings.ToLower(strings.TrimSpace(adef.SHA256))
	if sha == "" {
		return false
	}
	name, err := artifact.CacheName(adef.URI)
	if err != nil {
		return false
	}
	if adef.Unpack {
		if hasCachedCopy(artDir, adef.URI) || !recordedSHA(workDir, sha) {
			return false
		}
		if _, err := os.Stat(filepath.Join(workDir, ".unpacked-"+name)); err != nil {
			return false
		}
		log.Printf("[artifact] %s is not cached; %s was unpacked from this sha256 and is reused, not downloaded", adef.URI, workDir)
		return true
	}

	// Any cached copy, this agent's or the one an older agent left at the top
	// of the version, goes the usual way: that path moves and verifies it.
	stagedDir := filepath.Join(artDir, stagedCacheName)
	if _, older := olderCachedCopy(artDir, adef.URI); older || hasCachedCopy(stagedDir, adef.URI) {
		return false
	}
	installed := filepath.Join(workDir, name)
	if artifact.VerifySHA256(installed, sha) != nil {
		return false
	}
	reseedCache(stagedDir, installed, adef.URI, sha)
	log.Printf("[artifact] %s is not cached; the copy installed in %s has its sha256 and is reused, not downloaded", adef.URI, workDir)
	return true
}

// recordedSHA reports whether workDir's record of what it was installed from
// lists sha.
func recordedSHA(workDir, sha string) bool {
	b, err := os.ReadFile(filepath.Join(workDir, workDirIdentityFile))
	if err != nil {
		return false
	}
	for _, line := range strings.Fields(string(b)) {
		if line == sha {
			return true
		}
	}
	return false
}

// reseedCache puts the installed copy back into the cache, a hard link as
// staging makes it, or a copy across filesystems. A failure costs only the
// next rollback a download; the component starts either way.
func reseedCache(stagedDir, installed, uri, sha string) {
	dst := filepath.Join(stagedDir, filepath.Base(installed))
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		log.Printf("[artifact] warning: could not cache %s again: %v", installed, err)
		return
	}
	_ = os.Remove(dst)
	if err := os.Link(installed, dst); err != nil {
		if err := copyWhole(installed, dst); err != nil {
			log.Printf("[artifact] warning: could not cache %s again: %v", installed, err)
			return
		}
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return
	}
	idx, _ := artifact.LoadIndex(stagedDir)
	idx.Put(artifact.IndexEntry{URI: uri, SHA256: sha, Path: dst, Size: fi.Size()})
	if err := idx.Save(); err != nil {
		log.Printf("[artifact] warning: failed to save index: %v", err)
	}
}

// copyWhole copies src to dst entirely. Not datasets' copyFile, which stops at
// the size of a manifest.
func copyWhole(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}
