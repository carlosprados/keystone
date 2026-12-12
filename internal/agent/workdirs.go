package agent

import (
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/carlosprados/keystone/internal/recipe"
)

// componentsRoot holds one working directory per component version,
// runtime/components/<recipe name>/<version>, where its artifacts are unpacked
// and its process runs.
const componentsRoot = "runtime/components"

// pruneWorkDirs removes the working directory of every component version that
// keep (keys "<recipe name>/<version>") does not name, and a recipe directory
// left empty by that. It runs where the artifact cache is collected, after an
// apply that worked, so it never removes what a rollback restores.
//
// Without it every update left the previous version's tree behind: on a device
// that takes regular updates, a copy per release until the disk filled. Keeping
// those trees bought nothing, since installing a version always goes through
// the artifact cache, which the same collection already empties of versions
// the plan does not run.
//
// Only directories are removed. A file, a symlink or a dot-entry at either
// level is not something the agent made, so it is left alone.
func pruneWorkDirs(root string, keep map[string]struct{}) {
	names, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, n := range names {
		if !n.IsDir() || strings.HasPrefix(n.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, n.Name())
		versions, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		left := 0
		for _, v := range versions {
			if _, ok := keep[n.Name()+"/"+v.Name()]; ok || !v.IsDir() || strings.HasPrefix(v.Name(), ".") {
				left++
				continue
			}
			path := filepath.Join(dir, v.Name())
			if err := os.RemoveAll(path); err != nil {
				log.Printf("[agent] WARNING could not remove %s, a version the plan in force does not run: %v", path, err)
				left++
				continue
			}
			log.Printf("[agent] removed %s: the plan in force does not run %s %s", path, n.Name(), v.Name())
		}
		if left == 0 {
			_ = os.Remove(dir)
		}
	}
}

// workDirIdentityFile records, in a version's working directory, the sha256 of
// every artifact it was installed from.
const workDirIdentityFile = ".artifacts"

// workDirIdentity is what a version's working directory must have been
// installed from: the sha256 of each of its artifacts, in recipe order. Empty
// when an artifact declares none (only allowed with --insecure-skip-verify),
// since there is then nothing to compare.
func workDirIdentity(r *recipe.Recipe) string {
	var b strings.Builder
	for _, adef := range r.Artifacts {
		sha := strings.ToLower(strings.TrimSpace(adef.SHA256))
		if sha == "" {
			return ""
		}
		b.WriteString(sha + "\n")
	}
	return b.String()
}

// resetStaleWorkDir empties a version's working directory when it was
// installed from other bytes than the recipe now declares, so the install
// that follows starts clean: the artifacts are unpacked again and the install
// script runs again.
//
// A version name is not an identity. A build republished under the same
// version, with a different sha256, used to be downloaded into the cache and
// then not unpacked, because the unpack marker was already in the working
// directory: the old binary kept running and nothing said so.
//
// A directory with no record predates it. It is left as it is, the way every
// agent before this one did, and recorded by the install that follows: wiping
// it would re-run install scripts on every device the first time a component
// restarts after an agent upgrade.
func resetStaleWorkDir(workDir, identity string) error {
	if identity == "" {
		return nil
	}
	got, err := os.ReadFile(filepath.Join(workDir, workDirIdentityFile))
	if err != nil || string(got) == identity {
		return nil
	}
	log.Printf("[agent] %s was installed from other artifacts than its recipe now declares (same version, different sha256); reinstalling it from scratch", workDir)
	return os.RemoveAll(workDir)
}

// recordWorkDir notes what a working directory was installed from.
func recordWorkDir(workDir, identity string) {
	if identity == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(workDir, workDirIdentityFile), []byte(identity), 0o644); err != nil {
		log.Printf("[agent] WARNING could not record what %s was installed from: %v", workDir, err)
	}
}
