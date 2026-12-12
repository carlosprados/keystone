package agent

import (
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/deploy"
	"github.com/carlosprados/keystone/internal/metrics"
	"github.com/carlosprados/keystone/internal/recipe"
	"github.com/carlosprados/keystone/internal/store"
)

// updateHistory records the versions a successful apply runs, one per recipe,
// on top of what earlier applies ran, and returns the new history with the
// versions kept besides the current one: up to keep[name] per recipe, newest
// first.
//
// Only successful applies reach this, so a version that failed and was rolled
// back is never kept. A recipe the plan no longer uses loses its history: what
// is kept is a way back for a component that is still deployed.
func updateHistory(prev map[string][]string, current map[string]string, keep map[string]int) (hist, retained map[string][]string) {
	hist = make(map[string][]string, len(current))
	retained = make(map[string][]string, len(current))
	for name, version := range current {
		list := []string{version}
		for _, v := range prev[name] {
			if v != version {
				list = append(list, v)
			}
		}
		if n := keep[name]; len(list) > n+1 {
			list = list[:n+1]
		}
		hist[name] = list
		if len(list) > 1 {
			retained[name] = append([]string(nil), list[1:]...)
		}
	}
	return hist, retained
}

// fitRetainedToBudget drops kept versions, oldest first, until the artifact
// cache plus the working directories of the kept versions fit in limit bytes.
// The plan in force is never dropped: only kept versions are candidates, and
// what it uses is outside them. A version is dropped whole, cache and working
// directory together, since half of one is not a way back without network.
// Returns what is still kept.
func fitRetainedToBudget(artifactsRoot, componentsRoot string, retained map[string][]string, limit int64) map[string][]string {
	if limit <= 0 {
		return retained
	}
	usage := func() int64 {
		roots := []string{artifactsRoot}
		for name, versions := range retained {
			for _, v := range versions {
				roots = append(roots, filepath.Join(componentsRoot, name, v))
			}
		}
		return diskUsage(roots...)
	}
	for used := usage(); used > limit; used = usage() {
		name, version, ok := oldestRetained(retained)
		if !ok {
			break
		}
		_ = os.RemoveAll(filepath.Join(artifactsRoot, name, version))
		_ = os.RemoveAll(filepath.Join(componentsRoot, name, version))
		list := retained[name][:len(retained[name])-1]
		if len(list) == 0 {
			delete(retained, name)
		} else {
			retained[name] = list
		}
		log.Printf("[agent] dropped kept version %s %s: the artifact cache and the kept versions take %d bytes, over KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES (%d)", name, version, used, limit)
	}
	return retained
}

// oldestRetained picks the version to drop first: the deepest in its recipe's
// history, the longest history first, by name to stay deterministic.
func oldestRetained(retained map[string][]string) (name, version string, ok bool) {
	names := make([]string, 0, len(retained))
	for n := range retained {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		li, lj := len(retained[names[i]]), len(retained[names[j]])
		if li != lj {
			return li > lj
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		if l := retained[n]; len(l) > 0 {
			return n, l[len(l)-1], true
		}
	}
	return "", "", false
}

// diskUsage is the size of the regular files under roots, each file counted
// once however many names it has: a staged artifact is one file linked from
// the cache into its working directory.
func diskUsage(roots ...string) int64 {
	type inode struct{ dev, ino uint64 }
	seen := map[inode]struct{}{}
	var total int64
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				key := inode{uint64(st.Dev), st.Ino}
				if _, dup := seen[key]; dup {
					return nil
				}
				seen[key] = struct{}{}
			}
			total += info.Size()
			return nil
		})
	}
	return total
}

// retainedVersions describes what is kept of each recipe, as the API shows
// it: the version and the sha256 of the artifacts its working directory was
// installed from, so a control plane can tell before sending a plan back
// whether this device has those exact bytes.
func retainedVersions(componentsRoot string, retained map[string][]string) map[string][]store.RetainedVersion {
	out := make(map[string][]store.RetainedVersion, len(retained))
	for name, versions := range retained {
		for _, v := range versions {
			rv := store.RetainedVersion{Version: v}
			if b, err := os.ReadFile(filepath.Join(componentsRoot, name, v, workDirIdentityFile)); err == nil {
				rv.ArtifactsSHA256 = strings.Fields(string(b))
			}
			out[name] = append(out[name], rv)
		}
	}
	return out
}

// collectAfterApply frees what a successful apply no longer needs, keeping the
// plan in force and the versions kept besides it (Options.KeepVersions, or a
// recipe's own [lifecycle.install] keep_versions):
//
//  1. the artifact cache and the working directories of everything else go;
//  2. kept versions are dropped, oldest first, while the cache and the kept
//     working directories are over KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES;
//  3. the cache budget then evicts the files of what is left outside both.
//
// running maps each plan component to the recipe this apply loaded: what is
// kept comes from those, not from reading the recipes again, so a recipe that
// fails to load now cannot cost a running component its directory.
func (a *Agent) collectAfterApply(components []deploy.Component, running map[string]*recipe.Recipe) {
	const artifactsRoot = "runtime/artifacts"

	current := make(map[string]string, len(running))
	keepN := make(map[string]int, len(running))
	for _, r := range running {
		current[r.Metadata.Name] = r.Metadata.Version
		keepN[r.Metadata.Name] = a.keepVersions
		if n := r.Lifecycle.Install.KeepVersions; n != nil {
			keepN[r.Metadata.Name] = *n
		}
	}
	a.mu.RLock()
	prev := a.versionHistory
	a.mu.RUnlock()
	history, retained := updateHistory(prev, current, keepN)

	keep := func(base map[string]struct{}) map[string]struct{} {
		out := make(map[string]struct{}, len(base))
		for k := range base {
			out[k] = struct{}{}
		}
		for name, versions := range retained {
			for _, v := range versions {
				out[name+"/"+v] = struct{}{}
			}
		}
		return out
	}
	workDirs := make(map[string]struct{}, len(current))
	for name, v := range current {
		workDirs[name+"/"+v] = struct{}{}
	}

	inUse := artifactsInUse(components)
	_ = artifact.GC(artifactsRoot, keep(inUse))
	pruneWorkDirs(componentsRoot, keep(workDirs))

	retained = fitRetainedToBudget(artifactsRoot, componentsRoot, retained, a.artifactCacheLimit)
	for name, list := range history {
		history[name] = append(list[:1:1], retained[name]...)
	}
	if over, _ := artifact.EnforceCacheLimit(artifactsRoot, a.artifactCacheLimit, keep(inUse)); over > 0 {
		log.Printf("[artifact] WARNING the plan in force needs %d bytes more cache than KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES (%d) allows; nothing it uses is evicted, so a rollback stays local", over, a.artifactCacheLimit)
	}

	// The API and the metric speak of components, history of recipes.
	byRecipe := retainedVersions(componentsRoot, retained)
	shown := make(map[string][]store.RetainedVersion, len(running))
	series := make(map[string][]string, len(running))
	for comp, r := range running {
		if rv := byRecipe[r.Metadata.Name]; len(rv) > 0 {
			shown[comp] = rv
			series[comp] = retained[r.Metadata.Name]
		}
	}
	a.mu.Lock()
	a.versionHistory = history
	a.retained = shown
	a.mu.Unlock()
	metrics.SetRetainedVersions(series)
}
