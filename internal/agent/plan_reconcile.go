package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	semver "github.com/Masterminds/semver/v3"
	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/deploy"
	"github.com/carlosprados/keystone/internal/recipe"
	sysrt "github.com/carlosprados/keystone/internal/runtime"
	"github.com/carlosprados/keystone/internal/state"
)

type plannedComponent struct {
	item         deploy.Component
	rec          *recipe.Recipe
	recipeDigest string
	recipeID     string
	deps         []string
	depTypes     map[string]string // dependent-component-name -> normalized type
}

type plannedState struct {
	path      string
	plan      *deploy.Plan
	byName    map[string]*plannedComponent
	planMap   []state.PlanComponent
	edges     map[string][]string // dependency -> dependent
	indegrees map[string]int
}

// unknownFieldReports names every key the plan and its recipes carried that the
// agent does not understand, each already carrying its own line number.
//
// They are reported rather than refused because one recipe is published to many
// agents: an agent older than a field must still run it. What that tolerance
// costs is a silent typo, so the list surfaces twice — a dry run fails on it,
// where the author is one edit away from a fix, and an apply logs it and puts it
// in the plan status, where an operator can at least see it.
func (p *plannedState) unknownFieldReports() []string {
	var reports []string
	for _, u := range p.plan.UnknownFields {
		reports = append(reports, fmt.Sprintf("plan %s: %s", p.path, u))
	}
	// Sorted by component name: map iteration order would otherwise reshuffle
	// the message between two runs over the same unchanged files.
	for _, name := range sortedComponentNames(p.byName) {
		comp := p.byName[name]
		for _, u := range comp.rec.UnknownFields {
			reports = append(reports, fmt.Sprintf("recipe %s (component %s): %s", comp.item.RecipePath, name, u))
		}
	}
	return reports
}

func sortedComponentNames(m map[string]*plannedComponent) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type reconcileActions struct {
	stopTargets  map[string]bool
	startTargets map[string]bool
	noTouch      map[string]bool
	// unchanged is what the plan wants exactly as before: same recipe, and no
	// dependency that changed. It is noTouch before the liveness check, and the
	// difference is the whole point. noTouch means "keep the instance this agent
	// is supervising"; after a crash nothing is supervised, so noTouch is empty
	// by construction — and a survivor must be adopted precisely then.
	unchanged  map[string]bool
	stopOrder  []string
	startOrder []string
}

func (a *Agent) ApplyPlan(planPath string, dry bool) error {
	return a.applyPlanAs(planPath, dry, applyByRequest)
}

// applyPlanAs is ApplyPlan with a name for whoever is applying, reported to a
// caller that collides with it.
func (a *Agent) applyPlanAs(planPath string, dry bool, what string) error {
	if err := a.tryAcquireApply(what); err != nil {
		return err
	}
	defer a.releaseApply()
	err := a.applyPlanReconcileUnlocked(planPath, dry, true)
	if !dry {
		a.recordApply(err)
	}
	return err
}

// recordApply keeps the outcome of an apply for the plan status. It is called
// only once the apply lock was held, so a caller turned away because another
// apply was running does not overwrite that apply's result.
func (a *Agent) recordApply(err error) {
	r := &adapter.ApplyReport{
		At:      time.Now().UTC().Format(time.RFC3339),
		Outcome: adapter.OutcomeOf(err),
	}
	if err != nil {
		r.Error = err.Error()
	}
	a.mu.Lock()
	a.lastApply = r
	a.mu.Unlock()
}

