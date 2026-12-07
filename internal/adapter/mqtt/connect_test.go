package mqtt

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// stepSleeps replaces the connection loop's waits: each one is reported on
// the returned channel and lasts until the test sends on release.
func stepSleeps(t *testing.T) (waits chan time.Duration, release chan struct{}) {
	t.Helper()
	waits, release = make(chan time.Duration, 8), make(chan struct{})
	old := connectSleep
	connectSleep = func(ctx context.Context, d time.Duration) error {
		waits <- d
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() { connectSleep = old })
	return waits, release
}

func fixJitter(t *testing.T, f float64) {
	t.Helper()
	old := jitterFloat
	jitterFloat = func() float64 { return f }
	t.Cleanup(func() { jitterFloat = old })
}

func startAgainst(t *testing.T, broker string) *Adapter {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Broker, cfg.Tenant, cfg.DeviceID = broker, "acme", "pi-1"
	cfg.Username, cfg.Password = "pi-1", "token"
	cfg.PublishStateInterval, cfg.PublishHealthInterval = 0, 0
	cfg.LWTEnabled = false
	a := New(cfg, plainHandler{})
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	return a
}

func nextWait(t *testing.T, waits chan time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-waits:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("the connection loop never waited")
		return 0
	}
}

func nextLogin(t *testing.T, logins chan login) {
	t.Helper()
	select {
	case <-logins:
	case <-time.After(10 * time.Second):
		t.Fatal("no connection attempt")
	}
}

// TestARefusedIdentityIsShownAndRetriedSlowly: a broker refusing the
// credential (CONNACK 5, as for a revoked token) is not an outage. It used
// to be retried like one, at most every five minutes and forever, with
// nothing on the device saying why it was unreachable.
func TestARefusedIdentityIsShownAndRetriedSlowly(t *testing.T) {
	waits, release := stepSleeps(t)
	fixJitter(t, 0)
	var rc atomic.Int32
	rc.Store(5)
	broker, logins, _ := loginBrokerRC(t, &rc)
	a := startAgainst(t, broker)

	nextLogin(t, logins)
	if d := nextWait(t, waits); d < rejectedRetry/2 {
		t.Fatalf("after a refused identity the next attempt is in %s, want at least %s", d, rejectedRetry/2)
	}
	if !a.IdentityRejected() {
		t.Fatal("the refusal is not visible in the adapter's state")
	}

	// The credential is reinstated: the next attempt connects and the
	// state clears.
	rc.Store(0)
	release <- struct{}{}
	nextLogin(t, logins)
	deadline := time.Now().Add(5 * time.Second)
	for a.IdentityRejected() || !a.Connected() {
		if time.Now().After(deadline) {
			t.Fatalf("not connected after the credential was accepted (rejected=%v)", a.IdentityRejected())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAFleetDoesNotReconnectInStep: every device that loses a working
// connection to the same broker restart waits a different time before
// reconnecting, drawn from a window, instead of all coming back at once.
func TestAFleetDoesNotReconnectInStep(t *testing.T) {
	waits, release := stepSleeps(t)
	fixJitter(t, 0.37)
	// The loop reads the clock when a connection is made and again when it
	// is lost: the second reading comes a stable connection's length later.
	t0 := time.Now()
	var reads atomic.Int32
	old := connectNow
	connectNow = func() time.Time {
		if reads.Add(1)%2 == 0 {
			return t0.Add(stableConnection)
		}
		return t0
	}
	t.Cleanup(func() { connectNow = old })

	broker, logins, drop := loginBroker(t)
	startAgainst(t, broker)
	nextLogin(t, logins)

	drop <- struct{}{}
	want := time.Duration(0.37 * float64(reconnectSpread))
	if d := nextWait(t, waits); d != want {
		t.Fatalf("waited %s before reconnecting, want %s: a share of the %s window drawn at random", d, want, reconnectSpread)
	}
	release <- struct{}{}
	nextLogin(t, logins)
}

// TestAConnectionThatDropsAtOnceBacksOff: a connection lost straight after
// it was made, as when another client takes the same client ID, counts as a
// failure; reconnecting at once would make the two evict each other in a
// tight loop.
func TestAConnectionThatDropsAtOnceBacksOff(t *testing.T) {
	waits, release := stepSleeps(t)
	fixJitter(t, 1)
	now := time.Now()
	old := connectNow
	connectNow = func() time.Time { return now } // no time passes
	t.Cleanup(func() { connectNow = old })

	broker, logins, drop := loginBroker(t)
	startAgainst(t, broker)
	var got []time.Duration
	for i := 0; i < 3; i++ {
		nextLogin(t, logins)
		drop <- struct{}{}
		got = append(got, nextWait(t, waits))
		release <- struct{}{}
	}
	if !(got[0] >= backoffBase && got[1] > got[0] && got[2] > got[1]) {
		t.Fatalf("waits after connections that dropped at once: %v, want growing from %s", got, backoffBase)
	}
}

func TestBackoffDelayIsBoundedAndSpread(t *testing.T) {
	max := 5 * time.Minute
	fixJitter(t, 0)
	if d := backoffDelay(0, max); d != backoffBase/2 {
		t.Fatalf("first wait with no jitter = %s, want %s", d, backoffBase/2)
	}
	if d := backoffDelay(30, max); d != max/2 {
		t.Fatalf("lowest wait at the cap = %s, want %s", d, max/2)
	}
	fixJitter(t, 0.999)
	if d := backoffDelay(30, max); d > max {
		t.Fatalf("wait at the cap = %s, over %s", d, max)
	}
}
