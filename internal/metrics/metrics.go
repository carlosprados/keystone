package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	once           sync.Once
	componentState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "state",
			Help:      "Component state gauge (1 for current state).",
		},
		[]string{"name", "state"},
	)
	componentStateHealth = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "state_health",
			Help:      "Component state with health label (1 when active).",
		},
		[]string{"name", "state", "health"},
	)
	componentRestarts = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "restarts_total",
			Help:      "Number of restarts for the component.",
		},
		[]string{"name"},
	)
	componentInfo = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "info",
			Help:      "Always 1: the version the plan in force runs, per component.",
		},
		[]string{"name", "version"},
	)
	componentRetained = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "retained",
			Help:      "Always 1: an earlier version kept on the device besides the one the plan in force runs (--keep-versions).",
		},
		[]string{"name", "version"},
	)
	componentHealthy = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "component",
			Name:      "healthy",
			Help:      "Component health (1 healthy, 0 unhealthy).",
		},
		[]string{"name"},
	)
	reconcileTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "reconcile",
			Name:      "total",
			Help:      "Reconcile passes by outcome (ok, skipped, failed).",
		},
		[]string{"result"},
	)
	reconcileDuration = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Namespace: "keystone",
			Subsystem: "reconcile",
			Name:      "duration_seconds",
			Help:      "Duration of a reconcile pass.",
			Buckets:   prometheus.DefBuckets,
		},
	)
	// reconcileRepairs is the counter that answers whether periodic reconcile
	// is worth its cost on this device: a component that is repaired every
	// night is a component with a problem nobody has looked at.
	reconcileRepairs = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "reconcile",
			Name:      "repairs_total",
			Help:      "Components brought back to running by a reconcile pass.",
		},
		[]string{"component"},
	)
	// clockTrusted is worth alerting on: a device verifying certificates against
	// an approximate time is not enforcing expiry the way its configuration
	// suggests, and nothing else about it looks wrong.
	clockTrusted = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "clock",
			Name:      "trusted",
			Help:      "1 when the system clock is at least as late as the agent's own evidence, 0 when it is behind it.",
		},
	)
	// mqttIdentityRejected is worth alerting on: the device keeps running
	// what it has, but nothing can reach it until someone replaces or
	// reinstates its credential.
	mqttConnected = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "mqtt",
			Name:      "connected",
			Help:      "1 while the MQTT control plane is connected.",
		},
	)
	mqttIdentityRejected = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "mqtt",
			Name:      "identity_rejected",
			Help:      "1 when the broker refused this device's credential at the last attempt (CONNACK 4 or 5).",
		},
	)
	datasetAge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "dataset",
			Name:      "age_seconds",
			Help:      "How old the active dataset is, from its signed publication time. Absent when the clock cannot be trusted.",
		},
		[]string{"name"},
	)
	datasetStale = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "dataset",
			Name:      "stale",
			Help:      "1 when the active dataset is older than its max_age.",
		},
		[]string{"name"},
	)
	datasetActivations = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "dataset",
			Name:      "activations_total",
			Help:      "Dataset version activations by outcome (ok, rolled-back, failed).",
		},
		[]string{"name", "result"},
	)
	datasetDeltas = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "dataset",
			Name:      "deltas_total",
			Help:      "New dataset versions declaring a delta, by how they were installed (applied, fallback).",
		},
		[]string{"name", "result"},
	)
	containerHostAccess = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "container",
			Name:      "host_access_total",
			Help:      "Container components reaching into the host (privileged, host network, a host-control bind mount) at an apply, by outcome (allowed, refused).",
		},
		[]string{"outcome"},
	)
	datasetRefreshes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "keystone",
			Subsystem: "dataset",
			Name:      "refreshes_total",
			Help:      "Refresh attempts by outcome (updated, unchanged, failed).",
		},
		[]string{"name", "result"},
	)
	reconcileLast = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "keystone",
			Subsystem: "reconcile",
			Name:      "last_timestamp_seconds",
			Help:      "Unix timestamp of the last reconcile pass, whatever its outcome.",
		},
	)
)