// planReconcile loads the plan at planPath and works out the reconcile from
// the plan in force to it. It changes nothing.
func (a *Agent) planReconcile(planPath string, dry bool) (*plannedState, []string, *reconcileActions, error) {
	desired, err := a.loadPlannedState(planPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := a.checkPlannedRecipes(desired); err != nil {
		return nil, nil, nil, err
	}

	// A dry run is the authoring path: this is the one place where an unknown
	// key is worth refusing, because the person who can fix it is right here and
	// nothing is deployed yet. It returns before any state is touched.
	unknown := desired.unknownFieldReports()
	if dry && len(unknown) > 0 {
		return nil, nil, nil, fmt.Errorf("%w: unknown fields, which the agent would ignore: %s", adapter.ErrInvalidInput, strings.Join(unknown, "; "))
	}
	for _, u := range unknown {
		log.Printf("[agent] WARNING ignoring %s — the agent does not know this field; a dry run rejects it", u)
	}

	a.mu.RLock()
	oldPlanComps := append([]state.PlanComponent(nil), a.planComps...)
	a.mu.RUnlock()

	actions, err := a.buildReconcileActions(oldPlanComps, desired)
	if err != nil {
		return nil, nil, nil, err
	}
	return desired, unknown, actions, nil
}

// PreviewPlanContent is a dry run that returns the reconcile it computed.
//
// It holds the apply lock like an apply, so the plan it compares against is
// not changing under it, and reads the plan from a file of its own: the
// staging file belongs to a real apply.
func (a *Agent) PreviewPlanContent(content string) (*adapter.ApplyDryResult, error) {
	dir := filepath.Join("runtime", "plans")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "preview-*.toml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, werr := f.WriteString(content)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, werr
	}

	if err := a.tryAcquireApply(applyByRequest); err != nil {
		return nil, err
	}
	defer a.releaseApply()
	_, _, actions, err := a.planReconcile(f.Name(), true)
	if err != nil {
		return nil, err
	}
	res := &adapter.ApplyDryResult{
		StopOrder:  nonNil(actions.stopOrder),
		StartOrder: nonNil(actions.startOrder),
		NoTouch:    nonNil(sortedKeys(actions.noTouch)),
	}
	log.Printf("[agent] dry-run stop_order=%v start_order=%v no_touch=%v", res.StopOrder, res.StartOrder, res.NoTouch)
	return res, nil
}

// nonNil makes an empty list encode as [] rather than null: "nothing to stop"
// is an answer, not a missing one.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (a *Agent) applyPlanReconcileUnlocked(planPath string, dry, allowRollback bool) error {
	desired, unknown, actions, err := a.planReconcile(planPath, dry)
	if err != nil {
		return err
	}
	// What the rollback restores. The apply lock is held, so this is the plan
	// planReconcile compared against.
	a.mu.RLock()
	oldPlanPath := a.planPath
	oldPlanComps := append([]state.PlanComponent(nil), a.planComps...)
	a.mu.RUnlock()
	// "plan" is load-bearing in this line. These lists are computed before
	// anything runs, and one of them can still be wrong afterwards: a component
	// in no_touch is only reused if the supervisor then finds it alive AND
	// healthy — otherwise reuse is revoked and it is restarted, which the
	// per-component lines record ("reuse revoked, starting a fresh instance").
	// So the lists say what was decided, and the lines below say what happened.
	log.Printf("[agent] reconcile plan stop_order=%v start_order=%v no_touch=%v", actions.stopOrder, actions.startOrder, sortedKeys(actions.noTouch))

	// A dry run reports and changes nothing — not the plan in force, not its
	// path, not its status, not the snapshot. It used to record the previewed
	// plan as the one in force, under the status "dry-run", and every one of
	// those fields was then read as the truth: the next real apply compared the
	// plan with itself and did nothing; a restarted agent did not resume
	// ("dry-run" means nothing was ever installed), so a device that had only
	// been previewed came back from a power cut running nothing; a component
	// restart loaded the plan from a staging file already deleted; and a
	// reconcile skipped the plan as one an operator had stopped. A preview of
	// the plan in force did all of that too.
	if dry {
		log.Printf("[agent] dry-run stop=%v start=%v no_touch=%v", sortedKeys(actions.stopTargets), sortedKeys(actions.startTargets), sortedKeys(actions.noTouch))
		return nil
	}

	a.mu.Lock()
	a.planPath = planPath
	a.planStatus = "applying"
	a.planErr = ""
	a.planUnknown = unknown
	a.mu.Unlock()
	a.persistSnapshot()

	for _, name := range actions.stopOrder {
		a.stopComponent(name)
	}

	a.mu.Lock()
	a.applySkipStart = cloneBoolMap(actions.noTouch)
	a.applyUnchanged = cloneBoolMap(actions.unchanged)
	a.mu.Unlock()

	err = a.applyPlan(planPath)

	a.mu.Lock()
	a.applySkipStart = make(map[string]bool)
	a.applyUnchanged = make(map[string]bool)
	a.mu.Unlock()

	if err == nil {
		// Half of what a pending self-update has to prove: the plan applied and
		// its components came up healthy. The other half — that a control plane
		// can still hear from this device — is marked by whichever adapter
		// manages to publish. Neither alone is enough.
		if !dry {
			a.markUpdateConverged()
		}
		return nil
	}

	if !canRollBackTo(oldPlanPath, planPath, allowRollback) {
		if allowRollback && samePlanFile(oldPlanPath, planPath) {
			// Deliberately not "surviving components are left running": the
			// failed apply's own unwind already stopped whatever it started in
			// the failing layer. What is skipped here is the extra, total stop
			// of the plan — which is what would have taken down the components
			// this apply reused and never touched.
			log.Printf("[agent] apply failed and there is nothing to roll back to: %s was already the plan in effect, so the plan is not stopped and re-applied", planPath)
		}
		return &adapter.ApplyError{Outcome: adapter.OutcomeFailed, Err: err}
	}

	if blockers, unchecked := a.stateMigrationBlockers(oldPlanPath, desired); len(blockers) > 0 {
		for _, u := range unchecked {
			log.Printf("[agent] WARNING %s", u)
		}
		return &adapter.ApplyError{Outcome: adapter.OutcomeRollbackRefused, Err: fmt.Errorf("apply failed and the rollback was REFUSED: it would cross a state migration (%s). Rolling back reverts binaries and images, never the data a component wrote, so the previous build would face state it cannot read. Resolve the data side first, then apply the previous plan explicitly: %w",
			strings.Join(blockers, "; "), err)}
	} else {
		for _, u := range unchecked {
			log.Printf("[agent] WARNING %s; rolling back anyway", u)
		}
	}

	log.Printf("[agent] apply failed, attempting rollback to previous plan: %s", oldPlanPath)
	_ = a.stopPlanInternal(false)
	// Restore previous mapping immediately for API introspection while rollback runs.
	a.mu.Lock()
	a.planPath = oldPlanPath
	a.planComps = oldPlanComps
	a.mu.Unlock()
	a.persistSnapshot()

	rbErr := a.applyPlanReconcileUnlocked(oldPlanPath, false, false)
	if rbErr != nil {
		return &adapter.ApplyError{Outcome: adapter.OutcomeRollbackFailed, Err: fmt.Errorf("apply failed: %v; rollback failed: %w", err, rbErr)}
	}
	return &adapter.ApplyError{Outcome: adapter.OutcomeRolledBack, Err: fmt.Errorf("apply failed and rollback was completed: %w", err)}
}

