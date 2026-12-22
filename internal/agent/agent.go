package agent

import (
	"context"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"errors"
	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/artifact"
	"github.com/carlosprados/keystone/internal/clock"
	"github.com/carlosprados/keystone/internal/config"
	"github.com/carlosprados/keystone/internal/dataset"
	"github.com/carlosprados/keystone/internal/deploy"
	"github.com/carlosprados/keystone/internal/metrics"
	"github.com/carlosprados/keystone/internal/recipe"
	"github.com/carlosprados/keystone/internal/runner"
	sysrt "github.com/carlosprados/keystone/internal/runtime"
	"github.com/carlosprados/keystone/internal/security"
	"github.com/carlosprados/keystone/internal/selfupdate"
	"github.com/carlosprados/keystone/internal/state"
	"github.com/carlosprados/keystone/internal/store"
	"github.com/carlosprados/keystone/internal/supervisor"
)

// Options defines basic runtime configuration for the agent.
type Options struct {
	HTTPAddr string
	// InsecureSkipVerify disables the mandatory artifact integrity policy
	// (sha256 + signature). Intended for local development/demo only.
	InsecureSkipVerify bool
	// ClockPolicy decides what happens when the system clock is behind the
	// agent's own evidence of the current time. Empty means high-water.
	ClockPolicy clock.Policy
	// ContainerPolicy decides what happens to a container that reaches
	// into the host; empty means permissive.
	ContainerPolicy ContainerPolicy
	// KeepVersions is how many versions of each component the agent keeps
	// besides the one the plan in force runs, with their artifacts and
	// working directories, so that applying an earlier plan again needs no
	// network. Zero keeps none.
	KeepVersions int
	// SelfUpdateRoot is the A/B install directory. Empty disables self-update
	// entirely: the agent then neither stages new versions nor confirms
	// itself, which is what every deployment that is upgraded from outside
	// wants.
	SelfUpdateRoot string
	// DeviceIdentityEnv is what a component with device_identity receives:
	// KEYSTONE_DEVICE_* entries pointing at the enrolled identity. Empty when
	// the agent has no enrolment, and then such a component is refused.
	DeviceIdentityEnv []string
}

// resumeCloseWait is how long Close waits for a plan resume still running.
// A var for tests.
var resumeCloseWait = 10 * time.Second

// resumeEnded runs as a plan resume ends. A test seam.
var resumeEnded = func() {}

// Agent is the top-level runtime handle for Keystone.
// For the MVP it only exposes health and a tiny local API surface.
type Agent struct {
	opts   Options
	closed atomic.Bool
	// resuming is the re-apply of the last plan started by New. Close waits
	// for it: left running, it went on writing state after the agent was
	// closed, into whatever directory was current by then.
	resuming sync.WaitGroup
	// updateConfirmation is nil unless this install can update itself. It
	// decides when the running version has proved itself well enough for the
	// pre-start gate to stop counting restarts against it.
	updateConfirmation *selfupdate.Confirmation
	start              time.Time
	mu                 sync.RWMutex
	snapMu             sync.Mutex
	// probes counts health probe results per component; see recordProbe.
	probesMu sync.Mutex
	probes   map[string]probeCount
	// applyInProgress acts as a process-wide critical section for plan apply operations.
	applyInProgress atomic.Bool
	applyHolderMu   sync.Mutex
	applyHolder     applyHolder
	comps           *store.MemoryStore
	handles         map[string]runner.Handle // Process or container handles
	runners         map[string]runner.Runner // Runner instances (for containers that need cleanup)
	// liveness caches the last container liveness verdict per component, so
	// the state poller does not fork a container CLI every half second.
	livenessMu sync.Mutex
	liveness   map[string]livenessVerdict
	cancels    map[string]context.CancelFunc
	// supervised tracks components with a live RunManaged loop attached. A
	// component missing from this map is not being watched by anybody: its
	// health probe and restart policy are gone even if the process happens to
	// be alive, so a reconcile must never adopt it as "running".
	supervised map[string]bool
	// applySkipStart marks components that should be kept running as-is during
	// the current reconcile apply pass.
	applySkipStart map[string]bool
	// applyUnchanged marks components whose recipe and dependencies the current
	// apply leaves as they were, whether or not they are running. It is the
	// test adoption uses; see reconcileActions.unchanged.
	applyUnchanged map[string]bool
	// resumesPlan is whether this run re-applies a saved plan at startup.
	resumesPlan bool
	// adoptable maps a component name to a PID that survived the previous
	// agent run and can be taken over instead of restarted. Consumed once: a
	// PID is only safe to adopt while nothing has had the chance to reuse it.
	adoptable map[string]int
	// survivorIDs pins each survivor's PID to the process the previous run
	// recorded (see stillOurs); nil when its snapshot predates identities.
	survivorIDs map[string]state.ProcessIdentity
	// shutdown context - set via SetContext, used for graceful shutdown
	ctx       context.Context
	ctxCancel context.CancelFunc
	// plan tracking
	planPath   string
	planStatus string // idle | applying | running | failed
	planErr    string
	// planUnknown holds the keys the current plan and its recipes carry that
	// this agent does not understand. It is not an error — the agent may simply
	// predate the field — but it is the difference between a typo that is
	// invisible and one an operator can see without reading the logs.
	planUnknown []string
	// lastReconcile and lastReconcileResult record the most recent ReconcileNow
	// pass. They are reported on the plan status so that a periodic reconcile is
	// visible without reading the logs: a timer nobody can observe is a timer
	// nobody trusts.
	lastReconcile       time.Time
	lastReconcileResult string
	// lastApply is the outcome of the most recent apply that was not a dry run.
	lastApply *adapter.ApplyReport
	// persistence
	stateDir string
	// lastSnapshot fingerprints the last snapshot actually written, so an idle
	// agent stops rewriting the same file twice a second.
	lastSnapshot string
	// plan mapping
	planComps []state.PlanComponent
	// cache budget
	artifactCacheLimit      int64
	artifactDownloadTimeout time.Duration
	dryRun                  bool
	// trust
	trustPool          *x509.CertPool
	trustPath          string
	insecureSkipVerify bool
	containerPolicy    ContainerPolicy
	// keepVersions is Options.KeepVersions. versionHistory lists, per recipe,
	// the versions successful applies ran, newest first; retained is what is
	// kept of each recipe besides its current version, as the API shows it.
	// Both under mu.
	keepVersions   int
	versionHistory map[string][]string
	retained       map[string][]store.RetainedVersion
	// selfUpdateRoot is empty unless this install replaces its own binary.
	selfUpdateRoot string
	// restartRequests carries a reason from whatever decided the process
	// should be restarted to main, which owns process lifetime. Buffered by
	// one: a second request while one is queued changes nothing.
	restartRequests chan string
	// clock decides what time certificate validity is judged against. A gateway
	// with no RTC boots at 1970 and would otherwise reject every valid
	// certificate as not yet valid.
	clock *clock.Source
	// recipes
	recipes *store.RecipeStore
	// datasets is the on-disk tree of refreshable data, and datasetSpecs /
	// datasetState are what the current plan asked for and what is actually
	// being served. Kept separate from components because a dataset outlives
	// any single apply: the component restarts, the data does not.
	datasets     *dataset.Store
	datasetSpecs map[string]dataset.Spec
	datasetBinds map[string]datasetBinding
	datasetState map[string]state.DatasetState
}

// New creates an Agent with the provided options.
func New(opts Options) *Agent {
	// Load .env (best-effort) before anything else so that subsequent code
	// can use variables (e.g., tokens for artifact downloads).
	config.LoadDotEnvDefault()

	// Set when the last plan has to be resumed, and started at the end.
	var resumeLastPlan func()

	// Create default context - can be overridden via SetContext
	ctx, cancel := context.WithCancel(context.Background())

	a := &Agent{
		opts:           opts,
		start:          time.Now(),
		comps:          store.NewMemoryStore(),
		recipes:        store.NewRecipeStore(filepath.Join("runtime", "recipes")),
		handles:        make(map[string]runner.Handle),
		runners:        make(map[string]runner.Runner),
		liveness:       make(map[string]livenessVerdict),
		cancels:        make(map[string]context.CancelFunc),
		supervised:     make(map[string]bool),
		applySkipStart: make(map[string]bool),
		applyUnchanged: make(map[string]bool),
		stateDir:       filepath.Join("runtime", "state"),
		ctx:            ctx,
		ctxCancel:      cancel,
	}
	a.datasets = dataset.NewStore(filepath.Join("runtime", "datasets"))
	a.datasetSpecs = map[string]dataset.Spec{}
	a.datasetBinds = map[string]datasetBinding{}
	a.datasetState = map[string]state.DatasetState{}
	a.clock = clock.New(opts.ClockPolicy, a.stateDir)
	if !a.clock.Trusted() {
		log.Printf("[agent] WARNING: the system clock reads %s, which is behind known-good time %s. "+
			"Certificate validity is being checked against the later of the two (source: %s). "+
			"A device with no RTC needs its clock set, or signatures will keep looking wrong.",
			time.Now().UTC().Format(time.RFC3339), a.clock.Now().Format(time.RFC3339), a.clock.Origin())
	}
	// Set artifact cache limit from env (bytes). Default: 2 GiB.
	a.artifactCacheLimit = 2 * 1024 * 1024 * 1024
	if v := os.Getenv("KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			a.artifactCacheLimit = n
		}
	}
	// Set artifact download timeout from env. Default: 30 minutes.
	// Supports duration strings like "5m", "30m", "1h".
	a.artifactDownloadTimeout = 30 * time.Minute
	if v := os.Getenv("KEYSTONE_ARTIFACT_DOWNLOAD_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			a.artifactDownloadTimeout = d
		}
	}
	// Best-effort load snapshot. Best-effort means the agent still starts, not
	// that it starts quietly: a device that comes up with no plan because its
	// state could not be read looks exactly like one that was never given a
	// plan, and the two need different fixing.
	snap, loadErr := state.Load(a.stateDir)
	switch {
	case loadErr == nil:
	case errors.Is(loadErr, os.ErrNotExist):
		// First boot, or state deliberately cleared. Nothing to say.
	case errors.Is(loadErr, state.ErrSnapshotFromNewerAgent):
		log.Printf("[agent] WARNING starting with NO state: %v. This happens when a newer agent ran here and was then rolled back. The plan in force, component adoption and dataset anti-replay marks are all gone; re-apply the plan to restore them", loadErr)
	default:
		log.Printf("[agent] WARNING starting with no state: the snapshot could not be read (%v)", loadErr)
	}
	if loadErr == nil {
		a.planPath = snap.Plan.Path
		a.planStatus = snap.Plan.Status
		a.planErr = snap.Plan.Error
		a.planComps = snap.PlanComponents
		a.versionHistory = snap.VersionHistory
		for _, ds := range snap.Datasets {
			a.datasetState[ds.Name] = ds
		}

		resume := a.planPath != "" && shouldResumeLastPlan(a.planStatus)
		a.resumesPlan = resume

		// Variant B recovery: when the previous agent run did not exit via
		// Close() (SIGKILL, segfault, OOM kill), its child processes are
		// reparented to PID 1 and continue running, but the new agent has
		// no runner handles for them. Reap any orphans recorded in the
		// snapshot before reconcile reads the in-memory state, then reset
		// the persisted "running" state so the resume re-applies from
		// scratch (the snapshot's component states are informational
		// post-crash, not authoritative).
		if resume {
			// Processes that outlived the previous agent are offered for
			// adoption rather than killed. Restarting the agent should not
			// restart what it supervises: without this, every agent update is
			// an outage for every component, and even a plain `systemctl
			// restart keystone` bounces the whole device.
			//
			// Whatever is not adopted on the next apply is still reaped, by
			// the same function, a moment later. Adoption is an optimisation
			// and never a precondition.
			a.adoptable = adoptableComponents(snap.Components)
			a.survivorIDs = survivorIdentities(snap)
			for name, pid := range a.adoptable {
				if !a.stillOurs(name, pid) {
					log.Printf("[agent] component %s: pid %d is no longer the process the previous run started (the host rebooted, or it died and the number was reused); leaving it alone", name, pid)
					delete(a.adoptable, name)
				}
			}
			if len(a.adoptable) > 0 {
				log.Printf("[agent] %d component process(es) survived the previous run and will be adopted if the plan still wants them unchanged", len(a.adoptable))
			}
		}
		for _, ci := range snap.Components {
			if resume {
				ci.State = "stopped"
				ci.PID = 0
			}
			a.comps.Upsert(ci)
		}

		if resume {
			if strings.EqualFold(strings.TrimSpace(a.planStatus), "applying") {
				log.Printf("[agent] previous apply was interrupted (status=applying); recovering by re-applying from scratch")
			}
			resumeLastPlan = func() {
				log.Printf("[agent] resuming last plan: %s", a.planPath)
				if err := a.applyPlanAs(a.planPath, false, applyByResume); err != nil {
					log.Printf("[agent] resume failed: %v", err)
				}
				// Anything still on offer was not claimed by the plan: it is a
				// component the plan no longer wants, or wants differently.
				// Leaving it alive would mean a process running that nothing
				// supervises and nothing reports.
				a.reapSurvivors()
			}
		}
	}
	a.selfUpdateRoot = opts.SelfUpdateRoot
	a.restartRequests = make(chan string, 1)
	a.insecureSkipVerify = opts.InsecureSkipVerify
	a.containerPolicy = opts.ContainerPolicy
	if opts.KeepVersions > 0 {
		a.keepVersions = opts.KeepVersions
	}
	if a.containerPolicy == "" {
		a.containerPolicy = ContainerPolicyPermissive
	}
	if a.insecureSkipVerify {
		log.Printf("[agent] WARNING: artifact integrity verification is DISABLED (--insecure-skip-verify); downloaded artifacts are NOT authenticated. Do not use in production.")
	}
	// Load trust bundle if provided via env KEYSTONE_TRUST_BUNDLE
	if tb := os.Getenv("KEYSTONE_TRUST_BUNDLE"); tb != "" {
		if pool, err := security.LoadTrustBundle(tb); err == nil {
			// cache in context or in agent; store path and pool for use during apply
			a.trustPool = pool
			a.trustPath = tb
		} else {
			log.Printf("[agent] failed to load trust bundle: %v", err)
		}
	}
	a.startStatePoller()
	a.startDatasetRefresher()
	// Last, once the agent is whole. The resume verifies recipe signatures
	// against the trust pool and honours --insecure-skip-verify, both set
	// above; started where it is decided, it raced them, and a resume that
	// lost found no trust bundle and left the device running nothing.
	if resumeLastPlan != nil {
		a.resuming.Add(1)
		go func() {
			defer a.resuming.Done()
			resumeLastPlan()
			resumeEnded()
		}()
	}
	return a
}

