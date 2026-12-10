package mqtt

import (
	"context"
	"log"
	"math/rand/v2"
	"time"

	"github.com/carlosprados/keystone/internal/metrics"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

// The agent keeps its own connection loop instead of paho's: paho's retries
// carry no jitter, so a fleet that loses its broker at once comes back at once
// and stays in step on every retry after; and they never say how an attempt
// ended, so a broker refusing the device's identity looked like any other
// outage and was retried at the same pace, forever.
const (
	// reconnectSpread is the window the first reconnect after losing a
	// working connection is spread over. It is what turns a broker restart
	// into a ramp instead of every device reconnecting in the same second.
	reconnectSpread = 10 * time.Second
	// backoffBase is the first wait after a failed attempt; it doubles per
	// failure up to Config.MaxReconnectWait.
	backoffBase = 2 * time.Second
	// rejectedRetry is the pace after the broker refused the identity. It
	// will not change on its own; someone has to replace or reinstate the
	// credential, and the agent picks that up at its next attempt.
	rejectedRetry = 15 * time.Minute
	// stableConnection is how long a connection has to last to count as
	// working. One dropped sooner, as when another client takes over the
	// same client ID, counts as a failed attempt and backs off.
	stableConnection = time.Minute
)

// connectionCheck is how often a connection the loop believes up is checked
// against the client's own view. paho reports a loss through its
// ConnectionLost handler only, and skips the handler when the connection
// drops in the instant between the CONNACK and paho marking itself
// connected: Connect succeeds, the connection is already gone, and no one
// says so. Waiting for the handler alone left the agent disconnected until
// it was restarted.
var connectionCheck = 2 * time.Second

// connState is what the connection loop knows about the broker.
type connState int

const (
	stateConnecting connState = iota
	stateConnected
	stateIdentityRejected
)

// Test seams.
var (
	connectSleep = sleepCtx
	jitterFloat  = rand.Float64
	connectNow   = time.Now
)

// backoffDelay is the wait after the n-th consecutive failure (n from 0):
// base·2ⁿ capped at max, then drawn from its upper half, so devices spread
// out but none retries sooner than half the nominal wait.
func backoffDelay(n int, max time.Duration) time.Duration {
	d := backoffBase
	for i := 0; i < n && d < max; i++ {
		d *= 2
	}
	d = min(d, max)
	return d/2 + time.Duration(jitterFloat()*float64(d/2))
}

// identityRejected says whether a CONNACK refused the credential itself
// (MQTT 3.1.1 return codes 4 and 5) rather than the broker being unavailable.
func identityRejected(rc byte) bool {
	return rc == packets.ErrRefusedBadUsernameOrPassword || rc == packets.ErrRefusedNotAuthorised
}

// keepConnected connects and, once connected, reconnects whenever the
// connection is lost, until ctx ends.
func (a *Adapter) keepConnected(ctx context.Context, client pahomqtt.Client) {
	defer a.wg.Done()
	failures := 0
	for first := true; ; first = false {
		tok := client.Connect()
		select {
		case <-tok.Done():
		case <-ctx.Done():
			return
		}
		var wait time.Duration
		if err := tok.Error(); err == nil {
			a.setState(stateConnected)
			since := connectNow()
			if !a.waitForLoss(ctx, client) {
				return
			}
			if !a.cfg.AutoReconnect {
				return
			}
			a.setState(stateConnecting)
			if connectNow().Sub(since) < stableConnection {
				wait = backoffDelay(failures, a.cfg.MaxReconnectWait)
				failures++
			} else {
				failures = 0
				wait = time.Duration(jitterFloat() * float64(reconnectSpread))
			}
		} else if rc := tok.(*pahomqtt.ConnectToken).ReturnCode(); identityRejected(rc) {
			if a.setState(stateIdentityRejected) {
				log.Printf("[mqtt] ERROR the broker refused this device's identity (%v): the credential is wrong, revoked or not allowed. "+
					"Retrying only every %s; replace or reinstate the credential and the next attempt uses it", err, rejectedRetry)
			} else {
				log.Printf("[mqtt] identity still refused (%v)", err)
			}
			wait = rejectedRetry/2 + time.Duration(jitterFloat()*float64(rejectedRetry/2))
		} else {
			a.setState(stateConnecting)
			wait = backoffDelay(failures, a.cfg.MaxReconnectWait)
			failures++
			if first {
				log.Printf("[mqtt] WARNING connecting to %s failed (%v); retrying in the background with backoff. The agent keeps supervising its components meanwhile", a.cfg.Broker, err)
			} else {
				log.Printf("[mqtt] connecting to %s failed (%v); next attempt in %s", a.cfg.Broker, err, wait.Round(time.Second))
			}
		}
		if connectSleep(ctx, wait) != nil {
			return
		}
	}
}

// setState records the connection state and reports whether it changed.
func (a *Adapter) setState(s connState) bool {
	a.mu.Lock()
	changed := a.state != s
	a.state = s
	a.mu.Unlock()
	metrics.SetMQTTState(s == stateConnected, s == stateIdentityRejected)
	return changed
}

// IdentityRejected reports whether the broker refused this device's
// credential at the last attempt.
func (a *Adapter) IdentityRejected() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.state == stateIdentityRejected
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitForLoss returns when the connection is lost, true, or ctx ends, false.
func (a *Adapter) waitForLoss(ctx context.Context, client pahomqtt.Client) bool {
	tick := time.NewTicker(connectionCheck)
	defer tick.Stop()
	for {
		select {
		case <-a.lost:
			return true
		case <-ctx.Done():
			return false
		case <-tick.C:
			if client.IsConnectionOpen() {
				continue
			}
			// Usually the handler is merely on its way: take its signal, so
			// it does not end the next connection the moment it is made.
			select {
			case <-a.lost:
			case <-time.After(connectionCheck):
				log.Printf("[mqtt] connection lost without paho reporting it; reconnecting")
			case <-ctx.Done():
				return false
			}
			return true
		}
	}
}