// stateMigrationBlockers reports the components for which rolling back to
// oldPlanPath would move persistent state backwards past a version the previous
// build cannot read.
//
// The comparison is always a component against ITSELF across two plans. Two
// different components' numbers never meet: they describe different data with
// different histories, and comparing them would be meaningless — one project
// numbers its migrations by timestamp and another by a short sequence, so every
// cross-component comparison is noise.
//
// Returned separately: blockers, which refuse the rollback, and unchecked,
// which are cases where the answer is "cannot tell" — one side declares a
// version and the other does not. Those are reported and allowed through. The
// alternative, refusing on absence, would make the field impossible to adopt:
// the first plan that declares one always faces a predecessor that does not.
func (a *Agent) stateMigrationBlockers(oldPlanPath string, desired *plannedState) (blockers []string, unchecked []string) {
	old, err := a.loadPlannedState(oldPlanPath)
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read the previous plan %s to check for state migrations (%v)", oldPlanPath, err)}
	}

	for name, newComp := range desired.byName {
		oldComp, ok := old.byName[name]
		if !ok {
			continue
		}
		newV := newComp.rec.Lifecycle.Run.State.Version
		oldV := oldComp.rec.Lifecycle.Run.State.Version

		switch {
		case newV == nil && oldV == nil:
			// Neither recipe has an opinion: nothing to check, and saying so
			// on every apply would be noise.
		case newV == nil || oldV == nil:
			unchecked = append(unchecked, fmt.Sprintf(
				"component %s declares lifecycle.run.state.version on only one side of this rollback, so it cannot be checked", name))
		case *oldV < *newV:
			blockers = append(blockers, fmt.Sprintf(
				"component %s: state version %d -> %d", name, *newV, *oldV))
		}
	}

	sort.Strings(blockers)
	sort.Strings(unchecked)
	return blockers, unchecked
}