// startStatePoller runs the single loop that keeps the component store, the
// state metrics and the persisted snapshot in step with the handles the agent
// actually holds.
//
// It is started once, from New. Starting one per apply leaked a goroutine per
// apply, each iterating the component list of a plan that may no longer be the
// current one.
func (a *Agent) startStatePoller() {
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for range t.C {
			if a.closed.Load() {
				return
			}
			a.refreshComponentStates()
			a.persistSnapshot()
			// Cheap: only writes when the mark has moved on by 15 minutes.
			a.clock.Tick()
			metrics.SetClockTrusted(a.clock.Trusted())
			a.publishDatasetMetrics()
		}
	}()
}

// refreshComponentStates reconciles the reported state of every known component
// with the agent's own bookkeeping, and republishes the state metrics.
//
// A component counts as running only if the agent holds a handle for it *and*
// the process behind that handle is alive. The handle alone is not enough: a
// stop path that signals the process without deregistering its handle (a failed
// apply unwinding a layer, for instance) would otherwise keep the component
// reported running with a dead PID.
func (a *Agent) refreshComponentStates() {
	for _, ci := range a.comps.List() {
		a.mu.RLock()
		_, hasHandle := a.handles[ci.Name]
		a.mu.RUnlock()

		running := hasHandle
		if hasHandle && ci.PID > 0 && !sysrt.IsProcessRunning(ci.PID) {
			running = false
		}
		// A container has no host PID to probe. Ask its runtime, and act only
		// on a definite answer: when it cannot say, keep what we had.
		if hasHandle && ci.PID == 0 {
			if alive, known := a.containerAlive(ci.Name, false); known && !alive {
				running = false
			}
		}

		// Keep "failed" state if it was set by a terminal exit.
		st := ci.State
		if st != "failed" {
			st = "stopped"
			if running {
				st = "running"
			}
			ci.State = st
			// Never keep advertising a PID with nothing behind it: it may
			// already have been recycled by an unrelated process.
			if ci.PID > 0 && !running {
				ci.PID = 0
				ci.LastHealth = "unknown"
			}
			a.comps.Replace(ci)
		}

		metrics.ObserveComponentState(ci.Name, st)
		metrics.ObserveComponentStateWithHealth(ci.Name, st, ci.LastHealth)
	}
}

// Close releases agent resources and signals all operations to stop.
// supervisedCount reports how many components have a live supervision loop.
func (a *Agent) supervisedCount() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.supervised)
}

// SetUpdateConfirmation attaches the self-update confirmation for this run.
//
// It is set from main rather than built here because whether a report is
// required depends on which adapters were configured, and the agent does not
// know: an install with only a loopback HTTP adapter has nobody to be mute to,
// while one reachable solely over MQTT must prove it can still be reached
// before an update counts as good.
func (a *Agent) SetUpdateConfirmation(c *selfupdate.Confirmation) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.updateConfirmation = c
}

// MarkUpdateReported records that a remote control plane heard from this
// device. Adapters call it after publishing; it is a no-op when this install
// does not update itself.
func (a *Agent) MarkUpdateReported() {
	a.mu.RLock()
	c := a.updateConfirmation
	a.mu.RUnlock()
	c.MarkReported()
}

// markUpdateConverged records that the plan is applied and its components are
// healthy — half of what a pending version needs to prove.
func (a *Agent) markUpdateConverged() {
	a.mu.RLock()
	c := a.updateConfirmation
	a.mu.RUnlock()
	c.MarkConverged()
}

// ResumesPlan reports whether this run re-applies a saved plan at startup.
// When it does not — no plan, or one an operator stopped — there is nothing to
// converge, and a version on trial must not wait for a convergence that will
// never be marked.
func (a *Agent) ResumesPlan() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.resumesPlan
}

// UpdateStatus renders the self-update state for telemetry, so an operator can
// see a device sitting in a trial that never completes.
func (a *Agent) UpdateStatus() string {
	a.mu.RLock()
	c := a.updateConfirmation
	a.mu.RUnlock()
	return c.Status()
}

// Close shuts the agent down and stops everything it supervises.
//
// This is the right behaviour when the agent is going away: leaving components
// running with nobody watching them is how a device ends up with processes no
// tool knows about.
func (a *Agent) Close() error { return a.close(true) }

// CloseForRestart shuts the agent down and DELIBERATELY leaves its components
// running, for the case where the agent is coming straight back.
//
// This is what makes a self-update free of an outage. Close() stops components
// through their shutdown hooks, so an agent that exits that way leaves nothing
// to re-adopt: the replacement starts everything from scratch, and updating the
// agent costs a restart of every component it supervises — which is precisely
// what re-adoption was built to avoid, and what it silently failed to avoid
// until a field test measured it.
//
// Only used where the agent knows it will be started again. A shutdown that
// might be final goes through Close().
func (a *Agent) CloseForRestart() error { return a.close(false) }

func (a *Agent) close(stopComponents bool) error {
	if a.closed.Swap(true) {
		return nil
	}
	// Stop managed components first (graceful) so lifecycle shutdown hooks run.
	// Do not mark the plan as "stopped" here: on next boot we want to resume
	// the last applied plan automatically.
	if stopComponents {
		if err := a.stopPlanInternal(false); err != nil {
			log.Printf("[agent] warning: stop plan during close failed: %v", err)
		}
	} else {
		log.Printf("[agent] leaving %d supervised component(s) running for the next start to adopt", a.supervisedCount())
	}
	// Record how far time has got before we lose the chance: this mark is what
	// stops the clock going backwards across a restart.
	if a.clock != nil {
		if err := a.clock.Persist(); err != nil {
			log.Printf("[agent] warning: could not persist the clock mark: %v", err)
		}
	}
	// Cancel the agent context to signal all operations to stop
	if a.ctxCancel != nil {
		a.ctxCancel()
	}
	// The cancelled context ends a resume still applying; wait for it, so the
	// snapshot below is the last thing this agent writes. Downloads and hooks
	// end with the context; the bound is for the steps that do not follow it,
	// such as unpacking a large archive, so a shutdown never hangs.
	resumed := make(chan struct{})
	go func() { a.resuming.Wait(); close(resumed) }()
	select {
	case <-resumed:
	case <-time.After(resumeCloseWait):
		log.Printf("[agent] warning: the plan resume is still running after %s; closing without it", resumeCloseWait)
	}
	log.Println("[agent] agent closed")
	a.persistSnapshot()
	return nil
}

// Context returns the agent's context for use in long-running operations.
// This context is cancelled when Close() is called.
func (a *Agent) Context() context.Context {
	if a.ctx == nil {
		return context.Background()
	}
	return a.ctx
}

// StartDemo boots an internal 3-component demo using the supervisor.
func (a *Agent) StartDemo() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	log.Println("[agent] starting demo stack (db -> cache -> api)")
	db := supervisor.NewComponent(
		"db", nil,
		supervisor.MockInstall("db", 200*time.Millisecond),
		supervisor.MockStart("db", 500*time.Millisecond),
		supervisor.MockStop("db", 150*time.Millisecond),
	)
	cache := supervisor.NewComponent(
		"cache", []string{"db"},
		supervisor.MockInstall("cache", 200*time.Millisecond),
		supervisor.MockStart("cache", 600*time.Millisecond),
		supervisor.MockStop("cache", 150*time.Millisecond),
	)
	api := supervisor.NewComponent(
		"api", []string{"db", "cache"},
		supervisor.MockInstall("api", 200*time.Millisecond),
		supervisor.MockStart("api", 700*time.Millisecond),
		supervisor.MockStop("api", 150*time.Millisecond),
	)

	// Track in store + metrics
	for _, c := range []*supervisor.Component{db, cache, api} {
		a.comps.Upsert(store.ComponentInfo{Name: c.Name, State: string(c.State())})
	}

	go func() {
		// Update store and metrics as state changes (polling for MVP)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if a.closed.Load() {
				return
			}
			for _, name := range []string{"db", "cache", "api"} {
				// read state from supervisor component references
				var c *supervisor.Component
				switch name {
				case "db":
					c = db
				case "cache":
					c = cache
				case "api":
					c = api
				}
				st := string(c.State())
				a.comps.Upsert(store.ComponentInfo{Name: name, State: st})
				metrics.ObserveComponentState(name, st)
			}
		}
	}()

	if err := supervisor.StartStack(a.Context(), []*supervisor.Component{db, cache, api}); err != nil {
		return fmt.Errorf("demo stack error: %w", err)
	}
	return nil
}

