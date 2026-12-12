// Package adapter defines the interface for control plane adapters.
// Adapters handle communication between the agent and external systems
// (HTTP API, MQTT) while delegating business logic to the CommandHandler.
package adapter

import (
	"context"
	"errors"
	"time"

	"github.com/carlosprados/keystone/internal/store"
)

// Adapter defines the interface for control plane adapters.
// Each adapter handles a specific transport protocol (HTTP, MQTT)
// and translates external requests into CommandHandler calls.
type Adapter interface {
	// Name returns the adapter identifier for logging and diagnostics.
	Name() string

	// Start initializes the adapter (connections, listeners, subscriptions).
	// It should block until the adapter is ready to receive requests.
	Start(ctx context.Context) error

	// Stop gracefully shuts down the adapter.
	// It should close connections and release resources.
	Stop(ctx context.Context) error
}

// CommandHandler defines the operations that any adapter can invoke.
// This interface is implemented by the Agent and provides all business logic.
type CommandHandler interface {
	// Plan operations
	ApplyPlan(planPath string, dry bool) error
	ApplyPlanContent(content string, dry bool) error
	// PreviewPlanContent works out what applying the plan would do, and does
	// none of it. It is the dry run with its answer: the same validation, an
	// unknown field refused, and the reconcile returned instead of logged.
	PreviewPlanContent(content string) (*ApplyDryResult, error)
	StopPlan() error
	GetPlanStatus() *PlanStatus
	GetPlanGraph() *GraphInfo

	// ReconcileNow re-applies the plan already in effect, so components that
	// died and exhausted their restart budget are started again.
	//
	// It is deliberately not "call ApplyPlan with the current path". That path
	// enables the rollback, whose "previous plan" would be the very plan that
	// just failed — so a failing pass would stop every healthy component and
	// re-apply the failure. The implementation applies with rollback disabled,
	// and refuses to resurrect a plan an operator stopped. See
	// docs/periodic-reconcile-design.md.
	//
	// A pass that decides to do nothing returns a result with Skipped set and
	// a nil error: "an apply is already running" is an ordinary outcome for a
	// timer, not a failure anyone should act on.
	ReconcileNow() (*ReconcileResult, error)

	// Component operations
	GetComponents() []store.ComponentInfo
	StopComponent(name string) error
	RestartComponent(name string, wait string, timeout time.Duration) (*RestartResult, error)
	RestartComponentDry(name string) *RestartDryResult

	// Recipe operations
	AddRecipe(content string, force bool) (name, version string, err error)
	DeleteRecipe(name, version string) error
	ListRecipes() ([]string, error)

	// Datasets
	DatasetStates() []DatasetInfo
	// RefreshDatasets checks every dataset for a new version immediately,
	// rather than waiting for its interval. Signature verification and the
	// anti-replay rule still apply to each one.
	RefreshDatasets()

	// Health
	GetHealth() *HealthStatus
	// GetReadiness says whether what the agent should be running is running
	// and healthy: the answer behind /readyz.
	GetReadiness() Readiness
}

// ErrInvalidInput marks a failure caused by what the caller submitted rather
// than by anything wrong on the device. Transports map it to a client error:
// answering 500 to a malformed plan tells an operator the agent broke, and tells
// automation to retry — which it will do forever, since the file will not fix
// itself in the meantime.
//
// Wrap with %w at the point the input is judged; check with errors.Is.
var ErrInvalidInput = errors.New("invalid input")

// ErrNotReady marks a failure the device expects to recover from on its own,
// without anybody changing what they submitted — the clock being behind
// known-good time under the strict clock policy, for instance, which fixes
// itself the moment NTP runs.
//
// It is the mirror image of ErrInvalidInput and exists for the same reason:
// retrying is exactly the right thing to do here, and exactly the wrong thing
// for a signature that will never validate. Transports map it to 503.
var ErrNotReady = errors.New("not ready")

// PlanStatus represents the current state of the deployment plan.
type PlanStatus struct {
	PlanPath string `json:"planPath"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
	// UnknownFields lists keys the applied plan and its recipes carry that this
	// agent does not understand, each as `"lifecycle.run.restart_polciy"
	// (line 6)`. It is not an error: the agent may predate the field, and
	// refusing would strand a device over a recipe newer than its binary. It is
	// here so that a typo — which is the same thing seen from the other side —
	// is visible without reading the agent's logs. A dry-run apply refuses
	// outright instead.
	UnknownFields []string `json:"unknownFields,omitempty"`
	// LastReconcile and LastReconcileResult report the most recent reconcile
	// pass, so a periodic reconcile can be seen working — or seen skipping —
	// without reading the agent's logs. Empty until one has run.
	LastReconcile       string `json:"lastReconcile,omitempty"`
	LastReconcileResult string `json:"lastReconcileResult,omitempty"`
	// LastApply reports the most recent apply that was not a dry run, with its
	// outcome. It is how a controller that lost the reply to an apply learns
	// whether the device rolled back. Kept in memory: an agent restart clears
	// it.
	LastApply  *ApplyReport          `json:"lastApply,omitempty"`
	Components []store.ComponentInfo `json:"components"`
}

// ReconcileResult reports what one reconcile pass did.
type ReconcileResult struct {
	// Skipped is true when the pass deliberately changed nothing.
	Skipped bool `json:"skipped"`
	// Reason says why it was skipped, in words an operator can act on.
	Reason string `json:"reason,omitempty"`
	// Repaired names the components that were not running before the pass and
	// are running after it. This is the number that says whether periodic
	// reconcile is earning its keep: a device that repairs nothing and one that
	// repairs the same component nightly are very different situations.
	Repaired []string `json:"repaired,omitempty"`
	// Duration of the pass, as a Go duration string.
	Duration string `json:"duration"`
}

