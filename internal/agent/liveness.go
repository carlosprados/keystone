package agent

import (
	"context"
	"log"
	"time"

	"github.com/carlosprados/keystone/internal/runner"
)

// containerLivenessEvery bounds how often the state poller asks a container
// runtime about one component. The poller ticks every 500ms; a container CLI
// call per tick per component would be a fork storm on a small device.
var containerLivenessEvery = 2 * time.Second

type livenessVerdict struct {
	// id is the container the verdict is about: a restart replaces it, and
	// the new one must not inherit the old one's "not running".
	id    string
	at    time.Time
	alive bool
	known bool
}

// containerAlive asks the runtime whether the container behind a component
// runs. known is false when it cannot tell: no handle, a runner that cannot
// check, or a runtime error. Callers must then keep what they believed,
// because reading "cannot ask" as "dead" restarts healthy workloads.
//
// fresh asks now; otherwise a verdict younger than containerLivenessEvery is
// repeated.
func (a *Agent) containerAlive(name string, fresh bool) (alive, known bool) {
	a.mu.RLock()
	h := a.handles[name]
	r := a.runners[name]
	a.mu.RUnlock()
	lc, ok := r.(runner.LivenessChecker)
	if h == nil || !ok || h.Type() != "container" {
		return false, false
	}

	if !fresh {
		a.livenessMu.Lock()
		v, ok := a.liveness[name]
		a.livenessMu.Unlock()
		if ok && v.id == h.ID() && time.Since(v.at) < containerLivenessEvery {
			return v.alive, v.known
		}
	}

	ctx, cancel := context.WithTimeout(a.Context(), 10*time.Second)
	defer cancel()
	alive, err := lc.Alive(ctx, h)
	known = err == nil
	if err != nil {
		log.Printf("[agent] component=%s error=%v msg=cannot ask the runtime whether the container runs; keeping its last known state", name, err)
	}
	a.livenessMu.Lock()
	a.liveness[name] = livenessVerdict{id: h.ID(), at: time.Now(), alive: alive, known: known}
	a.livenessMu.Unlock()
	return alive, known
}
