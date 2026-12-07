package agent

import "time"

// reloadPoll is how often the reload verdict looks at the probe count.
var reloadPoll = 200 * time.Millisecond

// probeCount is how many health probes have reported for a component since the
// agent started, and what the last one said.
type probeCount struct {
	n  uint64
	ok bool
}

// recordProbe notes one health probe result. The runners report every probe,
// one at a time, so a count taken at some moment says which results are later:
// the first result after it may come from a probe already running, the second
// comes from a probe that started after it.
func (a *Agent) recordProbe(name string, ok bool) {
	a.probesMu.Lock()
	defer a.probesMu.Unlock()
	if a.probes == nil {
		a.probes = make(map[string]probeCount)
	}
	p := a.probes[name]
	a.probes[name] = probeCount{n: p.n + 1, ok: ok}
}

func (a *Agent) probesOf(name string) probeCount {
	a.probesMu.Lock()
	defer a.probesMu.Unlock()
	return a.probes[name]
}
