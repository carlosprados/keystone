package agent

import (
	"log"
	"os"
	"path/filepath"
	"strings"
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
