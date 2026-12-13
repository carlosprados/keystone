package agent

import (
	"os"
	"testing"

	"github.com/carlosprados/keystone/internal/state"
	"github.com/carlosprados/keystone/internal/store"
)

// TestTakeAdoptableRequiresAnUnchangedComponent is the condition that keeps
// adoption from becoming a silent downgrade.
//
// A component whose recipe moved is being started precisely because it must be
// different. Adopting the survivor there would leave the OLD build running
// while the agent reports the new one — a deployment that claims success and
// changed nothing, which is worse than the restart adoption exists to avoid.
func TestTakeAdoptableRequiresAnUnchangedComponent(t *testing.T) {
	a := newTestAgent(t, Options{InsecureSkipVerify: true})
	a.adoptable = map[string]int{"api": 4242, "worker": 4243}
	a.applyUnchanged = map[string]bool{"api": true} // worker changed

	if got := a.takeAdoptable("api"); got != 4242 {
		t.Errorf("unchanged component: got %d, want 4242", got)
	}
	if got := a.takeAdoptable("worker"); got != 0 {
		t.Errorf("changed component was adopted: got %d, want 0", got)
	}

	// The unclaimed survivor must stay on the list so it is reaped, not left
	// running unsupervised.
	if _, still := a.adoptable["worker"]; !still {
		t.Error("a survivor that was not adopted was dropped instead of kept for reaping")
	}
}

// TestTakeAdoptableHandsOutAPIDOnce: a PID is only safe to adopt while nothing
// has had the chance to reuse it.
func TestTakeAdoptableHandsOutAPIDOnce(t *testing.T) {
	a := newTestAgent(t, Options{InsecureSkipVerify: true})
	a.adoptable = map[string]int{"api": 4242}
	a.applyUnchanged = map[string]bool{"api": true}

	if got := a.takeAdoptable("api"); got != 4242 {
		t.Fatalf("first call: got %d", got)
	}
	if got := a.takeAdoptable("api"); got != 0 {
		t.Errorf("the same PID was handed out twice: %d", got)
	}
}

// TestTakeAdoptableOnAnUnknownComponent: the common case, and it must be free.
func TestTakeAdoptableOnAnUnknownComponent(t *testing.T) {
	a := newTestAgent(t, Options{InsecureSkipVerify: true})

	if got := a.takeAdoptable("never-seen"); got != 0 {
		t.Errorf("got %d, want 0", got)
	}
}

// TestAdoptableComponentsSkipsWhatIsNotOurs pins the identifying test: alive
// AND reparented to init. A live PID that is not an init orphan belongs to
// somebody else — the previous agent exited cleanly and took its children with
// it — and supervising a stranger is worse than restarting our own component.
func TestAdoptableComponentsSkipsWhatIsNotOurs(t *testing.T) {
	// This process is alive and is NOT an init orphan: it has a real parent.
	self := store.ComponentInfo{Name: "self", PID: 1}
	// PID 1 is init itself, which processIsInitOrphan reports false for
	// (its parent is 0), so it must not be offered.
	got := adoptableComponents([]store.ComponentInfo{
		self,
		{Name: "nopid", PID: 0},
		{Name: "negative", PID: -5},
	})

	if len(got) != 0 {
		t.Errorf("offered %v for adoption; none of these are ours", got)
	}
}

// TestAdoptionSurvivesTheResumeReconcile walks the path a crash actually takes,
// instead of setting the reconcile's verdict by hand — which is how the tests
// above passed while every survivor on a real device was reaped.
//
// After a crash the agent resets every component to stopped with no PID, so
// nothing is running under its supervision and no_touch comes out empty. A
// survivor must still be adopted when its recipe is unchanged.
func TestAdoptionSurvivesTheResumeReconcile(t *testing.T) {
	planned, oldPlan := singleComponentPlan("api", "")

	a := newStateAgent()
	// What New leaves behind on resume: the snapshot's components, reset.
	a.comps.Upsert(store.ComponentInfo{Name: "api", State: "stopped", PID: 0})
	a.adoptable = map[string]int{"api": 4242}

	actions, err := a.buildReconcileActions(oldPlan, planned)
	if err != nil {
		t.Fatalf("buildReconcileActions: %v", err)
	}
	if actions.noTouch["api"] {
		t.Fatal("api is no_touch after a crash; nothing supervises it, so it must be started (and adopted)")
	}
	if !actions.unchanged["api"] {
		t.Fatal("api is not unchanged; its recipe did not move")
	}

	a.applyUnchanged = cloneBoolMap(actions.unchanged)
	if got := a.takeAdoptable("api"); got != 4242 {
		t.Errorf("survivor of an unchanged component was not adopted: got %d, want 4242", got)
	}
}

