package agent

import (
	"context"
	"log"
	"time"

	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/runner"
	"github.com/carlosprados/keystone/internal/store"
	"github.com/carlosprados/keystone/internal/supervisor"
	"github.com/carlosprados/keystone/internal/version"
)

// Ensure Agent implements adapter.CommandHandler at compile time.
var _ adapter.CommandHandler = (*Agent)(nil)

// GetPlanStatus returns the current plan status.
func (a *Agent) GetPlanStatus() *adapter.PlanStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()

	planNames := make(map[string]struct{}, len(a.planComps))
	for _, pc := range a.planComps {
		planNames[pc.Name] = struct{}{}
	}
	all := a.comps.List()
	components := make([]store.ComponentInfo, 0, len(planNames))
	for _, ci := range all {
		if _, ok := planNames[ci.Name]; ok {
			components = append(components, ci)
		}
	}
	ps := &adapter.PlanStatus{
		PlanPath:      a.planPath,
		Status:        a.planStatus,
		Error:         a.planErr,
		UnknownFields: append([]string(nil), a.planUnknown...),
		Components:    components,
	}
	if !a.lastReconcile.IsZero() {
		ps.LastReconcile = a.lastReconcile.Format(time.RFC3339)
		ps.LastReconcileResult = a.lastReconcileResult
	}
	if a.lastApply != nil {
		la := *a.lastApply
		ps.LastApply = &la
	}
	return ps
}

// GetPlanGraph returns the dependency graph and topological order.
func (a *Agent) GetPlanGraph() *adapter.GraphInfo {
	a.mu.RLock()
	defer a.mu.RUnlock()

	nodes := make([]string, 0, len(a.planComps))
	for _, pc := range a.planComps {
		nodes = append(nodes, pc.Name)
	}

	edges := map[string][]string{}
	indeg := map[string]int{}
	for _, pc := range a.planComps {
		for _, d := range pc.Deps {
			edges[d] = append(edges[d], pc.Name)
			indeg[pc.Name]++
		}
		if _, ok := indeg[pc.Name]; !ok {
			indeg[pc.Name] = 0
		}
	}

	order := topoOrder(edges, indeg)
	return &adapter.GraphInfo{
		Nodes: nodes,
		Edges: edges,
		Order: order,
	}
}

// GetComponents returns the list of all managed components.
func (a *Agent) GetComponents() []store.ComponentInfo {
	list := a.comps.List()
	a.mu.RLock()
	defer a.mu.RUnlock()
	for i := range list {
		list[i].Retained = a.retained[list[i].Name]
	}
	return list
}

// StopPlan stops all running components.
func (a *Agent) StopPlan() error {
	return a.stopPlanInternal(true)
}

func (a *Agent) stopPlanInternal(markPlanStopped bool) error {
	a.mu.Lock()
	cancels := a.cancels
	handles := a.handles
	runnersByName := a.runners
	a.cancels = make(map[string]context.CancelFunc)
	a.handles = make(map[string]runner.Handle)
	a.runners = make(map[string]runner.Runner)
	a.mu.Unlock()

	// Cancel managed loops first so restart_policy does not relaunch components while stopping.
	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}

	pr := runner.NewProcessRunner()
	for name, h := range handles {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		// Use stored runner if available, otherwise use appropriate runner based on type
		if compRunner, ok := runnersByName[name]; ok {
			_ = compRunner.Stop(stopCtx, h, 5*time.Second)
		} else if _, ok := h.(*runner.ProcessHandle); ok {
			_ = pr.Stop(stopCtx, h, 5*time.Second)
		} else {
			// Container without stored runner - try CLI runner
			if clir, err := runner.NewCLIRunner(); err == nil {
				_ = clir.Stop(stopCtx, h, 5*time.Second)
			}
		}
		shCtx, shCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = a.runComponentShutdownScript(shCtx, name)
		shCancel()
		stopCancel()
		if ci, ok := a.comps.Get(name); ok {
			ci.State = "stopped"
			a.comps.Upsert(ci)
		}
	}

	// Close runners that hold resources (e.g., containerd client).
	for _, rr := range runnersByName {
		if c, ok := rr.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	}

	if markPlanStopped {
		a.mu.Lock()
		a.planStatus = "stopped"
		a.mu.Unlock()
	}
	return nil
}

// StopComponent stops a single component by name.
func (a *Agent) StopComponent(name string) error {
	a.stopComponent(name)
	return nil
}