// canRollBackTo reports whether a failed apply has anywhere to roll back to.
//
// Two cases where it has not, and the second one is why this function exists:
//
//   - There was no previous plan at all.
//   - The previous plan IS this plan. Rolling back re-reads the same file, so it
//     can only re-apply the failure — and it gets there through
//     stopPlanInternal, which stops every component in the plan, the healthy
//     ones included. That turned one component failing to start into a total
//     outage, reachable from an MQTT command naming the planPath already
//     in effect, and from the boot resume.
//
// It is the path that decides, not the plan mapping. The rollback loads the plan
// from disk, so the same path with edited contents still rolls back into the
// very bytes that just failed.
func canRollBackTo(oldPlanPath, newPlanPath string, allowRollback bool) bool {
	if !allowRollback {
		return false
	}
	if strings.TrimSpace(oldPlanPath) == "" {
		return false
	}
	return !samePlanFile(oldPlanPath, newPlanPath)
}

// samePlanFile compares two plan paths after cleaning them, so "x.toml" and
// "./x.toml" are recognised as one file. It does not resolve symlinks or mix
// absolute with relative paths: those alias forms fall through to the old
// behaviour, which is a useless rollback rather than a wrong one.
func samePlanFile(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func (a *Agent) loadPlannedState(planPath string) (*plannedState, error) {
	p, err := deploy.Load(planPath)
	if err != nil {
		return nil, err
	}

	seenCompNames := map[string]struct{}{}
	metaToCompName := map[string]string{}
	byName := make(map[string]*plannedComponent, len(p.Components))

	for _, it := range p.Components {
		if _, dup := seenCompNames[it.Name]; dup {
			return nil, fmt.Errorf("plan contains duplicate component name: %s", it.Name)
		}
		seenCompNames[it.Name] = struct{}{}

		r, _, digest, err := a.resolveRecipeRef(it.RecipePath)
		if err != nil {
			return nil, fmt.Errorf("failed to load recipe for component %s (%s): %w", it.Name, it.RecipePath, err)
		}
		if prev, ok := metaToCompName[r.Metadata.Name]; ok {
			return nil, fmt.Errorf("duplicate recipe metadata.name %q in plan (components %s and %s)", r.Metadata.Name, prev, it.Name)
		}
		metaToCompName[r.Metadata.Name] = it.Name
		byName[it.Name] = &plannedComponent{
			item:         it,
			rec:          r,
			recipeDigest: digest,
			recipeID:     recipeIdentity(r),
		}
	}

	edges := map[string][]string{}
	indeg := map[string]int{}
	for name := range byName {
		indeg[name] = 0
	}

	for name, comp := range byName {
		for _, dep := range comp.rec.Dependencies {
			if err := validateDepType(dep.Type); err != nil {
				return nil, fmt.Errorf("component %s dependency %q: %w", name, dep.Name, err)
			}
			depType := normalizeDepType(dep.Type)
			depCompName, ok := metaToCompName[dep.Name]
			if !ok {
				if isPresenceMandatory(dep.Type) {
					return nil, fmt.Errorf("component %s has mandatory (%s) dependency %q not present in plan", name, depType, dep.Name)
				}
				log.Printf("[agent] component=%s msg=optional (%s) dependency %q not present in plan (ignored)", name, depType, dep.Name)
				continue
			}
			depComp := byName[depCompName]
			satisfied, derr := dependencyVersionSatisfied(dep.Version, depComp.rec.Metadata.Version)
			if derr != nil {
				return nil, fmt.Errorf("component %s dependency %q has invalid version constraint %q: %w", name, dep.Name, dep.Version, derr)
			}
			if !satisfied {
				if isPresenceMandatory(dep.Type) {
					return nil, fmt.Errorf("component %s mandatory (%s) dependency %q constraint %q not satisfied by %s", name, depType, dep.Name, dep.Version, depComp.rec.Metadata.Version)
				}
				log.Printf("[agent] component=%s msg=optional (%s) dependency %q constraint %q not satisfied by %s (ignored)", name, depType, dep.Name, dep.Version, depComp.rec.Metadata.Version)
				continue
			}
			comp.deps = append(comp.deps, depCompName)
			if comp.depTypes == nil {
				comp.depTypes = make(map[string]string)
			}
			comp.depTypes[depCompName] = depType
			edges[depCompName] = append(edges[depCompName], name)
			indeg[name]++
		}
	}

	order := topoOrder(edges, indeg)
	if len(order) != len(byName) {
		return nil, fmt.Errorf("dependency graph has a cycle")
	}

	planMap := make([]state.PlanComponent, 0, len(p.Components))
	for _, it := range p.Components {
		comp := byName[it.Name]
		deps := append([]string(nil), comp.deps...)
		sort.Strings(deps)
		var depTypes map[string]string
		if len(comp.depTypes) > 0 {
			depTypes = make(map[string]string, len(comp.depTypes))
			for k, v := range comp.depTypes {
				depTypes[k] = v
			}
		}
		planMap = append(planMap, state.PlanComponent{
			Name:          it.Name,
			RecipePath:    it.RecipePath,
			RecipeMeta:    comp.rec.Metadata.Name,
			RecipeVersion: comp.rec.Metadata.Version,
			RecipeID:      comp.recipeID,
			RecipeDigest:  comp.recipeDigest,
			Deps:          deps,
			DepTypes:      depTypes,
		})
	}

	return &plannedState{
		path:      planPath,
		plan:      p,
		byName:    byName,
		planMap:   planMap,
		edges:     edges,
		indegrees: indeg,
	}, nil
}

// cascades reports whether restarting dependency restarts dependent in this
// plan: by the type of the edge, as a restart does (shouldCascadeRestart). An
// apply used to follow every edge, so a component declaring an "ordering"
// dependency was restarted whenever that dependency changed, which the type
// exists to prevent.
func (p *plannedState) cascades(dependent, dependency string) bool {
	comp := p.byName[dependent]
	if comp == nil {
		return true
	}
	return shouldCascadeRestart(comp.depTypes[dependency])
}

func (a *Agent) buildReconcileActions(oldPlan []state.PlanComponent, desired *plannedState) (*reconcileActions, error) {
	oldByName := make(map[string]state.PlanComponent, len(oldPlan))
	oldEdges := map[string][]string{}
	for _, pc := range oldPlan {
		oldByName[pc.Name] = pc
		for _, d := range pc.Deps {
			oldEdges[d] = append(oldEdges[d], pc.Name)
		}
	}

	stopTargets := map[string]bool{}
	startTargets := map[string]bool{}
	noTouch := map[string]bool{}

	changedRoots := map[string]bool{}
	for name, comp := range desired.byName {
		old, exists := oldByName[name]
		if !exists {
			startTargets[name] = true
			changedRoots[name] = true
			continue
		}
		if a.componentChanged(old, comp) {
			stopTargets[name] = true
			startTargets[name] = true
			changedRoots[name] = true
			continue
		}
		noTouch[name] = true
	}
	for name := range oldByName {
		if _, ok := desired.byName[name]; !ok {
			stopTargets[name] = true
		}
	}

	queue := make([]string, 0, len(changedRoots))
	for n := range changedRoots {
		queue = append(queue, n)
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		for _, dep := range desired.edges[cur] {
			if _, existsOld := oldByName[dep]; !existsOld {
				continue
			}
			if startTargets[dep] {
				continue
			}
			if !desired.cascades(dep, cur) {
				continue
			}
			startTargets[dep] = true
			stopTargets[dep] = true
			queue = append(queue, dep)
		}
	}

	unchanged := map[string]bool{}
	for name := range desired.byName {
		if !startTargets[name] {
			unchanged[name] = true
		}
	}

	// Components left untouched must currently be alive and supervised.
	for name := range noTouch {
		comp := desired.byName[name]
		if a.componentIsReusable(name, reuseRequiresHealth(comp.rec)) {
			continue
		}
		startTargets[name] = true
		stopTargets[name] = true
		queue = append(queue, name)
	}
	// Propagate restarts to dependents from newly forced restarts above.
	seen = map[string]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		for _, dep := range desired.edges[cur] {
			if _, existsOld := oldByName[dep]; !existsOld {
				continue
			}
			if startTargets[dep] {
				continue
			}
			if !desired.cascades(dep, cur) {
				continue
			}
			startTargets[dep] = true
			stopTargets[dep] = true
			queue = append(queue, dep)
		}
	}

	noTouch = map[string]bool{}
	for name := range desired.byName {
		if !startTargets[name] {
			noTouch[name] = true
		}
	}

	stopOrder, err := inducedTopoOrder(stopTargets, oldEdges, true)
	if err != nil {
		return nil, err
	}
	startOrder, err := inducedTopoOrder(startTargets, desired.edges, false)
	if err != nil {
		return nil, err
	}

	return &reconcileActions{
		stopTargets:  stopTargets,
		startTargets: startTargets,
		noTouch:      noTouch,
		unchanged:    unchanged,
		stopOrder:    stopOrder,
		startOrder:   startOrder,
	}, nil
}

