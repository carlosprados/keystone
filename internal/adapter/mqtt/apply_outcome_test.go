package mqtt

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/carlosprados/keystone/internal/adapter"
)

// capturingClient records what the adapter publishes. Only the two methods
// respond uses are implemented; anything else panics, which is the point.
type capturingClient struct {
	pahomqtt.Client
	mu        sync.Mutex
	published map[string][]byte
}

func (c *capturingClient) IsConnected() bool { return true }

func (c *capturingClient) Publish(topic string, _ byte, _ bool, payload any) pahomqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.published[topic] = payload.([]byte)
	return doneToken{}
}

type doneToken struct{}

func (doneToken) Wait() bool                     { return true }
func (doneToken) WaitTimeout(time.Duration) bool { return true }
func (doneToken) Done() <-chan struct{}          { ch := make(chan struct{}); close(ch); return ch }
func (doneToken) Error() error                   { return nil }

type applyHandler struct {
	adapter.CommandHandler
	err error
}

func (h *applyHandler) ApplyPlanContent(string, bool) error { return h.err }
func (h *applyHandler) GetPlanStatus() *adapter.PlanStatus {
	return &adapter.PlanStatus{Status: "running"}
}

func TestApplyResponseCarriesOutcome(t *testing.T) {
	rolledBack := &adapter.ApplyError{Outcome: adapter.OutcomeRolledBack, Err: errors.New("apply failed and rollback was completed: boom")}
	for _, tc := range []struct {
		name    string
		err     error
		payload string
		want    adapter.ApplyOutcome
		success bool
	}{
		{"applied", nil, `{"content":"x"}`, adapter.OutcomeApplied, true},
		{"rolled back", rolledBack, `{"content":"x"}`, adapter.OutcomeRolledBack, false},
		{"plain error before any change", errors.New("bad plan"), `{"content":"x"}`, adapter.OutcomeRejected, false},
		{"planPath refused", nil, `{"planPath":"/etc/x"}`, adapter.OutcomeRejected, false},
		{"no content", nil, `{}`, adapter.OutcomeRejected, false},
		{"dry run has no outcome", nil, `{"content":"x","dry":true}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &capturingClient{published: map[string][]byte{}}
			a := New(Config{Broker: "tcp://broker.example.net:1883", Tenant: "lab", DeviceID: "dev"}, &applyHandler{err: tc.err})
			a.client = client

			a.handleApply(nil, fakeMessage{topic: a.topics.CmdApply, payload: []byte(tc.payload)})

			raw, ok := client.published[a.topics.RespApply]
			if !ok {
				t.Fatal("no response published")
			}
			var resp Response
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if resp.Outcome != tc.want || resp.Success != tc.success {
				t.Fatalf("outcome=%q success=%v, want %q %v (%s)", resp.Outcome, resp.Success, tc.want, tc.success, raw)
			}
		})
	}
}
