package store

import "sync"

// ComponentInfo represents a simplified view of a component for listing.
type ComponentInfo struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Restarts   int    `json:"restarts"`
	LastHealth string `json:"last_health"` // healthy|unhealthy|unknown
	PID        int    `json:"pid"`
	Recipe     string `json:"recipe,omitempty"`  // Recipe reference used in plan (path or name:version)
	Version    string `json:"version,omitempty"` // Resolved metadata.version from loaded recipe
	// Retained lists the earlier versions kept on the device besides Version,
	// newest first (--keep-versions): applying a plan that runs one of them
	// needs no network. Filled in when read, never stored.
	Retained []RetainedVersion `json:"retained,omitempty"`
}

// RetainedVersion is an earlier version kept on the device. ArtifactsSHA256 is
// what its working directory was installed from, in recipe order: a plan that
// declares other bytes under the same version is downloaded again.
type RetainedVersion struct {
	Version         string   `json:"version"`
	ArtifactsSHA256 []string `json:"artifacts_sha256,omitempty"`
}

// MemoryStore is a tiny in-memory store for components.
type MemoryStore struct {
	mu    sync.RWMutex
	items map[string]ComponentInfo
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{items: make(map[string]ComponentInfo)}
}

func (s *MemoryStore) Upsert(ci ComponentInfo) {
	s.mu.Lock()
	prev, ok := s.items[ci.Name]
	if ok {
		if ci.State == "" {
			ci.State = prev.State
		}
		if ci.Restarts == 0 {
			ci.Restarts = prev.Restarts
		}
		if ci.LastHealth == "" {
			ci.LastHealth = prev.LastHealth
		}
		if ci.PID == 0 {
			ci.PID = prev.PID
		}
		if ci.Recipe == "" {
			ci.Recipe = prev.Recipe
		}
		if ci.Version == "" {
			ci.Version = prev.Version
		}
	}
	if ci.LastHealth == "" {
		ci.LastHealth = "unknown"
	}
	s.items[ci.Name] = ci
	s.mu.Unlock()
}

// Replace stores ci verbatim, skipping the field-level merge Upsert performs.
//
// Upsert reads a zero field as "keep whatever was there", which makes it
// impossible to clear one: writing PID 0 for a component whose process is gone
// resurrects the dead PID instead. Callers that own the complete record and
// need a field back at its zero value use Replace.
func (s *MemoryStore) Replace(ci ComponentInfo) {
	s.mu.Lock()
	if ci.LastHealth == "" {
		ci.LastHealth = "unknown"
	}
	s.items[ci.Name] = ci
	s.mu.Unlock()
}

func (s *MemoryStore) List() []ComponentInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ComponentInfo, 0, len(s.items))
	for _, v := range s.items {
		out = append(out, v)
	}
	return out
}

func (s *MemoryStore) Get(name string) (ComponentInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.items[name]
	return v, ok
}