// applyPlan loads a deployment plan and runs its components using ProcessRunner.
func (a *Agent) applyPlan(planPath string) error {
	p, err := deploy.Load(planPath)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.planPath = planPath
	a.planStatus = "applying"
	a.planErr = ""
	a.mu.Unlock()
	// Prepare supervisor components based on recipes
	comps := make([]*supervisor.Component, 0, len(p.Components))
	planMap := make([]state.PlanComponent, 0, len(p.Components))
	// First pass: load all recipes and build name mapping recipeMeta -> compName
	type loaded struct {
		item   deploy.Component
		rec    *recipe.Recipe
		digest string
		id     string
	}
	var loadedList []loaded
	metaToComp := map[string]string{}
	compRecipes := map[string]*recipe.Recipe{}
	for _, it := range p.Components {
		r, resolvedPath, digest, err := a.resolveRecipeRef(it.RecipePath)
		if err != nil {
			return fmt.Errorf("failed to load recipe for %s (path: %s): %w", it.Name, it.RecipePath, err)
		}
		// Mirror plan-driven recipes into the local recipe store so that
		// GET /v1/recipes reflects what is actually supervised. Errors are
		// non-fatal: a failed store write must not block the install.
		a.mirrorRecipeToStore(it.Name, r.Metadata.Name, r.Metadata.Version, resolvedPath)
		loadedList = append(loadedList, loaded{
			item:   it,
			rec:    r,
			digest: digest,
			id:     recipeIdentity(r),
		})
		metaToComp[r.Metadata.Name] = it.Name
		compRecipes[it.Name] = r
	}
	// Second pass: compute deps among plan components using recipe dependencies
	for _, l := range loadedList {
		// compute dep component names and per-edge type
		var depNames []string
		var depTypes map[string]string
		for _, d := range l.rec.Dependencies {
			if err := validateDepType(d.Type); err != nil {
				return fmt.Errorf("component %s dependency %q: %w", l.item.Name, d.Name, err)
			}
			depType := normalizeDepType(d.Type)
			compName, ok := metaToComp[d.Name]
			if !ok {
				if isPresenceMandatory(d.Type) {
					return fmt.Errorf("component %s has mandatory (%s) dependency %q not present in plan", l.item.Name, depType, d.Name)
				}
				log.Printf("[agent] component=%s msg=optional (%s) dependency %q not present in plan (ignored)", l.item.Name, depType, d.Name)
				continue
			}
			depRec := compRecipes[compName]
			satisfied, derr := dependencyVersionSatisfied(d.Version, depRec.Metadata.Version)
			if derr != nil {
				return fmt.Errorf("component %s dependency %q has invalid version constraint %q: %w", l.item.Name, d.Name, d.Version, derr)
			}
			if !satisfied {
				if isPresenceMandatory(d.Type) {
					return fmt.Errorf("component %s mandatory (%s) dependency %q constraint %q not satisfied by %s", l.item.Name, depType, d.Name, d.Version, depRec.Metadata.Version)
				}
				log.Printf("[agent] component=%s msg=optional (%s) dependency %q constraint %q not satisfied by %s (ignored)", l.item.Name, depType, d.Name, d.Version, depRec.Metadata.Version)
				continue
			}
			depNames = append(depNames, compName)
			if depTypes == nil {
				depTypes = make(map[string]string)
			}
			depTypes[compName] = depType
		}
		planMap = append(planMap, state.PlanComponent{
			Name:          l.item.Name,
			RecipePath:    l.item.RecipePath,
			RecipeMeta:    l.rec.Metadata.Name,
			RecipeVersion: l.rec.Metadata.Version,
			RecipeID:      l.id,
			RecipeDigest:  l.digest,
			Deps:          depNames,
			DepTypes:      depTypes,
		})
	}
	// Build supervisor components now using computed deps
	// readiness channels per component (closed when process/container actually starts)
	compReady := make(map[string]chan struct{})
	compStartErr := make(map[string]chan error)
	for _, l := range loadedList {
		// find deps for this comp
		var depNames []string
		for _, pc := range planMap {
			if pc.Name == l.item.Name {
				depNames = pc.Deps
				break
			}
		}
		r := l.rec
		it := l.item
		// Reconcile proposed keeping this component's running instance. It
		// decided from cached state, so the component confirms it against real
		// liveness when its lifecycle begins (AdoptFn below).
		a.mu.RLock()
		reuseCandidate := a.applySkipStart[it.Name]
		a.mu.RUnlock()
		var startedOnce sync.Once
		healthBasedReady := false
		var readySignaled atomic.Bool
		signalReady := func() {
			startedOnce.Do(func() {
				readySignaled.Store(true)
				if ch, ok := compReady[it.Name]; ok && ch != nil {
					close(ch)
				}
			})
		}
		signalStartErr := func(err error) {
			if err == nil || readySignaled.Load() {
				return
			}
			if ch, ok := compStartErr[it.Name]; ok && ch != nil {
				select {
				case ch <- err:
				default:
				}
			}
		}
		// Prepare workspace per component version
		workDir := fmt.Sprintf("runtime/components/%s/%s", r.Metadata.Name, r.Metadata.Version)
		artDir := fmt.Sprintf("runtime/artifacts/%s/%s", r.Metadata.Name, r.Metadata.Version)
		installFn := func(ctx context.Context) error {
			identity := workDirIdentity(r)
			if err := resetStaleWorkDir(workDir, identity); err != nil {
				return err
			}
			// Download and verify artifacts
			for _, adef := range r.Artifacts {
				if err := a.ensureAndVerifyArtifact(ctx, artDir, workDir, adef); err != nil {
					return err
				}
			}
			// If not unpacked, ensure working dir exists
			if _, err := os.Stat(workDir); os.IsNotExist(err) {
				if err := os.MkdirAll(workDir, 0o755); err != nil {
					return err
				}
			}
			recordWorkDir(workDir, identity)
			// Datasets before the start hook — and before the install script,
			// which may well want to ingest them, so it gets the same
			// KEYSTONE_DATASET_* variables as the process. A discovery product must not
			// come up with no OUI list and start reporting unknown vendors.
			if err := a.installDatasets(ctx, it.Name, r, workDir); err != nil {
				return err
			}
			// Run the install script once per working directory and script.
			if script := r.Lifecycle.Install.Script; script != "" && installNeeded(workDir, script) {
				out, err := runShellWithOutput(ctx, workDir, script, append(a.datasetEnv(r), a.identityEnv(r)...)...)
				if err != nil {
					// include trimmed output for diagnostics
					return fmt.Errorf("install script failed: %v\n--- output ---\n%s", err, out)
				}
				markInstalled(workDir, script)
			}
			return nil
		}
		startFn := func(ctx context.Context) error {
			// Create the appropriate runner
			compRunner, runnerCleanup, err := a.createRunner(r)
			if err != nil {
				return fmt.Errorf("failed to create runner: %w", err)
			}

			// Store runner so stop paths use the same runtime implementation.
			if compRunner != nil {
				a.mu.Lock()
				a.runners[it.Name] = compRunner
				a.mu.Unlock()
			}

			// Health config
			hc := buildHealthConfig(r)
			if hc.Configured() {
				healthBasedReady = true
			}

			// Restart policy
			rp := runner.RestartPolicy(r.Lifecycle.Run.RestartPolicy)
			if rp == "" {
				rp = runner.RestartAlways
			}

			// Determine run type and validate
			runType := r.Lifecycle.Run.Type
			if err := validateRunSecurity(r); err != nil {
				return fmt.Errorf("component %s: %w", it.Name, err)
			}
			if err := validateRunShape(r); err != nil {
				return fmt.Errorf("component %s: %w", it.Name, err)
			}
			if err := a.checkDeviceIdentity(r); err != nil {
				return fmt.Errorf("component %s: %w", it.Name, err)
			}
			if err := a.checkContainerPolicy(it.Name, r, false); err != nil {
				return err
			}
			warnOnMobileImageTag(it.Name, r)
			if runType == "" || runType == "process" {
				// Validate command availability for processes
				cmdPath := r.Lifecycle.Run.Exec.Command
				if cmdPath == "" {
					return fmt.Errorf("empty run.exec.command")
				}
				if strings.HasPrefix(cmdPath, "./") {
					abs := filepath.Join(workDir, strings.TrimPrefix(cmdPath, "./"))
					if st, err := os.Stat(abs); err != nil || st.IsDir() {
						return fmt.Errorf("run command not found: %s", abs)
					}
				}
			} else if runType == "container" {
				// Validate image for containers
				if r.Lifecycle.Run.Container.Image == "" {
					return fmt.Errorf("empty container.image")
				}
			}

			// Build options
			opts := buildRunnerOptions(it.Name, r, workDir, append(a.datasetEnv(r), a.identityEnv(r)...))
			opts.AdoptPID = a.takeAdoptable(it.Name)
			if opts.AdoptPID == 0 {
				a.reapUnclaimed(it.Name)
			}
			if runType == "" || runType == "process" {
				log.Printf("[agent] component=%s type=process cwd=%s cmd=%s args=%v msg=starting component", it.Name, workDir, opts.Command, opts.Args)
			} else {
				log.Printf("[agent] component=%s type=container image=%s msg=starting component", it.Name, opts.Image)
			}

			// Cleanup orphaned process if any (only for process type)
			if runType == "" || runType == "process" {
				if ci, ok := a.comps.Get(it.Name); ok && ci.PID > 0 {
					if sysrt.IsProcessRunning(ci.PID) {
						log.Printf("[agent] component=%s pid=%d msg=found orphaned process, stopping it", it.Name, ci.PID)
						_ = runner.NewProcessRunner().StopPIDs([]int{ci.PID}, 5*time.Second)
					}
				}
			}

			// Max retries (default 5 if Always, 0 otherwise for safety but Always is default)
			maxRetries := r.Lifecycle.Run.MaxRetries
			if maxRetries <= 0 && (rp == runner.RestartAlways || rp == runner.RestartOnFailure) {
				maxRetries = 5
			}

			// Run managed in background and capture first start handle for metrics/stop
			go func() {
				// component-specific context for stop
				ctx2, cancel := context.WithCancel(ctx)
				a.mu.Lock()
				a.cancels[it.Name] = cancel
				a.supervised[it.Name] = true
				a.mu.Unlock()
				// Once RunManaged returns, this component has no health loop
				// and no restart policy attached any more.
				defer a.clearSupervised(it.Name)

				_ = compRunner.RunManaged(ctx2, it.Name, opts, hc, rp, maxRetries,
					func(h runner.Handle) {
						a.mu.Lock()
						// If already present, count as restart; else first start
						if _, ok := a.handles[it.Name]; ok {
							if ci, ok2 := a.comps.Get(it.Name); ok2 {
								ci.Restarts++
								a.comps.Upsert(ci)
							}
							metrics.IncRestarts(it.Name)
						}
						a.handles[it.Name] = h
						ci, ok2 := a.comps.Get(it.Name)
						if ok2 {
							// Record it running here, rather than waiting for
							// refreshComponentStates to notice on its next 500ms
							// pass. That gap was long enough for a reconcile
							// arriving right after an apply to judge every
							// component un-reusable and restart the whole stack.
							ci.State = "running"
							// Extract PID for process handles
							if ph, ok := h.(*runner.ProcessHandle); ok {
								ci.PID = ph.PID()
								// An adoption is not a start: saying "started"
								// here made a kept process read like a restart.
								what := "process started"
								if ph.Adopted() {
									what = "process adopted, not restarted"
								}
								log.Printf("[agent] component=%s pid=%d restarts=%d msg=%s", it.Name, ci.PID, ci.Restarts, what)
							} else {
								what := "container started"
								if ch, ok := h.(*runner.ContainerHandle); ok && ch.Adopted() {
									what = "container adopted, not restarted"
								}
								log.Printf("[agent] component=%s container_id=%s restarts=%d msg=%s", it.Name, h.ID(), ci.Restarts, what)
							}
							a.comps.Upsert(ci)
						}
						a.mu.Unlock()
						if !healthBasedReady {
							signalReady()
						}
						// Sample metrics for processes
						if ph, ok := h.(*runner.ProcessHandle); ok {
							go metrics.SampleProcessMetrics(ctx2, it.Name, ph.PID())
						}
					},
					func(ok bool) {
						// last health status update
						a.recordProbe(it.Name, ok)
						a.mu.Lock()
						ci, ok2 := a.comps.Get(it.Name)
						if ok2 {
							if ok {
								ci.LastHealth = "healthy"
							} else {
								ci.LastHealth = "unhealthy"
							}
							a.comps.Upsert(ci)
						}
						a.mu.Unlock()
						metrics.SetHealthy(it.Name, ok)
						if healthBasedReady && ok {
							signalReady()
						}
					},
					func(err error) {
						// An exit the runner will not retry is a startup
						// failure too when readiness was never reached, even
						// if the exit code was 0. signalStartErr is a no-op
						// once the component signalled ready.
						startErr := err
						if startErr == nil {
							startErr = fmt.Errorf("process exited cleanly before becoming ready")
						}
						signalStartErr(startErr)
						a.handleComponentExit(it.Name, err, runnerCleanup)
					},
				)
			}()
			return nil
		}
		stopFn := func(ctx context.Context) error {
			// StartStack calls this when a layer fails, to unwind what it
			// started. Delegate to the one teardown path that also drops the
			// handle, the runner and the supervision marker, and records the
			// state: stopping the process alone would leave a dead handle
			// behind, which still reads as "running" to the API and to the
			// next reconcile.
			a.stopComponent(it.Name)
			return nil
		}
		// Create component with readiness channel and register it
		readyCh := make(chan struct{})
		startErrCh := make(chan error, 1)
		c := supervisor.NewComponent(it.Name, depNames, installFn, startFn, stopFn)
		if reuseCandidate {
			requireHealth := reuseRequiresHealth(r)
			c.AdoptFn = func(context.Context) bool {
				// Asked as late as it can be: when this component's layer
				// starts. If it died or lost its supervision loop since
				// reconcile looked, adopting it would advertise it as running
				// with nobody watching it.
				if a.componentIsReusable(it.Name, requireHealth) {
					log.Printf("[agent] component=%s msg=reusing existing running instance (no restart)", it.Name)
					return true
				}
				log.Printf("[agent] component=%s msg=reuse revoked, starting a fresh instance", it.Name)
				// Tear down whatever is left of the previous instance (managed
				// loop, handle, surviving process) before starting a new one:
				// otherwise the old loop treats the takeover as a failure and
				// both loops end up restarting the same component against each
				// other.
				a.stopComponent(it.Name)
				return false
			}
		}
		c.ReadyCh = readyCh
		c.ReadyErrCh = startErrCh
		c.ReadyTimeout = computeReadyTimeout(r)
		comps = append(comps, c)
		compReady[it.Name] = readyCh
		compStartErr[it.Name] = startErrCh
	}
	// If dry-run, set status and return after printing order
	if a.dryRun {
		a.mu.Lock()
		a.planComps = planMap
		a.planStatus = "dry-run"
		a.planErr = ""
		a.mu.Unlock()
		a.persistSnapshot()
		// Log order
		edges := map[string][]string{}
		indeg := map[string]int{}
		for _, pc := range planMap {
			for _, d := range pc.Deps {
				edges[d] = append(edges[d], pc.Name)
				indeg[pc.Name]++
			}
			if _, ok := indeg[pc.Name]; !ok {
				indeg[pc.Name] = 0
			}
		}
		order := topoOrder(edges, indeg)
		log.Printf("[agent] order=%v msg=dry-run plan order", order)
		return nil
	}

	compByName := make(map[string]*supervisor.Component, len(comps))
	for _, c := range comps {
		compByName[c.Name] = c
	}
	// Update store initially with recipe/version metadata for API visibility.
	for _, l := range loadedList {
		ci := store.ComponentInfo{
			Name:    l.item.Name,
			State:   string(supervisor.StateNone),
			Recipe:  l.item.RecipePath,
			Version: l.rec.Metadata.Version,
		}
		if comp := compByName[l.item.Name]; comp != nil && comp.AdoptFn != nil {
			// Proposed for reuse: an empty state tells Upsert to preserve the
			// running state instead of reporting the component back to "none"
			// while its layer waits. If reuse is revoked, the teardown records
			// the real state.
			ci.State = ""
		}
		a.comps.Upsert(ci)
	}
	versions := make(map[string]string, len(loadedList))
	for _, l := range loadedList {
		versions[l.item.Name] = l.rec.Metadata.Version
	}
	metrics.SetComponentVersions(versions)
	err = supervisor.StartStack(a.Context(), comps)
	if err == nil {
		// Ready is the first healthy probe. A recipe with stable_for asks for
		// more before the apply is a success, and failing it here is what lets
		// the caller roll back a build that comes up and then breaks. Reused
		// components are not watched: this apply did not start them.
		var watches []stableWatch
		for _, l := range loadedList {
			if compByName[l.item.Name].Adopted() {
				continue
			}
			if w, ok := newStableWatch(l.item.Name, l.rec); ok {
				watches = append(watches, w)
			}
		}
		err = a.observeStable(a.Context(), watches)
	}
	a.mu.Lock()
	if err != nil {
		a.planStatus = "failed"
		a.planErr = err.Error()
	} else {
		a.planStatus = "running"
		a.planErr = ""
	}
	a.mu.Unlock()
	a.persistSnapshot()
	// Collect the cache only after an apply that worked. A failed one is
	// followed by a rollback to the plan that was in force, and collecting for
	// the failed plan would delete exactly the artifacts that rollback is about
	// to restore: it would have to download them again, and without network or
	// with an expired URL it fails. The failed plan's own downloads go with the
	// next successful apply, the rollback's included.
	if err == nil {
		running := make(map[string]*recipe.Recipe, len(loadedList))
		for _, l := range loadedList {
			running[l.item.Name] = l.rec
		}
		a.collectAfterApply(running)
	}
	// Save plan mapping
	a.mu.Lock()
	a.planComps = planMap
	a.mu.Unlock()
	a.persistSnapshot()
	return err
}

