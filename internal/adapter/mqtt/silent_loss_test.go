package mqtt

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// silentlyLostClient is paho in the race it does not report: Connect
// succeeds, the connection is already closed, and ConnectionLost never runs.
type silentlyLostClient struct {
	pahomqtt.Client
	connects atomic.Int32
}

func (c *silentlyLostClient) Connect() pahomqtt.Token {
	c.connects.Add(1)
	return doneToken{}
}
func (c *silentlyLostClient) IsConnectionOpen() bool { return false }

// TestASilentlyLostConnectionIsReconnected: the loop used to wait for paho's
// ConnectionLost alone, so this connection was never replaced.
func TestASilentlyLostConnectionIsReconnected(t *testing.T) {
	waits, release := stepSleeps(t)
	old := connectionCheck
	connectionCheck = 10 * time.Millisecond
	t.Cleanup(func() { connectionCheck = old })

	a := New(DefaultConfig(), plainHandler{})
	a.lost = make(chan struct{}, 1)
	client := &silentlyLostClient{}
	ctx, cancel := context.WithCancel(context.Background())
	a.wg.Add(1)
	go a.keepConnected(ctx, client)
	t.Cleanup(func() { cancel(); a.wg.Wait() })

	nextWait(t, waits)
	release <- struct{}{}
	nextWait(t, waits)
	if n := client.connects.Load(); n < 2 {
		t.Fatalf("connected %d times, want a reconnect after the silent loss", n)
	}
}
