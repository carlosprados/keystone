package agent

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/carlosprados/keystone/internal/recipe"
)

// stablePoll is how often the observation window looks at the components.
// A variable so tests can shorten it.
var stablePoll = 250 * time.Millisecond

// stableFor parses [lifecycle.run.health].stable_for. Zero means the recipe
// asks for no observation.
func stableFor(r *recipe.Recipe) (time.Duration, error) {
	v := strings.TrimSpace(r.Lifecycle.Run.Health.StableFor)
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("health.stable_for: %w", err)
	}
	if d < 0 {
		return 0, fmt.Errorf("health.stable_for must not be negative, got %s", v)
	}
	return d, nil
}

// stableWatch is one component an apply started and must keep watching.
type stableWatch struct {
	name   string
	window time.Duration
	// hasHealth: the recipe declares a health check, so a verdict exists and
	// must end the window healthy. Without one, staying up is all there is.
	hasHealth bool
	// patience is how long a health check may keep failing before it counts:
	// the same interval × failure_threshold the runner allows before acting on
	// it. One failed probe flips last_health, and that alone must not roll a
	// plan back.
	patience time.Duration
}

func newStableWatch(name string, r *recipe.Recipe) (stableWatch, bool) {
	window, err := stableFor(r)
	if err != nil || window == 0 {
		return stableWatch{}, false
	}
	hc := buildHealthConfig(r)
	w := stableWatch{name: name, window: window, hasHealth: hc.Configured()}
	if w.hasHealth {
		interval := hc.Interval
		if interval <= 0 {
			interval = 10 * time.Second
		}
		threshold := hc.FailureThreshold
		if threshold <= 0 {
			threshold = 3
		}
		w.patience = interval * time.Duration(threshold)
	}
	return w, true
}

// observeStable watches the components an apply started, each for its own
// window, and returns an error naming the first one that did not stay up. The
// apply treats that error like any other startup failure, so it rolls back.
//
// A component fails its window when it vanishes, reaches failed or stopped,
// its process dies, it is restarted (by its restart policy, after a crash or a
// failed health check), it stays unhealthy for longer than its health check's
// own patience, or it reaches the end of the window not healthy.
func (a *Agent) observeStable(ctx context.Context, watches []stableWatch) error {
	if len(watches) == 0 {
		return nil
	}
	type baseline struct {
		restarts       int
		pid            int
		unhealthySince time.Time
		done           bool
	}
	start := time.Now()
	base := make([]baseline, len(watches))
	var longest time.Duration
	names := make([]string, 0, len(watches))
	for i, w := range watches {
		if ci, ok := a.comps.Get(w.name); ok {
			base[i] = baseline{restarts: ci.Restarts, pid: ci.PID}
		}
		if w.window > longest {
			longest = w.window
		}
		names = append(names, fmt.Sprintf("%s=%s", w.name, w.window))
	}
	log.Printf("[agent] observing %v before the apply counts as a success", names)

	tick := time.NewTicker(stablePoll)
	defer tick.Stop()
	for {
		now := time.Now()
		pending := false
		for i, w := range watches {
			b := &base[i]
			if b.done {
				continue
			}
			ci, ok := a.comps.Get(w.name)
			if !ok {
				return fmt.Errorf("component %s vanished while being observed", w.name)
			}
			switch {
			case ci.State == "failed" || ci.State == "stopped":
				return fmt.Errorf("component %s reached %s %s after starting, inside its stable_for of %s", w.name, ci.State, now.Sub(start).Round(time.Second), w.window)
			case ci.PID > 0 && !processAlive(ci.PID):
				return fmt.Errorf("component %s died %s after starting, inside its stable_for of %s", w.name, now.Sub(start).Round(time.Second), w.window)
			case ci.Restarts > b.restarts || (b.pid > 0 && ci.PID > 0 && ci.PID != b.pid):
				return fmt.Errorf("component %s was restarted %s after starting, inside its stable_for of %s", w.name, now.Sub(start).Round(time.Second), w.window)
			}
			if w.hasHealth {
				if ci.LastHealth == "unhealthy" {
					if b.unhealthySince.IsZero() {
						b.unhealthySince = now
					}
					if now.Sub(b.unhealthySince) >= w.patience {
						return fmt.Errorf("component %s stayed unhealthy for %s, inside its stable_for of %s", w.name, w.patience, w.window)
					}
				} else {
					b.unhealthySince = time.Time{}
				}
			}
			if now.Sub(start) >= w.window {
				if w.hasHealth && ci.LastHealth != "healthy" {
					return fmt.Errorf("component %s ended its stable_for of %s %s, not healthy", w.name, w.window, ci.LastHealth)
				}
				b.done = true
				continue
			}
			pending = true
		}
		if !pending {
			log.Printf("[agent] every observed component stayed up for its stable_for (longest %s)", longest)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
