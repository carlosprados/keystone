package supervisor

// Minimal supervisor skeleton with a simple DAG and component lifecycle hooks.
// This is intentionally stdlib-only to keep the MVP self-contained.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"sync"
	"time"
)

// State represents the current state of a component.
type State string

const (
	StateNone       State = "none"
	StateInstalling State = "installing"
	StateStarting   State = "starting"
	StateRunning    State = "running"
	StateStopping   State = "stopping"
	StateStopped    State = "stopped"
	StateFailed     State = "failed"
)

// Component models a managed unit with lifecycle callbacks and dependencies.
type Component struct {
	Name      string
	Deps      []string
	mu        sync.Mutex
	state     State
	InstallFn func(ctx context.Context) error
	StartFn   func(ctx context.Context) error
	StopFn    func(ctx context.Context) error
	// ReadyCh is an optional channel that should be closed by the component
	// implementation when the service has actually started (e.g., child
	// process spawned). If set, Start will wait for it up to ReadyTimeout
	// before transitioning to Running.
	ReadyCh chan struct{}
	// ReadyErrCh is optional and lets async starters signal a terminal startup
	// failure before readiness was reached.
	ReadyErrCh   chan error
	ReadyTimeout time.Duration
	// AdoptFn, when set, is asked as the lifecycle begins whether to keep an
	// instance that is already running instead of installing and starting a
	// new one. It decides then, against the instance as it is at that moment,
	// and may tear the old instance down before answering false.
	AdoptFn func(ctx context.Context) bool
	// adopted records that the running instance predates this lifecycle: Stop
	// leaves it alone, since unwinding a failed start must not take down
	// something the start did not bring up.
	adopted bool
}

// NewComponent creates a component with the provided hooks.
func NewComponent(name string, deps []string, install, start, stop func(context.Context) error) *Component {
	return &Component{Name: name, Deps: deps, state: StateNone, InstallFn: install, StartFn: start, StopFn: stop, ReadyTimeout: 15 * time.Second}
}

// Adopted reports whether the component kept an instance that was already
// running rather than starting one.
func (c *Component) Adopted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adopted
}

// State returns the current component state.
func (c *Component) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// setState changes state with logging.
func (c *Component) setState(s State) {
	c.state = s
	log.Printf("[supervisor] component=%s state=%s", c.Name, s)
}

// Install runs the install hook when appropriate.
func (c *Component) Install(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateNone && c.state != StateStopped {
		return nil
	}
	if c.AdoptFn != nil {
		c.mu.Unlock()
		adopt := c.AdoptFn(ctx)
		c.mu.Lock()
		if adopt {
			// Its own transition, not installing → starting → running: none of
			// those happened, and an incident timeline must not say they did.
			c.adopted = true
			c.state = StateRunning
			log.Printf("[supervisor] component=%s state=%s adopted=true msg=kept the instance already running", c.Name, c.state)
			return nil
		}
	}
	c.setState(StateInstalling)
	if c.InstallFn != nil {
		if err := c.InstallFn(ctx); err != nil {
			c.setState(StateFailed)
			return err
		}
	}
	c.setState(StateStopped)
	return nil
}

// Start runs the start hook and moves to running.
func (c *Component) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateRunning {
		return nil
	}
	c.setState(StateStarting)
	if c.StartFn != nil {
		// release lock while running user code
		c.mu.Unlock()
		err := c.StartFn(ctx)
		c.mu.Lock()
		if err != nil {
			c.setState(StateFailed)
			return err
		}
	}
	// If a readiness channel is provided, wait for it before moving to running
	if ch := c.ReadyCh; ch != nil {
		timeout := c.ReadyTimeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		errCh := c.ReadyErrCh
		c.mu.Unlock()
		select {
		case <-ch:
			// ready
		case err := <-errCh:
			c.mu.Lock()
			c.setState(StateFailed)
			if err == nil {
				err = errors.New("start failed before readiness")
			}
			return err
		case <-ctx.Done():
			c.mu.Lock()
			c.setState(StateFailed)
			// Do not unlock here; defer will release the lock acquired at function entry
			return ctx.Err()
		case <-time.After(timeout):
			c.mu.Lock()
			c.setState(StateFailed)
			// Do not unlock here; defer will release the lock acquired at function entry
			return errors.New("start readiness timeout")
		}
		c.mu.Lock()
	}
	c.setState(StateRunning)
	return nil
}

// Stop invokes the stop hook and moves to stopped.
func (c *Component) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateRunning && c.state != StateStarting {
		return nil
	}
	if c.adopted {
		log.Printf("[supervisor] component=%s msg=left running: adopted, not started by this stack", c.Name)
		return nil
	}
	c.setState(StateStopping)
	if c.StopFn != nil {
		// release lock while running user code
		c.mu.Unlock()
		err := c.StopFn(ctx)
		c.mu.Lock()
		if err != nil {
			c.setState(StateFailed)
			return err
		}
	}
	c.setState(StateStopped)
	return nil
}

