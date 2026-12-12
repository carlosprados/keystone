package agent

import (
	"path/filepath"
	"testing"

	"github.com/carlosprados/keystone/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

// TestReadinessFollowsThePlanAndItsComponents: not ready while an apply runs
// or after one failed, or while a component is failed, in transit or
// unhealthy; ready with nothing to run, and when a component stopped on its
// own, as a finished one-shot job does.
func TestReadinessFollowsThePlanAndItsComponents(t *testing.T) {
	chdir(t, t.TempDir())
	for _, tc := range []struct {
		name   string
		plan   string
		comp   *store.ComponentInfo
		ready  bool
		reason string
	}{
		{name: "no plan", ready: true},
		{name: "plan stopped", plan: "stopped", ready: true},
		{name: "applying", plan: "applying", reason: "a plan is being applied"},
		{name: "apply failed", plan: "failed", reason: "the last apply failed"},
		{name: "all up", plan: "running", comp: &store.ComponentInfo{Name: "api", State: "running", LastHealth: "healthy"}, ready: true},
		{name: "job finished", plan: "running", comp: &store.ComponentInfo{Name: "job", State: "stopped"}, ready: true},
		{name: "component failed", plan: "running", comp: &store.ComponentInfo{Name: "api", State: "failed"}, reason: "a component is failed"},
		{name: "component starting", plan: "running", comp: &store.ComponentInfo{Name: "api", State: "starting"}, reason: "a component is starting"},
		{name: "component unhealthy", plan: "running", comp: &store.ComponentInfo{Name: "api", State: "running", LastHealth: "unhealthy"}, reason: "a component is unhealthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Options{InsecureSkipVerify: true})
			t.Cleanup(func() { _ = a.Close() })
			a.mu.Lock()
			a.planStatus = tc.plan
			a.mu.Unlock()
			if tc.comp != nil {
				a.comps.Replace(*tc.comp)
			}
			got := a.GetReadiness()
			if got.Ready != tc.ready || got.Reason != tc.reason {
				t.Errorf("got %+v, want ready=%v reason=%q", got, tc.ready, tc.reason)
			}
		})
	}

	a := New(Options{InsecureSkipVerify: true})
	_ = a.Close()
	if got := a.GetReadiness(); got.Ready {
		t.Errorf("a closed agent reports ready")
	}
}

// TestAnApplyPublishesTheVersionsItRuns: after an apply the agent is ready and
// keystone_component_info names the version it runs; an update replaces the
// series rather than adding one, so a dashboard never sees two versions of one
// component.
func TestAnApplyPublishesTheVersionsItRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	dir := t.TempDir()
	chdir(t, dir)
	planFor := func(version string) string {
		r := filepath.Join(dir, "svc-"+version+".recipe.toml")
		writeFile(t, r, `
[metadata]
name = "com.example.svc"
version = "`+version+`"

[lifecycle.run]
type = "process"
restart_policy = "never"

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "exec sleep 60"]
`)
		p := filepath.Join(dir, "plan-"+version+".toml")
		writeFile(t, p, "[[components]]\nname = \"svc\"\nrecipe = \""+r+"\"\n")
		return p
	}
	versions := func() map[string]string {
		got := map[string]string{}
		mfs, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, mf := range mfs {
			if mf.GetName() != "keystone_component_info" {
				continue
			}
			for _, m := range mf.GetMetric() {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if _, dup := got[labels["name"]]; dup {
					t.Errorf("two series for %s", labels["name"])
				}
				got[labels["name"]] = labels["version"]
			}
		}
		return got
	}

	a := New(Options{InsecureSkipVerify: true})
	t.Cleanup(func() { _ = a.Close() })

	for _, v := range []string{"1.0.0", "2.0.0"} {
		if err := a.ApplyPlan(planFor(v), false); err != nil {
			t.Fatalf("apply %s: %v", v, err)
		}
		if rd := a.GetReadiness(); !rd.Ready {
			t.Errorf("after applying %s: not ready: %s", v, rd.Reason)
		}
		if got := versions(); len(got) != 1 || got["svc"] != v {
			t.Errorf("after applying %s: keystone_component_info = %v, want only svc=%s", v, got, v)
		}
	}
}
