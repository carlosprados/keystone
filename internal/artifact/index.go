package artifact

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// IndexEntry tracks a downloaded artifact.
type IndexEntry struct {
	URI     string    `json:"uri"`
	SHA256  string    `json:"sha256"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	Updated time.Time `json:"updated"`
}

// Index is a simple on-disk artifact index stored as JSON.
type Index struct {
	mu   sync.Mutex
	Root string
	File string
	M    map[string]IndexEntry // key: uri
}

func LoadIndex(root string) (*Index, error) {
	idx := &Index{Root: root, File: filepath.Join(root, "index.json"), M: map[string]IndexEntry{}}
	b, err := os.ReadFile(idx.File)
	if err != nil {
		return idx, nil // treat as empty
	}
	_ = json.Unmarshal(b, &idx.M)
	return idx, nil
}

func (i *Index) Save() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := os.MkdirAll(i.Root, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(i.M, "", "  ")
	if err != nil {
		return err
	}
	tmp := i.File + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, i.File)
}

func (i *Index) Get(uri string) (IndexEntry, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.M[uri]
	return e, ok
}

func (i *Index) Put(e IndexEntry) {
	i.mu.Lock()
	e.Updated = time.Now()
	i.M[e.URI] = e
	i.mu.Unlock()
}

// Delete removes the entry for uri, if there is one.
func (i *Index) Delete(uri string) {
	i.mu.Lock()
	delete(i.M, uri)
	i.mu.Unlock()
}

// EnforceCacheLimit trims artifacts by LRU (oldest Updated first) to keep total size <= maxBytes.
// It deletes files on disk and removes their index entries.
// EnforceCacheLimit keeps the cache under root within maxBytes, oldest entries
// first. The cache has one index per directory (a recipe version, its .staged
// copy, a dataset), so every index under root is read.
//
// inUse holds the "<a>/<b>" directories the plan in force uses, the same keys
// GC keeps. Nothing under them is evicted: those files are what a restart or a
// rollback restores from, and a staged one is hard-linked into a workdir, so
// removing it would free nothing and cost a download later. When what is in
// use alone exceeds the budget, nothing is evicted and the overrun is reported
// in the returned bytes, for the caller to log.
func EnforceCacheLimit(root string, maxBytes int64, inUse map[string]struct{}) (over int64, err error) {
	if maxBytes <= 0 {
		return 0, nil
	}
	type candidate struct {
		idx *Index
		key string
		e   IndexEntry
	}
	var (
		total     int64
		evictable []candidate
		indexes   []*Index
	)
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "index.json" {
			return nil
		}
		dir := filepath.Dir(path)
		idx, _ := LoadIndex(dir)
		indexes = append(indexes, idx)
		_, pinned := inUse[topDir(root, dir)]
		for k, e := range idx.M {
			st, err := os.Stat(e.Path)
			if err != nil {
				delete(idx.M, k) // stale entry
				continue
			}
			e.Size = st.Size()
			idx.M[k] = e
			total += e.Size
			if !pinned {
				evictable = append(evictable, candidate{idx, k, e})
			}
		}
		return nil
	})
	if walkErr != nil {
		return 0, walkErr
	}
	sort.Slice(evictable, func(i, j int) bool { return evictable[i].e.Updated.Before(evictable[j].e.Updated) })
	for _, c := range evictable {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(c.e.Path); err != nil && !os.IsNotExist(err) {
			continue
		}
		delete(c.idx.M, c.key)
		total -= c.e.Size
	}
	for _, idx := range indexes {
		_ = idx.Save()
	}
	if total > maxBytes {
		return total - maxBytes, nil
	}
	return 0, nil
}

// PruneIndex removes from dir's cache every entry but the one for keepURI,
// with its file. For a cache that only ever needs its latest download.
func PruneIndex(dir, keepURI string) {
	idx, _ := LoadIndex(dir)
	changed := false
	for k, e := range idx.M {
		if k == keepURI {
			continue
		}
		_ = os.Remove(e.Path)
		delete(idx.M, k)
		changed = true
	}
	if changed {
		_ = idx.Save()
	}
}

// topDir is the "<a>/<b>" directory under root that dir belongs to.
func topDir(root, dir string) string {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return ""
	}
	segs := strings.Split(filepath.ToSlash(rel), "/")
	if len(segs) < 2 {
		return ""
	}
	return segs[0] + "/" + segs[1]
}