// Clock is the agent's source of time for anything judged against
// certificate validity.
func (a *Agent) Clock() *clock.Source { return a.clock }

// verificationTime is the time certificate validity is judged against: the
// later of the system clock and the agent's own evidence that time has already
// passed. Under the strict clock policy it returns an error instead, refusing
// to verify anything while the clock is behind that evidence.
func (a *Agent) verificationTime() (time.Time, error) {
	if a.clock == nil {
		// Only reachable from tests that build an Agent literal. The zero time
		// tells x509 to use the system clock, which is the old behaviour.
		return time.Time{}, nil
	}
	at, err := a.clock.VerificationTime()
	if err != nil {
		// Retrying is right here: the clock fixes itself the moment NTP runs.
		return time.Time{}, fmt.Errorf("%w: %v", adapter.ErrNotReady, err)
	}
	return at, nil
}

// verifyRecipeFileSignature enforces that a recipe loaded from a filesystem
// path carries a valid detached signature before any of its lifecycle hooks
// (install/run/shutdown scripts — arbitrary shell) can run. The signature is a
// sibling "<recipe>.sig" verified against a cert ("<recipe>.crt" or
// KEYSTONE_LEAF_CERT) chaining to the trust bundle.
//
// Recipes resolved from the recipe store are intentionally NOT passed here:
// they entered through the authenticated HTTP API, which is the trust boundary
// for uploaded recipes. With insecureSkipVerify (dev/demo) the check is skipped.
func (a *Agent) verifyRecipeFileSignature(recipePath string) error {
	if a.insecureSkipVerify {
		return nil
	}
	if a.trustPool == nil {
		return fmt.Errorf("recipe %q rejected: signature required but no trust bundle configured; set KEYSTONE_TRUST_BUNDLE (or --insecure-skip-verify for dev)", recipePath)
	}
	sigPath := recipePath + ".sig"
	if _, err := os.Stat(sigPath); err != nil {
		return fmt.Errorf("recipe %q rejected: missing detached signature %q (or --insecure-skip-verify for dev)", recipePath, filepath.Base(sigPath))
	}
	certPath := recipePath + ".crt"
	if _, err := os.Stat(certPath); err != nil {
		certPath = os.Getenv("KEYSTONE_LEAF_CERT")
	}
	if certPath == "" {
		return fmt.Errorf("recipe %q rejected: no certificate for signature verification (set KEYSTONE_LEAF_CERT or provide %s.crt)", recipePath, filepath.Base(recipePath))
	}
	now, err := a.verificationTime()
	if err != nil {
		return fmt.Errorf("recipe %q rejected: %w", recipePath, err)
	}
	if err := security.VerifyDetachedAt(recipePath, sigPath, certPath, a.trustPool, now); err != nil {
		// The caller's fault, not the device's: a signature that does not
		// validate will not start validating on a retry.
		return fmt.Errorf("%w: recipe signature verify failed for %s: %v", adapter.ErrInvalidInput, filepath.Base(recipePath), err)
	}
	return nil
}

// ensureAndVerifyArtifact downloads an artifact, enforces the integrity policy,
// verifies its detached signature, and unpacks or stages it into workDir. It is
// the single verification path shared by plan apply and component restart.
//
// Policy (fail-closed): unless insecureSkipVerify is set, the artifact MUST
// carry a non-empty sha256 AND a sig_uri, and a trust bundle MUST be configured;
// any of these missing is a hard error. With insecureSkipVerify (dev/demo) the
// requirements are dropped, but a signature is still verified when one and a
// trust pool happen to be present.
func (a *Agent) ensureAndVerifyArtifact(ctx context.Context, artDir, workDir string, adef recipe.Artifact) error {
	httpOpts := artifact.HTTPOptions{Headers: adef.Headers, GithubToken: adef.GithubToken}

	if !a.insecureSkipVerify {
		if strings.TrimSpace(adef.SHA256) == "" {
			return fmt.Errorf("%w: artifact %q rejected: sha256 is required (use --insecure-skip-verify for dev)", adapter.ErrInvalidInput, adef.URI)
		}
		if adef.SigURI == "" {
			return fmt.Errorf("%w: artifact %q rejected: sig_uri is required (use --insecure-skip-verify for dev)", adapter.ErrInvalidInput, adef.URI)
		}
		if a.trustPool == nil {
			return fmt.Errorf("artifact %q rejected: no trust bundle configured; set KEYSTONE_TRUST_BUNDLE (or --insecure-skip-verify for dev)", adef.URI)
		}
	}

	if a.tryDeltaArtifact(ctx, artDir, workDir, adef) {
		return nil
	}
	if reuseInstalledArtifact(artDir, workDir, adef) {
		return nil
	}

	var path string
	var err error
	if adef.Unpack {
		path, _, err = artifact.Ensure(ctx, artDir, adef.URI, adef.SHA256, a.artifactDownloadTimeout, httpOpts)
	} else {
		path, err = ensureStagedArtifact(ctx, artDir, adef.URI, adef.SHA256, a.artifactDownloadTimeout, httpOpts)
	}
	if err != nil {
		return err
	}

	// Verify the detached signature whenever one is available. In secure mode
	// the policy above guarantees this block runs.
	if adef.SigURI != "" && a.trustPool != nil {
		sigPath, _, err := artifact.Ensure(ctx, artDir, adef.SigURI, "", a.artifactDownloadTimeout, httpOpts)
		if err != nil {
			return fmt.Errorf("sig download: %w", err)
		}
		certPath := os.Getenv("KEYSTONE_LEAF_CERT")
		if adef.CertURI != "" {
			cp, _, err := artifact.Ensure(ctx, artDir, adef.CertURI, "", a.artifactDownloadTimeout, httpOpts)
			if err != nil {
				return fmt.Errorf("cert download: %w", err)
			}
			certPath = cp
		}
		if certPath == "" {
			return fmt.Errorf("no certificate specified for signature verification")
		}
		now, err := a.verificationTime()
		if err != nil {
			return fmt.Errorf("artifact %q rejected: %w", adef.URI, err)
		}
		if err := security.VerifyDetachedAt(path, sigPath, certPath, a.trustPool, now); err != nil {
			return fmt.Errorf("%w: signature verify failed for %s: %v", adapter.ErrInvalidInput, filepath.Base(path), err)
		}
	}

	if adef.Unpack {
		marker := filepath.Join(workDir, ".unpacked-"+filepath.Base(path))
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			if err := artifact.Unpack(path, workDir); err != nil {
				return err
			}
			_ = os.MkdirAll(filepath.Dir(marker), 0o755)
			_ = os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o644)
		}
		return nil
	}
	return stageArtifactToWorkDir(path, workDir)
}

// tryDeltaArtifact attempts to reconstruct an artifact by patching a version
// already on this device, and reports whether it succeeded. False means
// "carry on with the normal download" — it is never a failure the caller
// should propagate, because every reason to give up here is a reason the whole
// artifact is fetched instead.
//
// What verifies the result: the sha256 the recipe declares for the patched
// archive. That digest is trustworthy because the recipe itself is
// signature-verified against the trust bundle before any of it is acted on
// (see verifyRecipeFileSignature), so no second signature has to be published
// and no new signing machinery is involved.
//
// The distinction worth being explicit about: on the full-download path the
// artifact's own detached signature proves the *publisher* signed those bytes.
// On this path the attestation comes from whoever signed the recipe. Where the
// same trust bundle covers both, the assurance is equivalent. Where a
// deployment deliberately relies on a separate artifact-publisher key, opting
// an artifact into deltas moves that trust — which is why it is opt-in, per
// artifact, and off unless a recipe asks for it.
func (a *Agent) tryDeltaArtifact(ctx context.Context, artDir, workDir string, adef recipe.Artifact) bool {
	if adef.Delta == nil {
		return false
	}
	// The patch reconstructs an uncompressed tar, so there has to be
	// something to unpack. A single-file artifact staged verbatim is not
	// covered yet; when it is, findDeltaBase will have to look in each
	// version's .staged/ as well, where such an artifact is cached.
	if !adef.Unpack {
		log.Printf("[artifact] delta skipped for %s: only unpacked archives are supported", adef.URI)
		return false
	}

	cfg := artifact.DefaultDownloadConfig()
	cfg.HTTPOptions = artifact.HTTPOptions{Headers: adef.Headers, GithubToken: adef.GithubToken}
	if a.artifactDownloadTimeout > 0 {
		cfg.OverallTimeout = a.artifactDownloadTimeout
	}

	tarPath, err := artifact.FetchViaDelta(ctx, artDir,
		adef.Delta.Server, adef.Delta.SHA256, adef.Delta.Format, cfg)
	if err != nil {
		// Deliberately Printf and not an error return: a first install has no
		// base, a server may hold no patch from this base, and a release may
		// change too much for a patch to be worth serving. All are ordinary.
		log.Printf("[artifact] delta unavailable for %s (%v); downloading the whole artifact", adef.URI, err)
		return false
	}

	marker := filepath.Join(workDir, ".unpacked-"+filepath.Base(tarPath))
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		if err := artifact.Unpack(tarPath, workDir); err != nil {
			log.Printf("[artifact] unpacking the patched artifact failed (%v); downloading the whole artifact", err)
			return false
		}
		_ = os.MkdirAll(filepath.Dir(marker), 0o755)
		_ = os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o644)
	}
	log.Printf("[artifact] %s installed from a delta patch", adef.URI)
	return true
}