func inducedTopoOrder(nodes map[string]bool, edges map[string][]string, reverse bool) ([]string, error) {
	in := map[string]int{}
	for n := range nodes {
		in[n] = 0
	}
	subEdges := map[string][]string{}
	for from, tos := range edges {
		if !nodes[from] {
			continue
		}
		for _, to := range tos {
			if !nodes[to] {
				continue
			}
			subEdges[from] = append(subEdges[from], to)
			in[to]++
		}
	}

	order := topoOrder(subEdges, in)
	if len(order) != len(in) {
		return nil, fmt.Errorf("cycle detected while ordering reconcile actions")
	}
	if reverse {
		for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
			order[i], order[j] = order[j], order[i]
		}
	}
	return order, nil
}

func (a *Agent) componentChanged(old state.PlanComponent, desired *plannedComponent) bool {
	oldID := old.RecipeID
	if strings.TrimSpace(oldID) == "" {
		if old.RecipeMeta != "" && old.RecipeVersion != "" {
			oldID = fmt.Sprintf("%s:%s", old.RecipeMeta, old.RecipeVersion)
		}
	}
	if strings.TrimSpace(oldID) == "" && strings.Contains(old.RecipePath, ":") {
		oldID = old.RecipePath
	}
	if strings.TrimSpace(oldID) == "" {
		if ci, ok := a.comps.Get(old.Name); ok && old.RecipeMeta != "" && ci.Version != "" {
			oldID = fmt.Sprintf("%s:%s", old.RecipeMeta, ci.Version)
		}
	}
	if strings.TrimSpace(oldID) == "" {
		oldID = old.RecipePath
	}
	if oldID != desired.recipeID {
		return true
	}

	oldDigest := strings.TrimSpace(old.RecipeDigest)
	newDigest := strings.TrimSpace(desired.recipeDigest)
	if oldDigest == "" {
		// Conservative choice: if we don't know previous digest, force one restart.
		return true
	}
	if newDigest == "" {
		return false
	}
	return oldDigest != newDigest
}

