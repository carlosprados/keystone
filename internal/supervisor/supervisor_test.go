package supervisor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTopoLayers(t *testing.T) {
	// A -> B -> C
	//      B -> D
	// E
	// Layers: [A, E], [B], [C, D]

	comps := []*Component{
		{Name: "A", Deps: []string{}},
		{Name: "B", Deps: []string{"A"}},
		{Name: "C", Deps: []string{"B"}},
		{Name: "D", Deps: []string{"B"}},
		{Name: "E", Deps: []string{}},
	}

	g := BuildGraph(comps)
	layers, err := g.TopoLayers()
	require.NoError(t, err)

	assert.Len(t, layers, 3)
	// Layer 0: A, E (order within layer is not guaranteed, but set content is)
	assert.ElementsMatch(t, []string{"A", "E"}, layers[0])
	// Layer 1: B
	assert.ElementsMatch(t, []string{"B"}, layers[1])
	// Layer 2: C, D
	assert.ElementsMatch(t, []string{"C", "D"}, layers[2])
}

func TestTopoLayers_Cycle(t *testing.T) {
	// A -> B -> A
	comps := []*Component{
		{Name: "A", Deps: []string{"B"}},
		{Name: "B", Deps: []string{"A"}},
	}

	g := BuildGraph(comps)
	_, err := g.TopoLayers()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cycle detected")
}

func TestStartStack(t *testing.T) {
	// A -> B
	var mu sync.Mutex
	var order []string

	startFn := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			return nil
		}
	}

	compA := NewComponent("A", nil, nil, startFn("A"), nil)
	compB := NewComponent("B", []string{"A"}, nil, startFn("B"), nil)

	err := StartStack(context.Background(), []*Component{compA, compB})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"A", "B"}, order)
}

func TestStartStack_Failure(t *testing.T) {
	// A (fails) -> B
	// Should fail at A and not start B

	compA := NewComponent("A", nil, nil, func(ctx context.Context) error {
		return assert.AnError
	}, nil)

	startedB := false
	compB := NewComponent("B", []string{"A"}, nil, func(ctx context.Context) error {
		startedB = true
		return nil
	}, nil)

	err := StartStack(context.Background(), []*Component{compA, compB})
	assert.Error(t, err)
	assert.False(t, startedB, "B should not have started")
}

// TestStartStack_WideLayerFailureUnwinds exercises a layer with several
// components starting in parallel, one of which fails. The successful siblings
// must be stopped on the way out — and, under -race, this is what catches
// concurrent writes to the bookkeeping of what has started.
func TestStartStack_WideLayerFailureUnwinds(t *testing.T) {
	var mu sync.Mutex
	stopped := map[string]bool{}

	stopFn := func(name string) func(context.Context) error {
		return func(ctx context.Context) error {
			mu.Lock()
			stopped[name] = true
			mu.Unlock()
			return nil
		}
	}
	okStart := func(context.Context) error { return nil }

	// Four independent components: same layer, started concurrently.
	comps := []*Component{
		NewComponent("A", nil, nil, okStart, stopFn("A")),
		NewComponent("B", nil, nil, okStart, stopFn("B")),
		NewComponent("C", nil, nil, okStart, stopFn("C")),
		NewComponent("D", nil, nil, func(ctx context.Context) error {
			return assert.AnError
		}, stopFn("D")),
	}

	err := StartStack(context.Background(), comps)
	assert.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"A", "B", "C"} {
		assert.True(t, stopped[name], "%s started successfully and must be stopped when the layer fails", name)
	}
}

// hooks counts the lifecycle hooks a component runs.
type hooks struct{ install, start, stop atomic.Int32 }

func (h *hooks) component(name string, deps []string, adopt func(context.Context) bool) *Component {
	c := NewComponent(name, deps,
		func(context.Context) error { h.install.Add(1); return nil },
		func(context.Context) error { h.start.Add(1); return nil },
		func(context.Context) error { h.stop.Add(1); return nil })
	c.AdoptFn = adopt
	return c
}

// TestAnAdoptedComponentRunsNoHook: issue #14. Adoption is a transition of
// its own; the instance already runs, so nothing is installed, started or,
// when a later layer fails, stopped.
func TestAnAdoptedComponentRunsNoHook(t *testing.T) {
	var h hooks
	kept := h.component("db", nil, func(context.Context) bool { return true })
	broken := NewComponent("api", []string{"db"}, nil, func(context.Context) error { return errors.New("boom") }, nil)

	if err := StartStack(context.Background(), []*Component{kept, broken}); err == nil {
		t.Fatal("the stack started although api failed")
	}
	if !kept.Adopted() || kept.State() != StateRunning {
		t.Fatalf("adopted=%v state=%s, want adopted and running", kept.Adopted(), kept.State())
	}
	if n := h.install.Load() + h.start.Load() + h.stop.Load(); n != 0 {
		t.Errorf("an adopted component ran %d hook(s): install=%d start=%d stop=%d", n, h.install.Load(), h.start.Load(), h.stop.Load())
	}
}

// TestARefusedAdoptionStartsNormally: AdoptFn answering false (the instance
// died since reconcile looked) is an ordinary install and start.
func TestARefusedAdoptionStartsNormally(t *testing.T) {
	var h hooks
	c := h.component("db", nil, func(context.Context) bool { return false })
	if err := StartStack(context.Background(), []*Component{c}); err != nil {
		t.Fatal(err)
	}
	if c.Adopted() || c.State() != StateRunning || h.install.Load() != 1 || h.start.Load() != 1 {
		t.Errorf("adopted=%v state=%s install=%d start=%d, want a normal start", c.Adopted(), c.State(), h.install.Load(), h.start.Load())
	}
}