func defaultString(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func expandContainerMountEnv(value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	// Compose-like interpolation from Keystone host environment.
	expanded := os.ExpandEnv(value)
	if strings.Contains(expanded, "$") {
		log.Printf("[agent] warning: unresolved env var in container mount path: %q -> %q", value, expanded)
	}
	return expanded
}

// createRunner creates the appropriate runner based on the recipe's run type.
// It returns the runner and a cleanup function (for containers).
func (a *Agent) createRunner(r *recipe.Recipe) (runner.Runner, func(), error) {
	runType := r.Lifecycle.Run.Type
	if runType == "" || runType == "process" {
		return runner.NewProcessRunner(), nil, nil
	}

	if runType == "container" {
		runtimePref := strings.ToLower(strings.TrimSpace(r.Lifecycle.Run.Container.Runtime))
		switch runtimePref {
		case "", "auto":
			// A user-defined network and its aliases are CLI-only, and
			// validateRunShape has already refused them for
			// runtime = "containerd". Under "auto" the honest reading is that
			// the recipe asked for something only the CLI can deliver, so go
			// straight there instead of handing containerd a network mode it
			// would silently ignore.
			cc := r.Lifecycle.Run.Container
			if len(cc.NetworkAliases) > 0 || isUserDefinedNetworkName(cc.NetworkMode) {
				clir, err := runner.NewCLIRunner()
				if err != nil {
					return nil, nil, fmt.Errorf("run.container.network_mode = %q needs a container CLI (docker/podman/nerdctl): %w", cc.NetworkMode, err)
				}
				log.Printf("[agent] component-runtime=auto msg=using the %s CLI: a user-defined network is not something containerd/CNI can join", clir.CLI())
				return clir, nil, nil
			}
			// Try containerd first, then CLI fallback.
			cfg := runner.ContainerRunnerConfigFromEnv()
			cr, err := runner.NewContainerRunner(cfg)
			if err == nil {
				// Connecting is not the same as being usable. The socket is
				// present on every host that runs Docker, but Docker's images
				// live in its own namespace, so a containerd runner pointed at
				// an absent namespace would look healthy and then fail to find
				// images that are right there. "auto" means pick what works.
				if nsErr := checkContainerdNamespace(cr); nsErr != nil {
					_ = cr.Close()
					clir, cliErr := runner.NewCLIRunner()
					if cliErr != nil {
						return nil, nil, fmt.Errorf("containerd is reachable but unusable (%v), and no container CLI is available: %w", nsErr, cliErr)
					}
					log.Printf("[agent] component-runtime=auto msg=using the %s CLI instead of containerd: %v", clir.CLI(), nsErr)
					return clir, nil, nil
				}
				cleanup := func() { _ = cr.Close() }
				return cr, cleanup, nil
			}
			log.Printf("[agent] containerd not available (%v), trying CLI runner", err)
			clir, err := runner.NewCLIRunner()
			if err != nil {
				return nil, nil, fmt.Errorf("no container runtime available: %w", err)
			}
			return clir, nil, nil
		case "containerd":
			cfg := runner.ContainerRunnerConfigFromEnv()
			cr, err := runner.NewContainerRunner(cfg)
			if err != nil {
				return nil, nil, fmt.Errorf("container runtime=containerd requested but unavailable: %w", err)
			}
			// Asked for containerd explicitly, so there is nowhere to fall back
			// to: refuse now, with the namespace named, rather than later with
			// an image that cannot be found.
			if nsErr := checkContainerdNamespace(cr); nsErr != nil {
				_ = cr.Close()
				return nil, nil, fmt.Errorf("container runtime=containerd requested: %w", nsErr)
			}
			cleanup := func() { _ = cr.Close() }
			return cr, cleanup, nil
		case "cli":
			clir, err := runner.NewCLIRunner()
			if err != nil {
				return nil, nil, fmt.Errorf("container runtime=cli requested but unavailable: %w", err)
			}
			return clir, nil, nil
		case "nerdctl", "docker", "podman":
			clir, err := runner.NewCLIRunnerWithCLI(runtimePref)
			if err != nil {
				return nil, nil, fmt.Errorf("container runtime=%s requested but unavailable: %w", runtimePref, err)
			}
			return clir, nil, nil
		default:
			return nil, nil, fmt.Errorf("unsupported container runtime %q", runtimePref)
		}
	}

	return nil, nil, fmt.Errorf("unknown run type: %s", runType)
}

// buildRunnerOptions builds runner.Options from a recipe.
// recipeSecurity maps the recipe's security block to the runner's.
func recipeSecurity(r *recipe.Recipe) runner.Security {
	sec := r.Lifecycle.Run.Security
	return runner.Security{
		User:            sec.User,
		NoNewPrivileges: sec.NoNewPrivileges,
		Capabilities:    sec.Capabilities,
	}
}

// validateRunSecurity rejects privilege settings that the runner for this
// component type cannot honour.
//
// The rule is that a restriction an operator writes in a recipe either takes
// effect or is refused: silently accepting one and running the workload
// unconfined is how you end up believing a service is sandboxed when it is not.
func validateRunSecurity(r *recipe.Recipe) error {
	runType := r.Lifecycle.Run.Type
	container := r.Lifecycle.Run.Container
	sec := recipeSecurity(r)

	if runType == "" || runType == "process" {
		if container.User != "" || container.Privileged {
			return fmt.Errorf("run.container.user/privileged only apply to container components and would be ignored here; use [lifecycle.run.security] for a process component")
		}
		return sec.Validate()
	}

	if !sec.IsZero() {
		return fmt.Errorf("[lifecycle.run.security] only applies to process components; confine a container through [lifecycle.run.container] (user, privileged) instead")
	}
	return nil
}

// mobileImageTag reports whether ref points at a tag that can be moved under
// the deployment's feet, and returns the tag it found.
//
// This matters because of what rollback means here: a failed apply re-applies
// the PREVIOUS PLAN, and a plan refers to an image by reference. If that
// reference is a moving tag, the rollback pulls whatever that tag points at
// now — quite possibly the same broken image — and reports that it recovered.
//
// Parsing is the whole difficulty, and getting it wrong is worse than not
// warning at all: a registry host carries a port, so "registry:5000/app" has a
// colon that is not a tag separator. The tag is what follows the last colon
// only when that colon comes after the last slash. A digest pins harder than
// any tag, so it is never mobile.
func mobileImageTag(ref string) (string, bool) {
	if strings.Contains(ref, "@") {
		return "", false
	}

	tag := ""
	if lastColon := strings.LastIndex(ref, ":"); lastColon > strings.LastIndex(ref, "/") {
		tag = ref[lastColon+1:]
	}

	switch tag {
	case "":
		// No tag at all: the runtime supplies ":latest".
		return "latest", true
	case "latest", "stable", "main", "master", "edge", "dev", "nightly":
		return tag, true
	}
	return tag, false
}

// warnOnMobileImageTag says once, at apply time, what a moving tag costs.
func warnOnMobileImageTag(name string, r *recipe.Recipe) {
	if r.Lifecycle.Run.Type != "container" {
		return
	}
	ref := r.Lifecycle.Run.Container.Image
	if tag, mobile := mobileImageTag(ref); mobile {
		log.Printf("[agent] component=%s WARNING image %q uses the moving tag %q: a rollback re-applies the previous plan, which would pull whatever that tag points at then and report success. Pin a digest or an immutable tag",
			name, ref, tag)
	}
}

// checkContainerdNamespace gives the namespace check a deadline of its own: it
// is a guardrail, and a guardrail that can hang is a new failure mode.
func checkContainerdNamespace(cr *runner.ContainerRunner) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return cr.CheckNamespace(ctx)
}

// validateRunShape rejects recipes whose declarations cannot all be honoured
// by the runner that will execute them.
//
// Same rule as validateRunSecurity: a field an operator writes either takes
// effect or is refused. A network alias silently dropped is worse than a
// refusal, because the symptom lands in a sibling component as a name that
// does not resolve.
func validateRunShape(r *recipe.Recipe) error {
	// Top-level [resources] limits were parsed and applied to nothing, for any
	// component type: a recipe could declare memory_limit = "256M" and run
	// unbounded, which is the one outcome a limit exists to prevent. open_files
	// is the field here that works.
	if res := r.Resources; strings.TrimSpace(res.MemoryLimit) != "" || res.CPUQuota != 0 {
		return fmt.Errorf("[resources] memory_limit and cpu_quota are not enforced for any component type; " +
			"for a container use [lifecycle.run.container.resources] (memory_mb, cpu_quota), " +
			"for a process run it in a container or a systemd slice. Remove them rather than rely on a limit that does not exist")
	}

	if cr := r.Lifecycle.Run.Container.Resources; cr.CPUPeriod > 0 && cr.CPUQuota <= 0 {
		return fmt.Errorf("[lifecycle.run.container.resources] cpu_period has no effect without cpu_quota; set both, or neither")
	} else if cr.MemorySwap != 0 && cr.MemoryMB <= 0 {
		return fmt.Errorf("[lifecycle.run.container.resources] memory_swap needs memory_mb: it is memory plus swap, and runtimes refuse it alone")
	}

	h := r.Lifecycle.Run.Health
	if h.Check != "" && len(h.Exec) > 0 {
		return fmt.Errorf("health.check and health.exec are two ways to say the same thing; declare one")
	}
	for _, a := range h.Exec {
		if strings.TrimSpace(a) == "" {
			return fmt.Errorf("health.exec contains an empty argument")
		}
	}
	if _, err := stableFor(r); err != nil {
		return err
	}

	if v := r.Lifecycle.Run.State.Version; v != nil && *v < 0 {
		return fmt.Errorf("lifecycle.run.state.version must not be negative, got %d", *v)
	}

	runType := r.Lifecycle.Run.Type
	c := r.Lifecycle.Run.Container
	if runType == "" || runType == "process" {
		if len(c.NetworkAliases) > 0 {
			return fmt.Errorf("run.container.network_aliases only applies to container components and would be ignored here")
		}
		return nil
	}

	// Command and args reach the container; these two would not. Silently
	// running without them is how a container starts with the wrong config.
	if len(r.Lifecycle.Run.Exec.Env) > 0 {
		return fmt.Errorf("run.exec.env does not reach a container; declare its environment in [lifecycle.run.container.env]")
	}
	if r.Lifecycle.Run.Exec.WorkingDir != "" {
		return fmt.Errorf("run.exec.working_dir does not apply to a container: the image sets its working directory")
	}

	containerd := strings.ToLower(strings.TrimSpace(c.Runtime)) == "containerd"

	// A user-defined network is a CLI concept. The containerd runner only
	// branches on "host" and "bridge", so a named network there would fall
	// through both and start the container on an empty network namespace —
	// with no error, which is the worst of both worlds: a green deployment
	// with an unreachable service.
	if containerd && isUserDefinedNetworkName(c.NetworkMode) {
		return fmt.Errorf("run.container.network_mode = %q names a user-defined network, which the containerd runtime cannot join (CNI only knows host, bridge and none); use runtime = \"docker\", \"podman\", \"nerdctl\" or \"cli\"", c.NetworkMode)
	}

	if len(c.NetworkAliases) > 0 {
		if containerd {
			return fmt.Errorf("run.container.network_aliases is not supported by the containerd runtime (CNI has no equivalent); use runtime = \"docker\", \"podman\", \"nerdctl\" or \"cli\"")
		}
		if !isUserDefinedNetworkName(c.NetworkMode) {
			return fmt.Errorf("run.container.network_aliases requires network_mode to name a user-defined network; %q has no embedded DNS resolver", defaultString(c.NetworkMode, "bridge"))
		}
	}
	return nil
}