// Graph is a simple dependency graph.
type Graph struct {
	Nodes map[string]*Component
	Edges map[string][]string // from -> to (dependency -> dependent)
	InDeg map[string]int
}

// BuildGraph creates a DAG from components' dependencies.
func BuildGraph(comps []*Component) *Graph {
	g := &Graph{Nodes: map[string]*Component{}, Edges: map[string][]string{}, InDeg: map[string]int{}}
	for _, c := range comps {
		g.Nodes[c.Name] = c
		if _, ok := g.InDeg[c.Name]; !ok {
			g.InDeg[c.Name] = 0
		}
	}
	for _, c := range comps {
		for _, dep := range c.Deps {
			g.Edges[dep] = append(g.Edges[dep], c.Name)
			g.InDeg[c.Name]++
		}
	}
	return g
}

// TopoLayers returns ordered layers where each layer can start in parallel.
func (g *Graph) TopoLayers() ([][]string, error) {
	in := make(map[string]int, len(g.InDeg))
	maps.Copy(in, g.InDeg)
	var q []string
	for n, d := range in {
		if d == 0 {
			q = append(q, n)
		}
	}
	var layers [][]string
	visited := 0
	for len(q) > 0 {
		layer := append([]string{}, q...)
		layers = append(layers, layer)
		q = q[:0]
		for _, u := range layer {
			visited++
			for _, v := range g.Edges[u] {
				in[v]--
				if in[v] == 0 {
					q = append(q, v)
				}
			}
		}
	}
	if visited != len(g.Nodes) {
		return nil, errors.New("cycle detected in component graph")
	}
	return layers, nil
}

// StartStack starts components respecting the DAG.
func StartStack(parent context.Context, comps []*Component) error {
	// Create a derived context. On success it must stay alive so the started
	// components keep running under it, so cancellation only happens on a
	// failure path. The deferred guard cancels unless we reached a successful
	// return (keepRunning), which both releases the context on every error
	// path and satisfies vet's lostcancel check.
	ctx, cancel := context.WithCancel(parent)
	keepRunning := false
	defer func() {
		if !keepRunning {
			cancel()
		}
	}()

	g := BuildGraph(comps)
	layers, err := g.TopoLayers()
	if err != nil {
		return err
	}
	// started is written by every component goroutine of a layer, so it needs a
	// mutex: any plan with two components in the same layer would otherwise be
	// a concurrent map write.
	var startedMu sync.Mutex
	started := make(map[string]*Component)

	for i, layer := range layers {
		log.Printf("[supervisor] layer=%d components=%v msg=starting layer", i, layer)
		var wg sync.WaitGroup
		errCh := make(chan error, len(layer))

		installTimeout := installTimeoutFromEnv()
		for _, name := range layer {
			comp := g.Nodes[name]
			wg.Add(1)
			go func(c *Component) {
				defer wg.Done()
				// Install with a bounded timeout, start without (managed by caller)
				installCtx, cancelInstall := context.WithTimeout(ctx, installTimeout)
				defer cancelInstall()
				if err := c.Install(installCtx); err != nil {
					errCh <- fmt.Errorf("%s install: %w", c.Name, err)
					return
				}
				if err := c.Start(ctx); err != nil {
					errCh <- fmt.Errorf("%s start: %w", c.Name, err)
					return
				}
				startedMu.Lock()
				started[c.Name] = c
				startedMu.Unlock()
			}(comp)
		}
		wg.Wait()
		close(errCh)
		if first := <-errCh; first != nil {
			log.Printf("[supervisor] layer=%d error=%v msg=layer failed", i, first)
			cancel()
			// Stop what started so far (best-effort) with timeout.
			// cancel() above is idempotent with the deferred guard.
			stopCtx, stopCancel := context.WithTimeout(parent, 30*time.Second)
			for j := i; j >= 0; j-- {
				for _, n := range layers[j] {
					startedMu.Lock()
					s, ok := started[n]
					startedMu.Unlock()
					if ok {
						_ = s.Stop(stopCtx)
					}
				}
			}
			stopCancel()
			return first
		}
	}
	log.Println("[supervisor] all components running")
	keepRunning = true
	return nil
}

// installTimeoutFromEnv returns a timeout for the install phase. Default 2m.
// Override with KEYSTONE_INSTALL_TIMEOUT (e.g., "90s", "5m").
func installTimeoutFromEnv() time.Duration {
	v := os.Getenv("KEYSTONE_INSTALL_TIMEOUT")
	if v == "" {
		return 2 * time.Minute
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return 2 * time.Minute
}

// Demo helpers used for early smoke tests.
func MockInstall(label string, d time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func MockStart(label string, d time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func MockStop(label string, d time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