// reuseRequiresHealth reports whether reusing a component must also see it
// reported healthy: only components that declare a health check ever get a
// health verdict, so requiring one from the rest would restart them forever.
func reuseRequiresHealth(r *recipe.Recipe) bool {
	return strings.TrimSpace(r.Lifecycle.Run.Health.Check) != "" ||
		len(r.Lifecycle.Run.Health.Exec) > 0
}

// componentIsReusable reports whether the component named name can be kept
// running as-is across a reconcile (classified no_touch) instead of being
// restarted.
//
// The cached state in a.comps is not enough on its own: it records the last
// observed transition, so a component can read running/healthy while the
// process is already gone. Adopting one of those freezes the API on a lie and
// leaves the component with nobody watching it, because a reused component
// gets no new RunManaged call — whatever health probe and restart policy it
// has must already be attached. Hence reuse additionally requires:
//
//   - a live supervision loop for it, and
//   - a live OS process, when the component runs as a process (PID > 0).
//
// Container components report PID 0 and cannot be probed by PID here; for
// those the supervision-loop check is the only liveness signal.
func (a *Agent) componentIsReusable(name string, requireHealth bool) bool {
	ci, ok := a.comps.Get(name)
	if !ok {
		return false
	}
	if ci.State != "running" {
		return false
	}
	if requireHealth && ci.LastHealth != "healthy" {
		return false
	}
	if !a.isSupervised(name) {
		log.Printf("[agent] component=%s msg=state reads running but no supervision loop is attached; will restart instead of reusing", name)
		return false
	}
	if ci.PID > 0 && !sysrt.IsProcessRunning(ci.PID) {
		log.Printf("[agent] component=%s pid=%d msg=state reads running but the process is gone; will restart instead of reusing", name, ci.PID)
		return false
	}
	if ci.PID == 0 {
		// A runtime that cannot answer is not a reason to restart a container
		// that its supervision loop still holds: only a definite "not running" is.
		if alive, known := a.containerAlive(name, true); known && !alive {
			log.Printf("[agent] component=%s msg=state reads running but the runtime says the container is not; will restart instead of reusing", name)
			return false
		}
	}
	return true
}

func recipeIdentity(r *recipe.Recipe) string {
	return fmt.Sprintf("%s:%s", r.Metadata.Name, r.Metadata.Version)
}