// RestartComponent restarts a component and its dependents.
// wait: "pid" (default) or "health"
// timeout: max time to wait for readiness
func (a *Agent) RestartComponent(name string, wait string, timeout time.Duration) (*adapter.RestartResult, error) {
	if wait == "" {
		wait = "pid"
	}
	if wait != "health" {
		wait = "pid"
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	// Get dependents in topological order
	depsOrder := a.planDependentsTopological(name, true)
	log.Printf("[handler] component=%s dependents=%v msg=restart: stopping dependents", name, depsOrder)

	// Stop dependents first (reverse dependency order)
	for _, dn := range depsOrder {
		log.Printf("[handler] dependent=%s msg=stopping dependent", dn)
		a.stopComponent(dn)
	}

	// Stop target
	log.Printf("[handler] target=%s msg=stopping target", name)
	a.stopComponent(name)

	// Start target
	log.Printf("[handler] target=%s msg=starting target", name)
	if err := a.restartFromPlan(name); err != nil {
		log.Printf("[handler] target=%s error=%v msg=restart failed to start", name, err)
		return nil, err
	}

	// Wait for target
	log.Printf("[handler] target=%s mode=%s timeout=%v msg=waiting for target", name, wait, timeout)
	if err := a.waitReady(name, wait, timeout); err != nil {
		log.Printf("[handler] target=%s error=%v msg=restart wait failed", name, err)
		return nil, err
	}
	log.Printf("[handler] target=%s pid=%d msg=target ready", name, a.currentPID(name))

	// Start dependents and wait for each
	depPIDs := map[string]int{}
	for _, dn := range depsOrder {
		log.Printf("[handler] dependent=%s msg=starting dependent", dn)
		_ = a.restartFromPlan(dn)
		if err := a.waitReady(dn, wait, timeout); err != nil {
			log.Printf("[handler] dependent=%s error=%v msg=dependent not ready", dn, err)
		}
		if pid := a.currentPID(dn); pid > 0 {
			depPIDs[dn] = pid
		}
	}

	return &adapter.RestartResult{
		Component:  name,
		PID:        a.currentPID(name),
		Dependents: depPIDs,
		Wait:       wait,
		Timeout:    timeout.String(),
	}, nil
}

// RestartComponentDry returns the planned stop/start order without executing.
func (a *Agent) RestartComponentDry(name string) *adapter.RestartDryResult {
	depsOrder := a.planDependentsTopological(name, true)
	startOrder := append([]string{name}, depsOrder...)
	return &adapter.RestartDryResult{
		StopOrder:  depsOrder,
		StartOrder: startOrder,
	}
}

// GetReadiness reports whether the plan in force is fully up. Not ready while
// the agent shuts down, while a plan is being applied, after an apply that
// failed with nothing to roll back to, or while any component is failed,
// installing, starting, stopping or unhealthy. Ready with no plan, or with the
// plan stopped by an operator: nothing that should run is down. A component
// that stopped on its own (a one-shot job that finished) does not count
// against it either.
func (a *Agent) GetReadiness() adapter.Readiness {
	if a.closed.Load() {
		return adapter.Readiness{Reason: "the agent is shutting down"}
	}
	a.mu.Lock()
	status := a.planStatus
	a.mu.Unlock()
	switch status {
	case "applying":
		return adapter.Readiness{Reason: "a plan is being applied"}
	case "failed":
		return adapter.Readiness{Reason: "the last apply failed"}
	}
	for _, c := range a.comps.List() {
		switch supervisor.State(c.State) {
		case supervisor.StateFailed, supervisor.StateInstalling, supervisor.StateStarting, supervisor.StateStopping:
			return adapter.Readiness{Reason: "a component is " + c.State}
		}
		if c.LastHealth == "unhealthy" {
			return adapter.Readiness{Reason: "a component is unhealthy"}
		}
	}
	return adapter.Readiness{Ready: true}
}

// GetHealth returns the agent health status.
func (a *Agent) GetHealth() *adapter.HealthStatus {
	h := &adapter.HealthStatus{
		Status:       "ok",
		Uptime:       time.Since(a.start).String(),
		Closed:       a.closed.Load(),
		TimeUTC:      time.Now().UTC().Format(time.RFC3339),
		ClockTrusted: true,
		ClockSource:  "system",
		AgentVersion: version.Version,
		AgentCommit:  version.Commit,
	}
	if a.clock != nil {
		h.ClockTrusted = a.clock.Trusted()
		h.ClockSource = a.clock.Origin()
	}
	return h
}