// isUserDefinedNetworkName mirrors the runner-side check: only a named network
// resolves sibling containers by name.
func isUserDefinedNetworkName(mode string) bool {
	switch mode {
	case "", "host", "none", "bridge", "default":
		return false
	}
	return !strings.HasPrefix(mode, "container:")
}

func buildRunnerOptions(name string, r *recipe.Recipe, workDir string, extraEnv []string) runner.Options {
	runType := r.Lifecycle.Run.Type
	if runType == "" || runType == "process" {
		// Process options
		var env []string
		for k, v := range r.Lifecycle.Run.Exec.Env {
			env = append(env, fmt.Sprintf("%s=%s", k, v))
		}
		env = append(env, extraEnv...)
		return runner.Options{
			Name:       name,
			Command:    r.Lifecycle.Run.Exec.Command,
			Args:       r.Lifecycle.Run.Exec.Args,
			Env:        env,
			WorkingDir: workDir,
			NoFile:     r.Resources.OpenFiles,
			Security:   recipeSecurity(r),
		}
	}

	// Container options
	c := r.Lifecycle.Run.Container
	var env []string
	for k, v := range c.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	var mounts []runner.Mount
	for _, m := range c.Mounts {
		source := expandContainerMountEnv(m.Source)
		target := expandContainerMountEnv(m.Target)
		mounts = append(mounts, runner.Mount{
			Source:   source,
			Target:   target,
			Type:     m.Type,
			ReadOnly: m.ReadOnly,
		})
	}

	var ports []runner.PortMapping
	for _, p := range c.Ports {
		ports = append(ports, runner.PortMapping{
			HostIP:        p.HostIP,
			HostPort:      uint16(p.HostPort),
			ContainerPort: uint16(p.ContainerPort),
			Protocol:      p.Protocol,
		})
	}

	return runner.Options{
		Name:       name,
		Image:      c.Image,
		PullPolicy: c.PullPolicy,
		// [lifecycle.run.exec] command and args replace the image's CMD.
		Command: r.Lifecycle.Run.Exec.Command,
		Args:    r.Lifecycle.Run.Exec.Args,
		Env:     env,
		// Do not propagate host workDir to containers. OCI cwd must be a valid
		// absolute path inside the container filesystem.
		WorkingDir:     "",
		Mounts:         mounts,
		Ports:          ports,
		NetworkMode:    c.NetworkMode,
		NetworkAliases: c.NetworkAliases,
		User:           c.User,
		Privileged:     c.Privileged,
		Hostname:       c.Hostname,
		Labels:         c.Labels,
		Resources: runner.ResourceLimits{
			MemoryMB:   c.Resources.MemoryMB,
			CPUShares:  c.Resources.CPUShares,
			CPUQuota:   c.Resources.CPUQuota,
			CPUPeriod:  c.Resources.CPUPeriod,
			MemorySwap: c.Resources.MemorySwap,
			PidsLimit:  c.Resources.PidsLimit,
		},
	}
}

// buildHealthConfig builds runner.HealthConfig from a recipe.
func buildHealthConfig(r *recipe.Recipe) runner.HealthConfig {
	hc := runner.HealthConfig{}
	if r.Lifecycle.Run.Health.Check != "" {
		hc.Check = r.Lifecycle.Run.Health.Check
	}
	hc.Exec = r.Lifecycle.Run.Health.Exec
	if d, err := time.ParseDuration(defaultString(r.Lifecycle.Run.Health.Interval, "10s")); err == nil {
		hc.Interval = d
	}
	if d, err := time.ParseDuration(defaultString(r.Lifecycle.Run.Health.Timeout, "3s")); err == nil {
		hc.Timeout = d
	}
	if r.Lifecycle.Run.Health.FailureThreshold > 0 {
		hc.FailureThreshold = r.Lifecycle.Run.Health.FailureThreshold
	}
	return hc
}

// computeReadyTimeout derives a supervisor readiness timeout from health settings.
// This avoids failing startup before the first meaningful health probes can run.
func computeReadyTimeout(r *recipe.Recipe) time.Duration {
	// Keep previous default behavior when no health check is configured.
	const defaultReadyTimeout = 15 * time.Second
	const minHealthReadyTimeout = 30 * time.Second

	hc := buildHealthConfig(r)
	if !hc.Configured() {
		return defaultReadyTimeout
	}

	interval := hc.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	timeout := hc.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	threshold := hc.FailureThreshold
	if threshold <= 0 {
		threshold = 3
	}

	// Give enough time for probe cadence plus one probe timeout and small margin.
	ready := (interval * time.Duration(threshold)) + timeout + (2 * time.Second)
	if ready < minHealthReadyTimeout {
		return minHealthReadyTimeout
	}
	return ready
}

func (a *Agent) persistSnapshot() {
	a.snapMu.Lock()
	defer a.snapMu.Unlock()

	comps := a.comps.List()
	// List() walks a map, so sort for a stable snapshot file (and a stable
	// fingerprint below).
	sort.Slice(comps, func(i, j int) bool { return comps[i].Name < comps[j].Name })

	// A survivor still waiting to be adopted or reaped keeps its PID on disk.
	// Resume clears PIDs from the store, and without this an agent that dies
	// before settling its survivors — it did, once per adoption, in v0.12.2 —
	// boots next time knowing nothing about them: they are neither adopted nor
	// reaped, and a second copy starts beside each one.
	a.mu.RLock()
	for i := range comps {
		if pid, ok := a.adoptable[comps[i].Name]; ok && comps[i].PID == 0 {
			comps[i].PID = pid
		}
	}
	// A survivor still pending keeps the identity it was recorded with:
	// reading it afresh would pin whatever holds its PID now, which is the
	// confusion identities exist to prevent.
	pending := map[string]state.ProcessIdentity{}
	for name, pid := range a.adoptable {
		if id, ok := a.survivorIDs[name]; ok && id.PID == pid {
			pending[name] = id
		}
	}
	// The plan fields are read under the same lock their writers hold: an
	// apply, a resume or a stop can be changing them while the state poller
	// or Close persists, and the snapshot must not mix two moments.
	plan := state.PlanStatus{Path: a.planPath, Status: a.planStatus, Error: a.planErr}
	planComps := append([]state.PlanComponent(nil), a.planComps...)
	history := a.versionHistory
	a.mu.RUnlock()
	plan.Updated = time.Now()

	snap := state.Snapshot{
		Plan:           plan,
		Components:     comps,
		PlanComponents: planComps,
		Datasets:       a.datasetSnapshot(),
		VersionHistory: history,
	}

	// The state poller calls this twice a second and state.Save rewrites and
	// renames the file every time; skip the write when nothing observable
	// changed. Updated is deliberately excluded from the fingerprint, or every
	// tick would look like a change.
	fingerprint := fmt.Sprintf("%s|%s|%s|%v|%v|%v|%v", plan.Path, plan.Status, plan.Error, comps, planComps, snap.Datasets, history)
	if fingerprint == a.lastSnapshot {
		return
	}
	// Each PID goes to disk pinned to its process, so the next run can tell
	// it from whoever holds the number by then. Read only when writing: the
	// poller would otherwise read /proc for every component twice a second.
	for _, c := range comps {
		if c.PID <= 0 {
			continue
		}
		if id, ok := pending[c.Name]; ok && id.PID == c.PID {
			snap.Processes = append(snap.Processes, id)
		} else if id, ok := currentIdentity(c.Name, c.PID); ok {
			snap.Processes = append(snap.Processes, id)
		}
	}
	snap.ProcessesPinned = true

	a.lastSnapshot = fingerprint

	if err := state.Save(a.stateDir, snap); err != nil {
		log.Printf("[agent] warning: failed to persist state: %v", err)
	}
}

// restartFromPlan restarts a single component using the current plan's recipe.
func (a *Agent) restartFromPlan(name string) error {
	a.mu.RLock()
	planPath := a.planPath
	a.mu.RUnlock()
	if planPath == "" {
		return fmt.Errorf("no plan applied")
	}
	p, err := deploy.Load(planPath)
	if err != nil {
		return err
	}
	var recPath string
	for _, c := range p.Components {
		if c.Name == name {
			recPath = c.RecipePath
			break
		}
	}
	if recPath == "" {
		return fmt.Errorf("component %q not found in plan", name)
	}
	// Try to load from path first, then resolve from RecipeStore for "name:version".
	r, err := recipe.Load(recPath)
	if err == nil {
		// File-based recipe: enforce its signature before any hook runs.
		if verr := a.verifyRecipeFileSignature(recPath); verr != nil {
			return verr
		}
	} else {
		recName, recVersion := name, ""
		if parts := strings.Split(recPath, ":"); len(parts) == 2 {
			recName, recVersion = parts[0], parts[1]
		} else if !strings.Contains(recPath, "/") && !strings.Contains(recPath, ".") {
			recName = recPath
		}
		if path, serr := a.recipes.GetPath(recName, recVersion); serr == nil {
			r, err = recipe.Load(path) // from store: trusted via authenticated API
		}
	}
	if err != nil {
		return err
	}
	// Ensure API state reflects the recipe/version being restarted.
	a.comps.Upsert(store.ComponentInfo{
		Name:    name,
		Recipe:  recPath,
		Version: r.Metadata.Version,
	})

	workDir := fmt.Sprintf("runtime/components/%s/%s", r.Metadata.Name, r.Metadata.Version)
	artDir := fmt.Sprintf("runtime/artifacts/%s/%s", r.Metadata.Name, r.Metadata.Version)
	identity := workDirIdentity(r)
	if err := resetStaleWorkDir(workDir, identity); err != nil {
		return err
	}
	// Ensure artifacts with the same integrity policy as apply (sha256 +
	// signature, fail-closed unless --insecure-skip-verify), then unpack/stage.
	for _, adef := range r.Artifacts {
		if err := a.ensureAndVerifyArtifact(a.Context(), artDir, workDir, adef); err != nil {
			return err
		}
	}
	if _, err := os.Stat(workDir); os.IsNotExist(err) {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return err
		}
	}
	recordWorkDir(workDir, identity)
	if script := r.Lifecycle.Install.Script; script != "" && installNeeded(workDir, script) {
		out, err := runShellWithOutput(a.Context(), workDir, script, append(a.datasetEnv(r), a.identityEnv(r)...)...)
		if err != nil {
			return fmt.Errorf("install script failed: %v\n--- output ---\n%s", err, out)
		}
		markInstalled(workDir, script)
	}
	// Create the appropriate runner
	compRunner, runnerCleanup, err := a.createRunner(r)
	if err != nil {
		return fmt.Errorf("failed to create runner: %w", err)
	}

	// Health config and restart policy
	hc := buildHealthConfig(r)
	rp := runner.RestartPolicy(r.Lifecycle.Run.RestartPolicy)
	if rp == "" {
		rp = runner.RestartAlways
	}

	// Determine run type and validate
	runType := r.Lifecycle.Run.Type
	if err := validateRunSecurity(r); err != nil {
		return fmt.Errorf("component %s: %w", name, err)
	}
	if err := validateRunShape(r); err != nil {
		return fmt.Errorf("component %s: %w", name, err)
	}
	if err := a.checkDeviceIdentity(r); err != nil {
		return fmt.Errorf("component %s: %w", name, err)
	}
	if err := a.checkContainerPolicy(name, r, false); err != nil {
		return err
	}
	warnOnMobileImageTag(name, r)
	if runType == "" || runType == "process" {
		if cmd := r.Lifecycle.Run.Exec.Command; strings.HasPrefix(cmd, "./") {
			abs := filepath.Join(workDir, strings.TrimPrefix(cmd, "./"))
			if st, err := os.Stat(abs); err != nil || st.IsDir() {
				return fmt.Errorf("run command not found: %s", abs)
			}
		}
	}

	// Build options
	opts := buildRunnerOptions(name, r, workDir, append(a.datasetEnv(r), a.identityEnv(r)...))
	if runType == "" || runType == "process" {
		log.Printf("[agent] restarting component %s: type=process cwd=%s cmd=%s args=%v", name, workDir, opts.Command, opts.Args)
	} else {
		log.Printf("[agent] restarting component %s: type=container image=%s", name, opts.Image)
	}

	maxRetries := r.Lifecycle.Run.MaxRetries
	if maxRetries <= 0 && (rp == runner.RestartAlways || rp == runner.RestartOnFailure) {
		maxRetries = 5
	}

	go func() {
		// Use agent context as parent so components stop when agent closes
		ctx2, cancel := context.WithCancel(a.Context())
		a.mu.Lock()
		a.cancels[name] = cancel
		a.supervised[name] = true
		if compRunner != nil {
			a.runners[name] = compRunner
		}
		a.mu.Unlock()
		defer a.clearSupervised(name)

		_ = compRunner.RunManaged(ctx2, name, opts, hc, rp, maxRetries,
			func(h runner.Handle) {
				a.mu.Lock()
				// On restart (existing), increment counters
				if _, ok := a.handles[name]; ok {
					if ci, ok2 := a.comps.Get(name); ok2 {
						ci.Restarts++
						a.comps.Upsert(ci)
					}
					metrics.IncRestarts(name)
				}
				a.handles[name] = h
				ci, ok2 := a.comps.Get(name)
				if ok2 {
					if ph, ok := h.(*runner.ProcessHandle); ok {
						ci.PID = ph.PID()
					}
					a.comps.Upsert(ci)
				}
				a.mu.Unlock()
				// Sample metrics for processes
				if ph, ok := h.(*runner.ProcessHandle); ok {
					go metrics.SampleProcessMetrics(ctx2, name, ph.PID())
				}
			},
			func(ok bool) {
				a.recordProbe(name, ok)
				a.mu.Lock()
				ci, ok2 := a.comps.Get(name)
				if ok2 {
					if ok {
						ci.LastHealth = "healthy"
					} else {
						ci.LastHealth = "unhealthy"
					}
					a.comps.Upsert(ci)
				}
				a.mu.Unlock()
				metrics.SetHealthy(name, ok)
			},
			func(err error) {
				a.handleComponentExit(name, err, runnerCleanup)
			},
		)
	}()
	return nil
}