// TestAChangedDependencyIsNotAdoptedAround: a dependent restarted because its
// dependency changed is not unchanged, so its survivor is reaped, not adopted.
func TestAChangedDependencyIsNotAdoptedAround(t *testing.T) {
	planned, oldPlan := singleComponentPlan("db", "")
	api, apiOld := singleComponentPlan("api", "")
	planned.byName["api"] = api.byName["api"]
	planned.byName["api"].deps = []string{"db"}
	planned.edges["db"] = []string{"api"}
	apiOld[0].Deps = []string{"db"}
	oldPlan = append(oldPlan, apiOld...)
	oldPlan[0].RecipeDigest = "an-older-db-recipe"

	a := newStateAgent()
	actions, err := a.buildReconcileActions(oldPlan, planned)
	if err != nil {
		t.Fatalf("buildReconcileActions: %v", err)
	}
	if actions.unchanged["db"] || actions.unchanged["api"] {
		t.Errorf("unchanged=%v; db changed and api depends on it, so neither may be adopted", actions.unchanged)
	}
}

// TestAPendingSurvivorStaysOnDisk: resume clears PIDs from the store, so until a
// survivor is adopted or reaped the snapshot is the only record of it. An agent
// that died in between — v0.12.2 did, on every adoption — used to boot knowing
// nothing about it, and started a second copy beside it.
func TestAPendingSurvivorStaysOnDisk(t *testing.T) {
	a := newStateAgent()
	a.stateDir = t.TempDir()
	a.comps.Upsert(store.ComponentInfo{Name: "api", State: "stopped", PID: 0})
	a.adoptable = map[string]int{"api": 4242}

	a.persistSnapshot()
	snap, err := state.Load(a.stateDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := adoptableComponentsPIDs(snap.Components)["api"]; got != 4242 {
		t.Fatalf("pending survivor persisted with pid %d, want 4242", got)
	}

	// Once settled it must stop being advertised, or the next boot would try
	// to adopt a PID that is gone or reused.
	a.mu.Lock()
	delete(a.adoptable, "api")
	a.mu.Unlock()
	a.persistSnapshot()
	snap, err = state.Load(a.stateDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := adoptableComponentsPIDs(snap.Components)["api"]; got != 0 {
		t.Errorf("settled survivor still persisted with pid %d", got)
	}
}

func adoptableComponentsPIDs(comps []store.ComponentInfo) map[string]int {
	out := map[string]int{}
	for _, ci := range comps {
		out[ci.Name] = ci.PID
	}
	return out
}

// TestAnApplyCascadesByDependencyType: a changed dependency restarts its
// hard and soft dependents and leaves an ordering one running, as a restart
// does. An apply used to restart all three.
func TestAnApplyCascadesByDependencyType(t *testing.T) {
	planned, oldPlan := singleComponentPlan("db", "")
	oldPlan[0].RecipeDigest = "an-older-db-recipe"
	for _, typ := range []string{"hard", "soft", "ordering"} {
		name := "via-" + typ
		c, cOld := singleComponentPlan(name, "")
		planned.byName[name] = c.byName[name]
		planned.byName[name].deps = []string{"db"}
		planned.byName[name].depTypes = map[string]string{"db": typ}
		planned.edges["db"] = append(planned.edges["db"], name)
		cOld[0].Deps = []string{"db"}
		cOld[0].DepTypes = map[string]string{"db": typ}
		oldPlan = append(oldPlan, cOld...)
	}

	a := newStateAgent()
	// Every component is running and supervised, so only the cascade decides.
	for name := range planned.byName {
		a.comps.Upsert(store.ComponentInfo{Name: name, State: "running", LastHealth: "healthy", PID: os.Getpid()})
		a.markSupervised(name)
	}
	actions, err := a.buildReconcileActions(oldPlan, planned)
	if err != nil {
		t.Fatalf("buildReconcileActions: %v", err)
	}
	for name, restart := range map[string]bool{"db": true, "via-hard": true, "via-soft": true, "via-ordering": false} {
		if actions.startTargets[name] != restart {
			t.Errorf("%s restarted = %v, want %v (start=%v)", name, actions.startTargets[name], restart, sortedKeys(actions.startTargets))
		}
	}
	if !actions.unchanged["via-ordering"] {
		t.Error("the ordering dependent is not unchanged, so a survivor of it would be reaped")
	}
}
