package agent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/recipe"
	"github.com/carlosprados/keystone/internal/store"
)

func fastStablePoll(t *testing.T) {
	t.Helper()
	old := stablePoll
	stablePoll = 10 * time.Millisecond
	t.Cleanup(func() { stablePoll = old })
}

func observeAgent(ci store.ComponentInfo) *Agent {
	a := &Agent{comps: store.NewMemoryStore()}
	a.comps.Upsert(ci)
	return a
}

func TestStableForParsing(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false},
		{"90s", 90 * time.Second, false},
		{"soon", 0, true},
		{"-1s", 0, true},
	} {
		r := &recipe.Recipe{}
		r.Lifecycle.Run.Health.StableFor = tc.in
		got, err := stableFor(r)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("stableFor(%q) = %v, %v; want %v, err=%v", tc.in, got, err, tc.want, tc.wantErr)
		}
		if tc.wantErr {
			if err := validateRunShape(r); err == nil {
				t.Errorf("validateRunShape accepted stable_for = %q", tc.in)
			}
		}
	}
}

func TestObserveStableHealthyPasses(t *testing.T) {
	fastStablePoll(t)
	a := observeAgent(store.ComponentInfo{Name: "svc", State: "running", LastHealth: "healthy"})
	w := stableWatch{name: "svc", window: 100 * time.Millisecond, hasHealth: true, patience: time.Second}
	if err := a.observeStable(context.Background(), []stableWatch{w}); err != nil {
		t.Fatalf("a component that stayed healthy failed its window: %v", err)
	}
}

// One failed probe flips last_health. Shorter than the check's own patience it
// is noise, and rolling a plan back over it would make stable_for unusable.
func TestObserveStableToleratesABlip(t *testing.T) {
	fastStablePoll(t)
	a := observeAgent(store.ComponentInfo{Name: "svc", State: "running", LastHealth: "unhealthy"})
	go func() {
		time.Sleep(50 * time.Millisecond)
		a.comps.Upsert(store.ComponentInfo{Name: "svc", LastHealth: "healthy"})
	}()
	w := stableWatch{name: "svc", window: 200 * time.Millisecond, hasHealth: true, patience: 150 * time.Millisecond}
	if err := a.observeStable(context.Background(), []stableWatch{w}); err != nil {
		t.Fatalf("a blip shorter than the patience failed the window: %v", err)
	}
}

func TestObserveStableFailures(t *testing.T) {
	fastStablePoll(t)
	for _, tc := range []struct {
		name   string
		start  store.ComponentInfo
		change *store.ComponentInfo
		health bool
		want   string
	}{
		{
			name:   "stays unhealthy past the patience",
			start:  store.ComponentInfo{Name: "svc", State: "running", LastHealth: "healthy"},
			change: &store.ComponentInfo{Name: "svc", LastHealth: "unhealthy"},
			health: true,
			want:   "stayed unhealthy",
		},
		{
			name:   "restarted by its policy",
			start:  store.ComponentInfo{Name: "svc", State: "running", LastHealth: "healthy"},
			change: &store.ComponentInfo{Name: "svc", Restarts: 1},
			health: true,
			want:   "was restarted",
		},
		{
			name:   "failed, with no health check",
			start:  store.ComponentInfo{Name: "svc", State: "running"},
			change: &store.ComponentInfo{Name: "svc", State: "failed"},
			want:   "reached failed",
		},
		{
			name:   "never became healthy again by the end",
			start:  store.ComponentInfo{Name: "svc", State: "running", LastHealth: "unknown"},
			health: true,
			want:   "not healthy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := observeAgent(tc.start)
			if tc.change != nil {
				go func() {
					time.Sleep(30 * time.Millisecond)
					a.comps.Upsert(*tc.change)
				}()
			}
			w := stableWatch{name: "svc", window: 300 * time.Millisecond, hasHealth: tc.health, patience: 60 * time.Millisecond}
			err := a.observeStable(context.Background(), []stableWatch{w})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// TestStableForRollsBackABuildThatBreaksAfterReady is the case the field exists
// for, end to end: the new build passes its first probe, so readiness alone
// would keep it, then breaks a moment later. With stable_for the apply must
// fail, roll back, say so in its outcome, and leave the previous build running.
func TestStableForRollsBackABuildThatBreaksAfterReady(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	fastStablePoll(t)

	dir := t.TempDir()
	chdir(t, dir)

	// The health check reads a marker file the component creates; the bad
	// build removes it a second after starting.
	recipeFor := func(version, script string) string {
		marker := filepath.Join(dir, "ok-"+version)
		p := filepath.Join(dir, "svc-"+version+".recipe.toml")
		writeFile(t, p, `
[metadata]
name = "com.example.svc"
version = "`+version+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "touch `+marker+`; `+script+` exec sleep 60"]

[lifecycle.run.health]
check = "cmd:test -f `+marker+`"
interval = "200ms"
timeout = "1s"
failure_threshold = 2
stable_for = "3s"
`)
		return p
	}
	plan := func(name, recipePath string) string {
		p := filepath.Join(dir, name+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+recipePath+"\"\n")
		return p
	}
	goodPlan := plan("good", recipeFor("1.0.0", ""))
	badPlan := plan("bad", recipeFor("2.0.0", "(sleep 1; rm -f "+filepath.Join(dir, "ok-2.0.0")+") &"))

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	if err := a.ApplyPlan(goodPlan, false); err != nil {
		t.Fatalf("the good build failed its own window: %v", err)
	}
	if got := a.GetPlanStatus().LastApply; got == nil || got.Outcome != adapter.OutcomeApplied {
		t.Fatalf("lastApply after a good apply = %+v, want applied", got)
	}

	err := a.ApplyPlan(badPlan, false)
	if got := adapter.OutcomeOf(err); got != adapter.OutcomeRolledBack {
		t.Fatalf("outcome = %q (err %v), want rolled_back", got, err)
	}
	var ae *adapter.ApplyError
	if !errors.As(err, &ae) || !strings.Contains(err.Error(), "stayed unhealthy") {
		t.Fatalf("err = %v, want it to name the unhealthy window", err)
	}

	st := a.GetPlanStatus()
	if st.LastApply == nil || st.LastApply.Outcome != adapter.OutcomeRolledBack {
		t.Fatalf("lastApply = %+v, want rolled_back", st.LastApply)
	}
	if st.PlanPath != goodPlan || st.Status != "running" {
		t.Fatalf("after the rollback plan=%s status=%s, want the good plan running", st.PlanPath, st.Status)
	}
	ci, _ := a.comps.Get("svc")
	if ci.Version != "1.0.0" {
		t.Fatalf("svc runs version %s after the rollback, want 1.0.0", ci.Version)
	}
}