// markSupervised records that a RunManaged loop is now attached to name.
func (a *Agent) markSupervised(name string) {
	a.mu.Lock()
	a.supervised[name] = true
	a.mu.Unlock()
}

// clearSupervised records that the RunManaged loop for name has returned, so
// nothing is watching the component any more.
func (a *Agent) clearSupervised(name string) {
	a.mu.Lock()
	delete(a.supervised, name)
	a.mu.Unlock()
}

// isSupervised reports whether a RunManaged loop is currently attached to name.
func (a *Agent) isSupervised(name string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.supervised[name]
}

// handleComponentExit records in the component store a terminal exit that the
// runner will not restart, and releases the resources tied to that instance.
//
// It runs for every such exit, not only for failures: a process that exits 0
// under restart_policy="on-failure" is just as gone as one that crashed. If
// only the error path updated the store, a clean exit would leave the
// component reported running/healthy with a dead PID forever — a lie for
// GET /v1/components and bait for a later reconcile looking for components to
// reuse.
func (a *Agent) handleComponentExit(name string, exitErr error, runnerCleanup func()) {
	newState := "stopped"
	if exitErr != nil {
		newState = "failed"
		log.Printf("[agent] component=%s terminal failure: %v", name, exitErr)
	} else {
		log.Printf("[agent] component=%s msg=exited cleanly and will not be restarted (state=stopped)", name)
	}
	a.mu.Lock()
	if ci, ok := a.comps.Get(name); ok {
		ci.State = newState
		ci.PID = 0
		ci.LastHealth = "unknown"
		// Replace, not Upsert: Upsert would read PID 0 as "keep the old PID".
		a.comps.Replace(ci)
	}
	delete(a.handles, name)
	// Release runner resources for terminal components.
	if runnerCleanup != nil {
		runnerCleanup()
		delete(a.runners, name)
	}
	a.mu.Unlock()
	metrics.SetHealthy(name, false)
}

// stopComponent cancels managed loop and stops process/container, updating store.
func (a *Agent) stopComponent(name string) {
	log.Printf("agent: stopComponent start name=%s", name)
	// Grab references under lock, but perform blocking ops outside the lock
	a.mu.Lock()
	cancel := a.cancels[name]
	// Drop the supervision marker up front: the managed loop is about to be
	// cancelled, and until it returns nothing is watching this component.
	delete(a.supervised, name)
	var h runner.Handle
	var compRunner runner.Runner
	if cancel != nil {
		delete(a.cancels, name)
	}
	if handle, ok := a.handles[name]; ok && handle != nil {
		h = handle
		delete(a.handles, name)
	}
	if r, ok := a.runners[name]; ok {
		compRunner = r
		delete(a.runners, name)
	}
	a.mu.Unlock()

	if cancel != nil {
		log.Printf("agent: cancel managed loop for %s", name)
		cancel()
	}

	if h != nil {
		// Use a timeout context for stop operation
		stopCtx, stopCancel := context.WithTimeout(a.Context(), 10*time.Second)
		defer stopCancel()

		// Log based on handle type
		if ph, ok := h.(*runner.ProcessHandle); ok {
			log.Printf("agent: stopping process %s pid=%d", name, ph.PID())
		} else {
			log.Printf("agent: stopping container %s id=%s", name, h.ID())
		}

		// Use stored runner if available
		var stopErr error
		if compRunner != nil {
			stopErr = compRunner.Stop(stopCtx, h, 5*time.Second)
		} else if _, ok := h.(*runner.ProcessHandle); ok {
			stopErr = runner.NewProcessRunner().Stop(stopCtx, h, 5*time.Second)
		} else {
			// Try CLI runner for containers
			if clir, err := runner.NewCLIRunner(); err == nil {
				stopErr = clir.Stop(stopCtx, h, 5*time.Second)
			} else {
				log.Printf("agent: stopComponent no runner available for container %s", name)
			}
		}
		if stopErr != nil {
			log.Printf("agent: stopComponent Stop error name=%s err=%v", name, stopErr)
		}
	}
	// Update store (no need to hold a.mu here). Keep a historical record even
	// if the component was not present in memory at stop time.
	ci, ok := a.comps.Get(name)
	if !ok {
		ci = store.ComponentInfo{Name: name}
	}
	ci.State = "stopped"
	ci.LastHealth = "unknown"
	// Keep the PID only while the process is somehow still around, so a stop
	// that did not fully take effect can still be reaped later; otherwise stop
	// advertising a PID that no longer exists.
	if ci.PID > 0 && !sysrt.IsProcessRunning(ci.PID) {
		ci.PID = 0
	}
	a.comps.Replace(ci)
	// Best-effort lifecycle shutdown hook for this component.
	shCtx, shCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := a.runComponentShutdownScript(shCtx, name); err != nil {
		log.Printf("agent: stopComponent shutdown script error name=%s err=%v", name, err)
	}
	shCancel()
	log.Printf("agent: stopComponent done name=%s", name)
}

// reapOrphanedComponents signals every PID recorded in the supplied component
// list that still looks like an orphan from the previous agent run, then
// returns how many PIDs were signalled.
//
// "Orphan" here is a process whose parent is PID 1 (init) — the signature of
// a process whose original parent died without reaping it (typically: previous
// keystone agent killed by SIGKILL / crashed). For each such PID the helper
// sends SIGTERM, waits up to ~2 s for the process to exit, and escalates to
// SIGKILL if it is still alive. Processes whose parent is not init are left
// untouched: that PID has likely been reused by something unrelated.
//
// This is required because Variant B of the boot-resume bug: after a crash,
// children survive as init-owned orphans the new agent has no handle to. The
// snapshot's "running" state is informational at that point, not
// authoritative — reapOrphanedComponents removes the orphans so the resumed
// plan starts fresh without port/file collisions.
// adoptableComponents lists the processes from the previous run that are still
// alive and can be supervised again instead of restarted.
//
// The test is deliberately the same one reaping uses — alive AND reparented to
// init — because those two facts together are what identify a process this
// agent started and then lost. A live PID that is not an init orphan is not
// ours: the previous agent exited cleanly and took its children with it, so
// anything answering to that PID now belongs to somebody else, and adopting it
// would mean supervising a stranger.
func adoptableComponents(comps []store.ComponentInfo) map[string]int {
	out := map[string]int{}
	for _, ci := range comps {
		if ci.PID <= 0 {
			continue
		}
		if !processIsInitOrphan(ci.PID) {
			continue
		}
		out[ci.Name] = ci.PID
	}
	return out
}

// takeAdoptable hands out a survivor's PID once and then forgets it.
//
// Two conditions, and the second is the one that matters most.
//
// Once, because the guarantee that a PID still refers to the process this agent
// started weakens the moment anything restarts: PIDs are reused, and adopting a
// recycled one would attach supervision, health probes and a restart policy to
// an unrelated process.
//
// And only for a component the reconcile classified as UNCHANGED. A component
// whose recipe moved is being started precisely because it must be different;
// adopting the survivor there would leave the OLD build running while the agent
// reports the new one — a deployment that says it succeeded and changed
// nothing. That is worse than the restart adoption exists to avoid.
//
// UNCHANGED, not no_touch. no_touch additionally requires the component to be
// running under this agent's supervision, and after a crash nothing is — so a
// check against no_touch never passes on the one path adoption exists for, and
// every survivor was reaped. That was the state of v0.12.1.
func (a *Agent) takeAdoptable(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	pid, ok := a.adoptable[name]
	if !ok {
		return 0
	}
	if !a.applyUnchanged[name] {
		// Changed or new: let it start fresh, and leave the survivor on the
		// list so it is reaped rather than supervised.
		return 0
	}
	delete(a.adoptable, name)
	if !a.stillOurs(name, pid) {
		log.Printf("[agent] component %s: pid %d is no longer the process the previous run started; starting it fresh", name, pid)
		return 0
	}
	return pid
}

// reapUnclaimed kills the survivor of a component that is about to be started
// fresh, before the new instance exists.
//
// Waiting for reapSurvivors would run the old and the new instance side by side
// for the whole apply: the new one finds the port bound or the database locked,
// fails its readiness, and the apply blames the new build for what the old
// process is doing.
func (a *Agent) reapUnclaimed(name string) {
	a.mu.Lock()
	pid, ok := a.adoptable[name]
	delete(a.adoptable, name)
	ok = ok && a.stillOurs(name, pid)
	a.mu.Unlock()

	if ok {
		reapOrphanedComponents([]store.ComponentInfo{{Name: name, PID: pid}})
	}
}

// reapSurvivors kills whatever was offered for adoption and not taken.
//
// Called once the apply has had its chance to claim them. A process left here
// is one the plan no longer wants, or wants differently — and leaving it alive
// would mean a component running that nothing supervises and nothing reports.
func (a *Agent) reapSurvivors() {
	a.mu.Lock()
	left := a.adoptable
	a.adoptable = nil
	for name, pid := range left {
		if !a.stillOurs(name, pid) {
			delete(left, name)
		}
	}
	a.mu.Unlock()

	if len(left) == 0 {
		return
	}
	comps := make([]store.ComponentInfo, 0, len(left))
	for name, pid := range left {
		comps = append(comps, store.ComponentInfo{Name: name, PID: pid})
	}
	if reaped := reapOrphanedComponents(comps); reaped > 0 {
		log.Printf("[agent] reaped %d orphan process(es) the plan did not adopt", reaped)
	}
}

func reapOrphanedComponents(comps []store.ComponentInfo) int {
	reaped := 0
	for _, ci := range comps {
		if ci.PID <= 0 {
			continue
		}
		if !processIsInitOrphan(ci.PID) {
			continue
		}
		log.Printf("[agent] reaping orphan from previous run: component=%s pid=%d", ci.Name, ci.PID)
		_ = syscall.Kill(ci.PID, syscall.SIGTERM)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !sysrt.IsProcessRunning(ci.PID) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if sysrt.IsProcessRunning(ci.PID) {
			_ = syscall.Kill(ci.PID, syscall.SIGKILL)
		}
		reaped++
	}
	return reaped
}

// processIsInitOrphan reports whether the process with PID is currently
// parented by PID 1 (init) on Linux. Returns false for any read/parse error
// or when the parent is not init; the conservative default is to leave the
// PID alone in those cases.
func processIsInitOrphan(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
			return strings.TrimSpace(rest) == "1"
		}
	}
	return false
}

// shouldResumeLastPlan decides whether the agent should re-apply the last
// persisted plan at startup based on the persisted plan status.
//
// The agent resumes for any status that represents an active or interrupted
// deployment, including the previously-buggy "applying" case (the apply was
// killed mid-flight; without resuming, the plan stays silently unsupervised).
// It refuses to resume only when the operator explicitly stopped the plan or
// when the last persisted state was a dry-run that never installed anything.
// A dry run no longer writes that status; a snapshot an older agent left after
// one may still carry it.
func shouldResumeLastPlan(planStatus string) bool {
	switch strings.ToLower(strings.TrimSpace(planStatus)) {
	case "stopped", "dry-run":
		return false
	default:
		return true
	}
}