// initRegistry registers metrics once.
func init() {
	once.Do(func() {
		prometheus.MustRegister(
			componentState, componentStateHealth, componentRestarts, componentHealthy, componentInfo, componentRetained,
			reconcileTotal, reconcileDuration, reconcileRepairs, reconcileLast,
			clockTrusted, mqttConnected, mqttIdentityRejected, datasetAge, datasetStale, datasetActivations, datasetRefreshes, datasetDeltas, containerHostAccess,
		)
	})
}

// ObserveComponentState sets the gauge for the given component's current state to 1.
// In a richer implementation we would set 0 for other states too.
func ObserveComponentState(name, state string) {
	componentState.WithLabelValues(name, state).Set(1)
}

func ObserveComponentStateWithHealth(name, state, health string) {
	if health == "" {
		health = "unknown"
	}
	componentStateHealth.WithLabelValues(name, state, health).Set(1)
}

// ObserveReconcile records one reconcile pass: its outcome ("ok", "skipped" or
// "failed"), how long it took, and which components it brought back.
func ObserveReconcile(result string, d time.Duration, repaired []string) {
	reconcileTotal.WithLabelValues(result).Inc()
	reconcileDuration.Observe(d.Seconds())
	reconcileLast.SetToCurrentTime()
	for _, name := range repaired {
		reconcileRepairs.WithLabelValues(name).Inc()
	}
}

// SetDatasetAge publishes how old a dataset is and whether that is too old.
func SetDatasetAge(name string, ageSeconds float64, stale bool) {
	datasetAge.WithLabelValues(name).Set(ageSeconds)
	if stale {
		datasetStale.WithLabelValues(name).Set(1)
		return
	}
	datasetStale.WithLabelValues(name).Set(0)
}

// ClearDatasetAge withdraws the age series for a dataset whose age cannot be
// computed, so nothing alerts on a number that would be made up.
func ClearDatasetAge(name string) {
	datasetAge.DeleteLabelValues(name)
	datasetStale.DeleteLabelValues(name)
}

// ObserveDatasetActivation records a version switch.
func ObserveDatasetActivation(name, result string) {
	datasetActivations.WithLabelValues(name, result).Inc()
}

// ObserveDatasetDelta records whether a version that declared a delta was
// installed from it (applied) or downloaded whole (fallback). A dataset that
// always falls back is paying full price for a delta nobody receives.
func ObserveDatasetDelta(name, result string) {
	datasetDeltas.WithLabelValues(name, result).Inc()
}

// ObserveDatasetRefresh records a refresh attempt.
func ObserveDatasetRefresh(name, result string) {
	datasetRefreshes.WithLabelValues(name, result).Inc()
}

// SetClockTrusted publishes whether the system clock can be believed.
func SetClockTrusted(trusted bool) {
	if trusted {
		clockTrusted.Set(1)
		return
	}
	clockTrusted.Set(0)
}

// SetComponentVersions replaces keystone_component_info with the versions of
// the plan just applied, component name to version. A component no longer in
// the plan, or the version it ran before, leaves the metric with it.
func SetComponentVersions(versions map[string]string) {
	componentInfo.Reset()
	for name, version := range versions {
		componentInfo.WithLabelValues(name, version).Set(1)
	}
}

// SetRetainedVersions replaces keystone_component_retained with the earlier
// versions kept of each component, component name to versions.
func SetRetainedVersions(retained map[string][]string) {
	componentRetained.Reset()
	for name, versions := range retained {
		for _, v := range versions {
			componentRetained.WithLabelValues(name, v).Set(1)
		}
	}
}

func IncRestarts(name string) { componentRestarts.WithLabelValues(name).Inc() }
func SetHealthy(name string, healthy bool) {
	if healthy {
		componentHealthy.WithLabelValues(name).Set(1)
	} else {
		componentHealthy.WithLabelValues(name).Set(0)
	}
}

// SetMQTTState records the MQTT control plane's connection state.
func SetMQTTState(connected, identityRejected bool) {
	mqttConnected.Set(b2f(connected))
	mqttIdentityRejected.Set(b2f(identityRejected))
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ObserveContainerHostAccess counts a container component that reaches into
// the host, by what the policy did with it.
func ObserveContainerHostAccess(outcome string) {
	containerHostAccess.WithLabelValues(outcome).Inc()
}
