package agent

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/dataset"
	"github.com/carlosprados/keystone/internal/store"
)

func reloadAgent(t *testing.T) *Agent {
	t.Helper()
	old := reloadPoll
	reloadPoll = 5 * time.Millisecond
	t.Cleanup(func() { reloadPoll = old })
	return observeAgent(store.ComponentInfo{Name: "svc", State: "running", PID: os.Getpid()})
}

func reloadBinding(grace, probeWait time.Duration) datasetBinding {
	return datasetBinding{component: "svc", reload: dataset.ReloadPlan{Signal: "HUP", Grace: grace}, probeWait: probeWait}
}

// verdictAfter reloads with the probe history given, then runs the probes in
// after (one every 20 ms) while the verdict is taken.
func verdictAfter(a *Agent, b datasetBinding, before []bool, after []bool) (bool, string) {
	for _, ok := range before {
		a.recordProbe("svc", ok)
	}
	reloaded := a.probesOf("svc")
	go func() {
		for _, ok := range after {
			time.Sleep(20 * time.Millisecond)
			a.recordProbe("svc", ok)
		}
	}()
	return a.componentSurvivedReload(b, reloaded)
}

// TestReloadVerdictIgnoresTheHealthFromBeforeTheReload is #119: a component
// healthy before the reload passed at once, on the probe taken with the old
// data, so a dataset that broke it on its next probe was kept.
func TestReloadVerdictIgnoresTheHealthFromBeforeTheReload(t *testing.T) {
	a := reloadAgent(t)
	// The first result after the reload may be a probe that was already
	// running: it says healthy, and only the next one sees the new data.
	ok, why := verdictAfter(a, reloadBinding(2*time.Second, 0), []bool{true, true}, []bool{true, false})
	if ok || !strings.Contains(why, "unhealthy") {
		t.Fatalf("verdict = %v (%q), want a rollback: the first probe that started after the reload failed", ok, why)
	}
}

func TestReloadVerdictKeepsAComponentThatStaysHealthy(t *testing.T) {
	a := reloadAgent(t)
	if ok, why := verdictAfter(a, reloadBinding(2*time.Second, 0), []bool{true}, []bool{true, true}); !ok {
		t.Fatalf("a component healthy after the reload was rolled back: %s", why)
	}
}

// TestReloadVerdictNeedsAProbeThatStartedAfterTheReload: one result after the
// reload is not enough, since its probe may have started before it.
func TestReloadVerdictNeedsAProbeThatStartedAfterTheReload(t *testing.T) {
	a := reloadAgent(t)
	ok, why := verdictAfter(a, reloadBinding(200*time.Millisecond, 0), []bool{true}, []bool{true})
	if ok || !strings.Contains(why, "no health probe") {
		t.Fatalf("verdict = %v (%q), want no verdict from a single result", ok, why)
	}
}

// TestReloadVerdictWaitsForTheProbeEvenWithAShortGrace: a grace period
// shorter than two probe intervals would otherwise roll back good reloads.
func TestReloadVerdictWaitsForTheProbeEvenWithAShortGrace(t *testing.T) {
	a := reloadAgent(t)
	if ok, why := verdictAfter(a, reloadBinding(10*time.Millisecond, 2*time.Second), []bool{true}, []bool{true, true}); !ok {
		t.Fatalf("a good reload was rolled back because grace was shorter than the probe interval: %s", why)
	}
}

// TestReloadVerdictWithAHealthCheckThatHasNotReportedYet: a declared health
// check is waited for even if no probe had reported before the reload.
func TestReloadVerdictWithAHealthCheckThatHasNotReportedYet(t *testing.T) {
	a := reloadAgent(t)
	ok, why := verdictAfter(a, reloadBinding(2*time.Second, 2*time.Second), nil, []bool{true, false})
	if ok {
		t.Fatalf("verdict = ok (%q), want the failing probe after the reload to count", why)
	}
}