// mirrorRecipeToStore copies the recipe file at resolvedPath into the
// local recipe store under (name, version). Used by applyPlan to keep
// GET /v1/recipes in sync with what is actually supervised. Errors are
// non-fatal: a failed read or write must not block the install (e.g.
// read-only mount, racing API call); they are logged and swallowed.
func (a *Agent) mirrorRecipeToStore(compName, recipeName, recipeVersion, resolvedPath string) {
	content, err := os.ReadFile(resolvedPath)
	if err != nil {
		log.Printf("[agent] component=%s msg=failed to read recipe content for store sync (path=%s): %v", compName, resolvedPath, err)
		return
	}
	if err := a.recipes.Save(recipeName, recipeVersion, string(content), true); err != nil {
		log.Printf("[agent] component=%s msg=failed to sync recipe %s:%s to store: %v", compName, recipeName, recipeVersion, err)
	}
}

// AddRecipe saves a recipe to the local store.
func (a *Agent) AddRecipe(content string, force bool) (string, string, error) {
	// Parse basic metadata to get name and version
	r, err := recipe.Unmarshal([]byte(content))
	if err != nil {
		return "", "", fmt.Errorf("invalid recipe format: %w", err)
	}
	if r.Metadata.Name == "" || r.Metadata.Version == "" {
		return "", "", fmt.Errorf("recipe metadata must include name and version")
	}

	err = a.recipes.Save(r.Metadata.Name, r.Metadata.Version, content, force)
	return r.Metadata.Name, r.Metadata.Version, err
}

// DeleteRecipe removes a recipe from the store if it's not in use.
func (a *Agent) DeleteRecipe(name, version string) error {
	a.mu.RLock()
	// Check if any component in the current plan uses this recipe.
	// RecipePath in PlanComponent can be name:version or a real path.
	// We check against both for safety.
	recipeID := fmt.Sprintf("%s:%s", name, version)
	for _, pc := range a.planComps {
		if pc.RecipePath == recipeID || strings.HasPrefix(pc.RecipePath, name+"-"+version) {
			a.mu.RUnlock()
			return fmt.Errorf("recipe %s is currently in use by component %s", recipeID, pc.Name)
		}
	}
	a.mu.RUnlock()

	return a.recipes.Delete(name, version)
}

// ListRecipes returns the names of all recipes in the store.
func (a *Agent) ListRecipes() ([]string, error) {
	return a.recipes.List()
}

// planDependentsTopological returns dependents of 'name' in topological order
// (closest first -> farthest last). When cascadingOnly is true, only edges
// whose declared type implies a restart cascade ("hard", "soft") are followed;
// "ordering" edges and any unknown/missing type defaulting to a cascade
// behaviour different from hard/soft are skipped. An empty/missing dep type
// in DepTypes is treated as "hard" for backward compatibility.
func (a *Agent) planDependentsTopological(name string, cascadingOnly bool) []string {
	// Build graph: dep -> comp
	edges := map[string][]string{}
	indeg := map[string]int{}
	nodes := map[string]struct{}{}
	for _, pc := range a.planComps {
		nodes[pc.Name] = struct{}{}
	}
	for _, pc := range a.planComps {
		for _, d := range pc.Deps {
			if cascadingOnly {
				t := pc.DepTypes[d]
				if !shouldCascadeRestart(t) {
					continue
				}
			}
			edges[d] = append(edges[d], pc.Name)
			indeg[pc.Name]++
		}
	}
	// Collect all dependents reachable from 'name'
	visited := map[string]bool{}
	var stack []string
	stack = append(stack, name)
	for len(stack) > 0 {
		u := stack[0]
		stack = stack[1:]
		for _, v := range edges[u] {
			if !visited[v] {
				visited[v] = true
				stack = append(stack, v)
			}
		}
	}
	// Topological order among subgraph of dependents
	// Filter indegrees to subgraph only
	subIn := map[string]int{}
	for n := range visited {
		subIn[n] = 0
	}
	subEdges := map[string][]string{}
	for d, outs := range edges {
		for _, v := range outs {
			if visited[d] && visited[v] {
				subEdges[d] = append(subEdges[d], v)
				subIn[v]++
				if _, ok := subIn[d]; !ok {
					subIn[d] = 0
				}
			}
		}
	}
	// Kahn
	var q []string
	for n, deg := range subIn {
		if deg == 0 {
			q = append(q, n)
		}
	}
	var order []string
	for len(q) > 0 {
		u := q[0]
		q = q[1:]
		order = append(order, u)
		for _, v := range subEdges[u] {
			subIn[v]--
			if subIn[v] == 0 {
				q = append(q, v)
			}
		}
	}
	// order now lists dependents in topological order from nearer roots; for stopping, we stop in reverse
	// but the restart handler stops dependents first in the given order; to be safe, reverse for stopping
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	return order
}

// topoOrder returns a topological order given edges and indegrees (maps).
func topoOrder(edges map[string][]string, indeg map[string]int) []string {
	// copy indeg
	in := map[string]int{}
	for k, v := range indeg {
		in[k] = v
	}
	var q []string
	for n, d := range in {
		if d == 0 {
			q = append(q, n)
		}
	}
	var order []string
	for len(q) > 0 {
		u := q[0]
		q = q[1:]
		order = append(order, u)
		for _, v := range edges[u] {
			in[v]--
			if in[v] == 0 {
				q = append(q, v)
			}
		}
	}
	return order
}

// ApplyPlanContent saves the raw plan TOML to a local file and applies it.
//
// The canonical "last applied" file (runtime/plans/applied.toml) is touched
// only after a successful real apply. The candidate plan is first staged to a
// sibling .staging file, and a failed real apply leaves applied.toml intact so
// that the next resume (and the in-flight rollback inside applyPlan, which
// reads `oldPlanPath = a.planPath`) still sees the previously-known-good plan
// instead of the rejected candidate. A dry run is PreviewPlanContent, with its
// answer dropped: it stages nothing.
//
// The apply lock is taken before the staging file is written and held until the
// plan is promoted, because that file is shared. A collision used to write it
// first and then, turned away by the lock, remove it: the staging file of the
// apply in flight, which then failed to promote the plan it had installed and
// answered "rejected" for an update that was running. A dry run arriving
// mid-apply was worse: it overwrote the file, and the apply promoted the
// preview as the plan in force.
func (a *Agent) ApplyPlanContent(content string, dry bool) error {
	if dry {
		_, err := a.PreviewPlanContent(content)
		return err
	}
	if err := a.tryAcquireApply(applyByRequest); err != nil {
		return err
	}
	defer a.releaseApply()

	err := a.applyPlanContentLocked(content)
	a.recordApply(err)
	return err
}

func (a *Agent) applyPlanContentLocked(content string) error {
	dir := filepath.Join("runtime", "plans")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	finalPath := filepath.Join(dir, "applied.toml")
	stagedPath := finalPath + ".staging"

	if err := os.WriteFile(stagedPath, []byte(content), 0o644); err != nil {
		return err
	}

	if err := a.applyPlanReconcileUnlocked(stagedPath, false, true); err != nil {
		_ = os.Remove(stagedPath)
		return err
	}

	// Promote the staged file onto the canonical applied.toml. The rename
	// is atomic on POSIX filesystems for files in the same directory.
	if err := os.Rename(stagedPath, finalPath); err != nil {
		_ = os.Remove(stagedPath)
		return fmt.Errorf("apply: promote staged plan to %s: %w", finalPath, err)
	}
	// Re-point the in-memory plan path at the canonical location so the
	// snapshot (and any future resume) does not reference the staged path
	// that no longer exists.
	a.mu.Lock()
	a.planPath = finalPath
	a.mu.Unlock()
	a.persistSnapshot()
	return nil
}

// Helpers for synchronous restart
func (a *Agent) currentPID(name string) int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if h := a.handles[name]; h != nil {
		if ph, ok := h.(*runner.ProcessHandle); ok {
			return ph.PID()
		}
	}
	return 0
}

// waitReady waits until a component has a PID (wait=pid) or reports healthy (wait=health).
// mode: "pid" (default) or "health". timeout caps wait time.
func (a *Agent) waitReady(name, mode string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	lastLog := time.Now().Add(-10 * time.Second)
	for {
		if mode == "health" {
			if ci, ok := a.comps.Get(name); ok && ci.LastHealth == "healthy" {
				return nil
			}
		} else { // pid
			if pid := a.currentPID(name); pid > 0 {
				return nil
			}
		}
		if time.Since(lastLog) >= 5*time.Second {
			// periodic progress log
			pid := a.currentPID(name)
			ci, _ := a.comps.Get(name)
			log.Printf("waitReady name=%s mode=%s pid=%d last_health=%s remaining=%s", name, mode, pid, ci.LastHealth, time.Until(deadline).Truncate(time.Second))
			lastLog = time.Now()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("wait for %s %s timed out after %s", name, mode, timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// runShellWithOutput runs a shell script in the given working directory and returns trimmed combined output.
// The script sees the environment a component would, followed by env.
func runShellWithOutput(ctx context.Context, workDir, script string, env ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Dir = workDir
	cmd.Env = runner.InheritedEnv(env...)
	// The script leads its own process group, and an ended context kills the
	// whole group. Killing only the shell left its children running and
	// holding the output pipe, so the call kept waiting on them: a hook's
	// timeout, or the agent shutting down, did not stop a script that had
	// started anything.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	const limit = 8192 // cap output to 8KiB
	if len(out) > limit {
		// keep tail
		out = out[len(out)-limit:]
	}
	return string(out), err
}

func (a *Agent) runComponentShutdownScript(ctx context.Context, name string) error {
	a.mu.RLock()
	var recipeRef string
	for _, pc := range a.planComps {
		if pc.Name == name {
			recipeRef = pc.RecipePath
			break
		}
	}
	a.mu.RUnlock()
	if recipeRef == "" {
		return nil
	}

	r, err := recipe.Load(recipeRef)
	if err == nil {
		// File-based recipe: enforce its signature before running shutdown hook.
		if verr := a.verifyRecipeFileSignature(recipeRef); verr != nil {
			return verr
		}
	} else {
		recName, recVersion := name, ""
		if parts := strings.Split(recipeRef, ":"); len(parts) == 2 {
			recName, recVersion = parts[0], parts[1]
		} else if !strings.Contains(recipeRef, "/") && !strings.Contains(recipeRef, ".") {
			recName = recipeRef
		}
		if path, serr := a.recipes.GetPath(recName, recVersion); serr == nil {
			r, err = recipe.Load(path) // from store: trusted via authenticated API
		}
	}
	if err != nil || r == nil {
		return err
	}
	if strings.TrimSpace(r.Lifecycle.Shutdown.Script) == "" {
		return nil
	}

	workDir := fmt.Sprintf("runtime/components/%s/%s", r.Metadata.Name, r.Metadata.Version)
	out, err := runShellWithOutput(ctx, workDir, r.Lifecycle.Shutdown.Script, a.identityEnv(r)...)
	if strings.TrimSpace(out) != "" {
		log.Printf("[agent] component=%s msg=shutdown script output:\n%s", name, strings.TrimSpace(out))
	}
	if err != nil {
		return fmt.Errorf("shutdown script failed for %s: %w", name, err)
	}
	return nil
}

// datasetCacheRoot is the directory under runtime/artifacts that caches the
// payloads of datasets, one subdirectory per dataset name.
const datasetCacheRoot = "datasets"

// artifactsInUse is the set artifact.GC keeps after an apply: the cache of
// every recipe version the plan runs, and the cache of every dataset those
// recipes declare. A dataset's cache sits two levels down, like a recipe
// version's, so leaving it out made the GC delete it on every apply and the
// next refresh download the payload again.
//
// It takes the recipes the apply resolved, not the plan's references. Loading
// a reference again as a file path failed for one naming the store
// ("name:version", which is what a campaign sends), and the GC then deleted
// the cache of the very version it had just installed.
func artifactsInUse(running map[string]*recipe.Recipe) map[string]struct{} {
	keep := make(map[string]struct{})
	for _, rcp := range running {
		if rcp == nil {
			continue
		}
		keep[rcp.Metadata.Name+"/"+rcp.Metadata.Version] = struct{}{}
		for _, d := range rcp.Datasets {
			if spec, err := dataset.ParseSpec(d); err == nil {
				keep[datasetCacheRoot+"/"+spec.Name] = struct{}{}
			}
		}
	}
	return keep
}