func (a *Agent) resolveRecipeRef(recipeRef string) (*recipe.Recipe, string, string, error) {
	resolvedPath := recipeRef
	r, err := recipe.Load(recipeRef)
	if err == nil {
		// Loaded from a filesystem path: enforce the recipe document signature
		// before it can drive any lifecycle hook.
		if verr := a.verifyRecipeFileSignature(recipeRef); verr != nil {
			return nil, "", "", verr
		}
	} else {
		name, version := parseRecipeStoreRef(recipeRef)
		path, serr := a.recipes.GetPath(name, version)
		if serr != nil {
			// Both lookups failed, and reporting only the path one sends the
			// reader to look for a file when the reference was meant for the
			// store. Naming the accepted form matters too: the separator is
			// ":" and the widespread convention is "@", so a reference written
			// as name@version fails with a message that would otherwise say
			// nothing about why.
			return nil, "", "", fmt.Errorf("recipe %q is neither a readable file (%v) nor in the recipe store (%v); store references are name:version, e.g. com.example.api:1.0.0", recipeRef, err, serr)
		}
		// From the store: trusted via the authenticated API, not re-verified.
		resolvedPath = path
		r, err = recipe.Load(path)
		if err != nil {
			return nil, "", "", err
		}
	}
	b, rerr := os.ReadFile(resolvedPath)
	if rerr != nil {
		// Fallback to deterministic digest from identity when raw source is not directly readable.
		sum := sha256.Sum256([]byte(recipeIdentity(r)))
		return r, resolvedPath, hex.EncodeToString(sum[:]), nil
	}
	sum := sha256.Sum256(b)
	return r, resolvedPath, hex.EncodeToString(sum[:]), nil
}

func parseRecipeStoreRef(ref string) (name, version string) {
	name = ref
	version = ""
	if parts := strings.Split(ref, ":"); len(parts) == 2 {
		return parts[0], parts[1]
	}
	return name, version
}

// normalizeDepType lowercases and trims a dependency type, defaulting the
// empty string to "hard" for backward compatibility.
func normalizeDepType(t string) string {
	s := strings.ToLower(strings.TrimSpace(t))
	if s == "" {
		return "hard"
	}
	return s
}

// validateDepType rejects values outside the supported set up front so plans
// with typos in `type` do not silently fall through to a different semantic.
func validateDepType(t string) error {
	switch normalizeDepType(t) {
	case "hard", "soft", "ordering":
		return nil
	default:
		return fmt.Errorf("invalid dependency type %q (allowed: hard, soft, ordering)", t)
	}
}

// isPresenceMandatory reports whether the dependency must be present in the
// plan for the plan to be valid. Mandatory: hard and ordering. Optional: soft.
func isPresenceMandatory(t string) bool {
	switch normalizeDepType(t) {
	case "hard", "ordering":
		return true
	default:
		return false
	}
}

// shouldCascadeRestart reports whether restarting the dependency should also
// restart the dependent. Cascading: hard and soft. Non-cascading: ordering.
func shouldCascadeRestart(t string) bool {
	switch normalizeDepType(t) {
	case "hard", "soft":
		return true
	default:
		return false
	}
}

func dependencyVersionSatisfied(constraint, actual string) (bool, error) {
	if strings.TrimSpace(constraint) == "" {
		return true, nil
	}
	c, err := semver.NewConstraint(strings.TrimSpace(constraint))
	if err != nil {
		return false, err
	}
	v, err := semver.NewVersion(strings.TrimSpace(actual))
	if err != nil {
		return false, err
	}
	return c.Check(v), nil
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkPlannedRecipes runs on the plan being applied, and only on it, the
// checks a component start runs again: refused here, before the apply stops
// anything and visible to a dry run, rather than halfway through a layer and
// rolled back. Not in loadPlannedState, which also reads the previous plan to
// compare state versions: a check that plan no longer passes would turn that
// comparison into "cannot tell".
func (a *Agent) checkPlannedRecipes(p *plannedState) error {
	names := make([]string, 0, len(p.byName))
	for name := range p.byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c := p.byName[name]
		if err := validateRunShape(c.rec); err != nil {
			return fmt.Errorf("%w: component %s (%s): %v", adapter.ErrInvalidInput, name, c.item.RecipePath, err)
		}
		if err := a.checkContainerPolicy(name, c.rec, true); err != nil {
			return fmt.Errorf("%w: %v", adapter.ErrInvalidInput, err)
		}
	}
	return nil
}
