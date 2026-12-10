package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/runner"
	"github.com/carlosprados/keystone/internal/store"
)

// fakeContainer is a container handle with nothing behind it.
type fakeContainer struct{ id string }

func (h *fakeContainer) ID() string           { return h.id }
func (h *fakeContainer) Name() string         { return "c" }
func (h *fakeContainer) StartedAt() time.Time { return time.Time{} }
func (h *fakeContainer) Done() <-chan error   { return nil }
func (h *fakeContainer) Type() string         { return "container" }

// fakeRuntime answers Alive with whatever the test set, and counts the asks.
type fakeRuntime struct {
	runner.Runner
	mu    sync.Mutex
	alive bool
	err   error
	asks  int
}

func (r *fakeRuntime) Alive(context.Context, runner.Handle) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asks++
	return r.alive, r.err
}

// containerAgent holds one supervised container component "c" that the store
// reads as running and healthy: what a reconcile and the poller start from.
func containerAgent(rt *fakeRuntime) *Agent {
	a := newStateAgent()
	a.comps.Upsert(store.ComponentInfo{Name: "c", State: "running", LastHealth: "healthy"})
	a.markSupervised("c")
	a.handles["c"] = &fakeContainer{id: "c1"}
	a.runners["c"] = rt
	return a
}

// TestADeadContainerIsNeitherReportedRunningNorReused: issue #13. A container
// has no host PID, so neither the poller nor reuse could tell a dead one from
// a live one while its supervision loop was attached. They now ask the runtime.
func TestADeadContainerIsNeitherReportedRunningNorReused(t *testing.T) {
	a := containerAgent(&fakeRuntime{alive: false})
	if a.componentIsReusable("c", false) {
		t.Error("a container the runtime says is not running would be reused")
	}
	a.refreshComponentStates()
	if ci, _ := a.comps.Get("c"); ci.State != "stopped" {
		t.Errorf("state = %q, want stopped: the runtime says it is not running", ci.State)
	}
}

// TestARuntimeThatCannotAnswerChangesNothing: a containerd or CLI hiccup is no
// verdict. Reading it as "dead" would restart a healthy container.
func TestARuntimeThatCannotAnswerChangesNothing(t *testing.T) {
	a := containerAgent(&fakeRuntime{err: errors.New("containerd: connection refused")})
	if !a.componentIsReusable("c", false) {
		t.Error("a runtime error made a supervised container unreusable")
	}
	a.refreshComponentStates()
	if ci, _ := a.comps.Get("c"); ci.State != "running" {
		t.Errorf("state = %q, want running: a runtime error is not a verdict", ci.State)
	}
}

// TestThePollerDoesNotAskTheRuntimeEveryTick: it ticks every 500ms, and a
// container CLI call per tick per component is a fork storm on a small device.
// A restarted container is asked about at once all the same.
func TestThePollerDoesNotAskTheRuntimeEveryTick(t *testing.T) {
	rt := &fakeRuntime{alive: true}
	a := containerAgent(rt)
	for range 5 {
		a.refreshComponentStates()
	}
	if rt.asks != 1 {
		t.Errorf("asked the runtime %d times in five quick ticks, want 1", rt.asks)
	}
	a.handles["c"] = &fakeContainer{id: "c2"}
	a.refreshComponentStates()
	if rt.asks != 2 {
		t.Errorf("a new container was judged on the verdict about the old one (asks = %d, want 2)", rt.asks)
	}
}