// GraphInfo represents the dependency graph of the current plan.
type GraphInfo struct {
	Nodes []string            `json:"nodes"`
	Edges map[string][]string `json:"edges"`
	Order []string            `json:"order"`
}

// RestartResult contains the outcome of a component restart operation.
type RestartResult struct {
	Component  string         `json:"component"`
	PID        int            `json:"pid"`
	Dependents map[string]int `json:"dependents"`
	Wait       string         `json:"wait"`
	Timeout    string         `json:"timeout"`
}

// RestartDryResult contains the planned stop/start order for a restart (dry-run).
type RestartDryResult struct {
	StopOrder  []string `json:"stopOrder"`
	StartOrder []string `json:"startOrder"`
}

// ApplyDryResult is the reconcile an apply of a plan would run.
//
// It is a decision taken before anything runs, and one part of it can still
// change: a component in noTouch is kept only if the apply then finds it alive
// and healthy, and is otherwise started afresh.
type ApplyDryResult struct {
	// StopOrder is what would be stopped, dependents first.
	StopOrder []string `json:"stopOrder"`
	// StartOrder is what would be started, dependencies first.
	StartOrder []string `json:"startOrder"`
	// NoTouch is what would be left running as it is, sorted by name.
	NoTouch []string `json:"noTouch"`
}

// SelfUpdateSpec is an instruction to replace the agent's own binary.
//
// It lives here rather than in the agent because adapters have to speak it and
// must not import the agent. It is deliberately not part of CommandHandler: an
// install that never updates itself should not be made to implement it.
type SelfUpdateSpec struct {
	// Version names the new build. It becomes a directory name, the value
	// reported in telemetry, and what a rollback points back at.
	Version string
	// URI is where the binary is fetched from.
	URI string
	// SHA256 is mandatory unless verification was explicitly disabled. An
	// agent binary is the one artifact where "could not check it" must never
	// mean "install it anyway".
	SHA256 string
	// SigURI and CertURI locate the detached signature. Empty means
	// "<URI>.sig" and the device's configured leaf certificate.
	SigURI  string
	CertURI string
}

// Readiness is the agent's answer to "is everything I should run up and
// healthy?". Reason names the first thing that is not, never a component:
// /readyz is unauthenticated, like /healthz.
type Readiness struct {
	Ready  bool
	Reason string
}

// HealthStatus represents the agent health check response.
type HealthStatus struct {
	Status  string `json:"status"`
	Uptime  string `json:"uptime"`
	Closed  bool   `json:"closed"`
	TimeUTC string `json:"time_utc"`
	// ClockTrusted is false when the system clock is behind what the agent can
	// prove has already happened — a device with no RTC, or one whose clock was
	// set back. Signature checks still work (they use the later time), but an
	// operator needs to see this: a fleet running on approximate time is not
	// enforcing certificate expiry the way it looks like it is.
	ClockTrusted bool `json:"clock_trusted"`
	// ClockSource says where the time being used came from: "system",
	// "high-water" (a mark persisted from an earlier run) or "build" (the
	// binary's own build timestamp).
	ClockSource string `json:"clock_source"`
	// AgentVersion and AgentCommit identify the build that is running.
	//
	// They matter most where nobody can log in to look: on a device reachable
	// only outbound, this is the only way to answer "what is deployed here",
	// which is the input to deciding what to upgrade, to knowing whether an
	// upgrade landed at all, and to noticing that a device has been sitting on
	// a withdrawn build for months.
	AgentVersion string `json:"agent_version"`
	AgentCommit  string `json:"agent_commit,omitempty"`
}

// DatasetInfo is what an operator needs to answer "is this device's data
// current?" without reading logs.
type DatasetInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version,omitempty"`
	Published   string `json:"published,omitempty"`
	ManifestURI string `json:"manifestUri,omitempty"`
	Path        string `json:"path,omitempty"`
	LastRefresh string `json:"lastRefresh,omitempty"`
	LastResult  string `json:"lastResult,omitempty"`
	Refresh     string `json:"refresh,omitempty"`
	MaxAge      string `json:"maxAge,omitempty"`
	// AgeSeconds is how old the data is. Stale says it has passed max_age —
	// a scanner working from a six-week-old feed still answers, which is why
	// this is reported rather than left to be inferred.
	AgeSeconds int64 `json:"ageSeconds,omitempty"`
	Stale      bool  `json:"stale"`
	// AgeUnknown is true when the device's clock cannot be trusted, so age
	// cannot be computed. A plausible wrong number would be worse: it would
	// silence the alert that should have fired.
	AgeUnknown bool `json:"ageUnknown,omitempty"`
}

// Registry manages multiple adapters for the agent.
type Registry struct {
	adapters []Adapter
}

// NewRegistry creates a new adapter registry.
func NewRegistry() *Registry {
	return &Registry{
		adapters: make([]Adapter, 0),
	}
}

// Register adds an adapter to the registry.
func (r *Registry) Register(a Adapter) {
	r.adapters = append(r.adapters, a)
}

// StartAll starts all registered adapters.
// Returns the first error encountered, but attempts to start all adapters.
func (r *Registry) StartAll(ctx context.Context) error {
	var firstErr error
	for _, a := range r.adapters {
		if err := a.Start(ctx); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// StopAll stops all registered adapters in reverse order.
func (r *Registry) StopAll(ctx context.Context) error {
	var firstErr error
	// Stop in reverse order (LIFO)
	for i := len(r.adapters) - 1; i >= 0; i-- {
		if err := r.adapters[i].Stop(ctx); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// List returns the names of all registered adapters.
func (r *Registry) List() []string {
	names := make([]string, len(r.adapters))
	for i, a := range r.adapters {
		names[i] = a.Name()
	}
	return names
}
