// Package mqtt provides an MQTT adapter for the Keystone agent.
// It enables asynchronous communication with a control plane via MQTT messaging.
package mqtt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/version"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// Adapter implements the MQTT control plane adapter.
type Adapter struct {
	cfg     Config
	handler adapter.CommandHandler
	topics  *Topics
	deduper *commandDeduper
	// brokerLocal is true when the broker runs on this same device, which
	// changes what counts as proof that a control plane can still reach it.
	brokerLocal bool

	mu     sync.RWMutex
	client pahomqtt.Client
	state  connState
	// lost is signalled when an established connection drops; the
	// connection loop (connect.go) reconnects.
	lost chan struct{}

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Config holds the configuration for the MQTT adapter.
type Config struct {
	// Broker is the MQTT broker URL (e.g., "tcp://localhost:1883" or "ssl://localhost:8883").
	Broker string

	// DeviceID is the unique identifier for this agent.
	// Used in topic prefixes for multi-tenancy.
	DeviceID string
	// Tenant puts every topic under keystone/<tenant>/<device>/…. Required.
	Tenant string

	// ClientID is the MQTT client ID. If empty, defaults to "keystone-{DeviceID}".
	ClientID string

	// TLS configuration (optional).
	TLSCert   string // Path to client certificate
	TLSKey    string // Path to client key
	TLSCA     string // Path to CA certificate
	TLSVerify bool   // Verify server certificate (default: true when TLS enabled)

	// Authentication (optional).
	Username string // Username for authentication
	Password string // Password for authentication
	// PasswordFile, when set, is read at every connection attempt instead of
	// Password, so a token that is re-issued on disk is used without a restart.
	PasswordFile string

	// Connection settings
	KeepAlive      time.Duration // Keepalive interval (default: 30s)
	ConnectTimeout time.Duration // Connection timeout (default: 30s)
	CleanSession   bool          // Start with clean session (default: true)
	AutoReconnect  bool          // Auto reconnect on disconnect (default: true)
	// MaxReconnectWait caps the backoff between failed attempts (default:
	// 60s). It bounds how long a device stays away after its broker comes
	// back: measured with silent cuts, a 5m cap kept devices away up to
	// 4m44s after the fault cleared, when the next attempt was all they
	// waited for.
	MaxReconnectWait time.Duration

	// CommandDedupeTTL is how long a commandId is remembered, so a duplicate
	// delivery of the same command is executed once. QoS 1 is at-least-once by
	// design, so duplicates are the protocol working correctly, not a fault.
	// Default: 10m.
	CommandDedupeTTL time.Duration

	// QoS levels
	CommandQoS  byte // QoS for command subscriptions (default: 1)
	ResponseQoS byte // QoS for response publishing (default: 1)
	EventQoS    byte // QoS for event publishing (default: 0)

	// Event publishing
	PublishStateInterval  time.Duration // Interval for state events (0 to disable)
	PublishHealthInterval time.Duration // Interval for health events (0 to disable)

	// Last Will and Testament (LWT)
	LWTEnabled bool   // Enable LWT (default: true)
	LWTTopic   string // LWT topic (default: keystone/{tenant}/{deviceId}/status)
	LWTPayload string // LWT payload (default: "offline")
	LWTRetain  bool   // Retain LWT message (default: true)
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Broker:                "tcp://localhost:1883",
		DeviceID:              "keystone-agent",
		KeepAlive:             30 * time.Second,
		ConnectTimeout:        30 * time.Second,
		CleanSession:          true,
		AutoReconnect:         true,
		MaxReconnectWait:      60 * time.Second,
		CommandDedupeTTL:      10 * time.Minute,
		CommandQoS:            1,
		ResponseQoS:           1,
		EventQoS:              0,
		PublishStateInterval:  10 * time.Second,
		PublishHealthInterval: 30 * time.Second,
		LWTEnabled:            true,
		LWTRetain:             true,
		TLSVerify:             true,
	}
}

// New creates a new MQTT adapter.
func New(cfg Config, handler adapter.CommandHandler) *Adapter {
	return &Adapter{
		cfg:         cfg,
		handler:     handler,
		topics:      NewTopics(cfg.Tenant, cfg.DeviceID),
		deduper:     newCommandDeduper(cfg.CommandDedupeTTL),
		brokerLocal: brokerIsLoopback(cfg.Broker),
	}
}

// Name returns the adapter identifier.
func (a *Adapter) Name() string {
	return "mqtt"
}

// Start connects to the MQTT broker and sets up subscriptions.
func (a *Adapter) Start(ctx context.Context) error {
	if err := ValidateTenant(a.cfg.Tenant); err != nil {
		return err
	}
	if err := ValidateDeviceID(a.cfg.DeviceID); err != nil {
		return err
	}
	a.ctx, a.cancel = context.WithCancel(ctx)

	opts := pahomqtt.NewClientOptions()

	// Broker URL
	opts.AddBroker(a.cfg.Broker)

	// Client ID
	clientID := a.cfg.ClientID
	if clientID == "" {
		// The tenant is part of it: two tenants may use the same device ID on
		// one broker, and two clients with one ID evict each other in a loop.
		clientID = fmt.Sprintf("keystone-%s-%s", a.cfg.Tenant, a.cfg.DeviceID)
	}
	opts.SetClientID(clientID)

	// Authentication
	if a.cfg.PasswordFile != "" {
		user, file := a.cfg.Username, a.cfg.PasswordFile
		opts.SetCredentialsProvider(func() (string, string) {
			return user, readSecretFile(file)
		})
	} else if a.cfg.Username != "" {
		opts.SetUsername(a.cfg.Username)
		opts.SetPassword(a.cfg.Password)
	}

	// Each message handler runs in its own goroutine.
	//
	// Paho defaults this to true, and its own documentation says that with
	// true "handlers must not block" — ours do: an apply downloads artifacts,
	// which can take minutes over a bad link. With a single routing goroutine
	// that stalls every other command, and it stalls the PINGRESP processing
	// too, so after KeepAlive the client concludes the connection is dead and
	// reconnects. Measured: a 3m13s download made status queries unanswerable,
	// then produced "response publish timeout" and a reconnect, while HTTP on
	// loopback answered normally throughout. The agent was not down; the only
	// channel able to reach it was.
	//
	// That matters most in exactly the deployment this exists for: where MQTT
	// is the only way in, and where the artifact being downloaded during a
	// self-update is the agent's own binary.
	opts.SetOrderMatters(false)

	// Connection settings
	opts.SetKeepAlive(a.cfg.KeepAlive)
	opts.SetConnectTimeout(a.cfg.ConnectTimeout)
	opts.SetCleanSession(a.cfg.CleanSession)
	// Reconnecting is the agent's own loop (connect.go), not paho's: paho
	// gives no jitter and never says why an attempt failed. The first
	// connection is retried too: a broker unreachable at boot used to make
	// Start fail and the agent exit, and after a power cut where the router
	// comes back after the device, the agent crash-looped supervising nothing
	// until systemd gave up on the unit. A control plane being away is the
	// normal case on the edge, and must never stop the agent running what it
	// already knows.
	opts.SetAutoReconnect(false)
	opts.SetConnectRetry(false)

	// TLS configuration.
	//
	// !TLSVerify belongs in this condition: without it, asking to skip
	// verification and nothing else built no TLS config at all, so the flag was
	// silently ignored and the connection still failed against a self-signed
	// broker — the one case the flag exists for.
	if a.cfg.TLSCert != "" || a.cfg.TLSCA != "" || !a.cfg.TLSVerify {
		tlsCfg, err := a.buildTLSConfig(true)
		if err != nil {
			return fmt.Errorf("failed to configure TLS: %w", err)
		}
		opts.SetTLSConfig(tlsCfg)
		// Re-read certificate, key and CA from disk on every attempt, so an
		// identity renewed in place is used from the next connection on
		// without restarting the agent. A file that cannot be read now keeps
		// the last configuration that could.
		opts.SetConnectionAttemptHandler(func(_ *url.URL, cfg *tls.Config) *tls.Config {
			fresh, err := a.buildTLSConfig(false)
			if err != nil {
				log.Printf("[mqtt] WARNING could not reload TLS files (%v); connecting with the previous ones", err)
				return cfg
			}
			return fresh
		})
	}

	// Last Will and Testament
	if a.cfg.LWTEnabled {
		lwtTopic := a.cfg.LWTTopic
		if lwtTopic == "" {
			lwtTopic = a.topics.Status
		}
		lwtPayload := a.cfg.LWTPayload
		if lwtPayload == "" {
			lwtPayload = "offline"
		}
		opts.SetWill(lwtTopic, lwtPayload, a.cfg.ResponseQoS, a.cfg.LWTRetain)
	}

	// Connection handlers
	opts.SetOnConnectHandler(func(c pahomqtt.Client) {
		log.Printf("[mqtt] connected to %s as %s", a.cfg.Broker, clientID)
		if a.brokerLocal {
			// Said out loud because the configuration looks right and is not,
			// for this one purpose: a broker on this device cannot witness
			// that the device is reachable from anywhere else.
			log.Printf("[mqtt] NOTE the broker runs on this device, so publishing proves nothing about being reachable from outside; a self-update will confirm only once a command ARRIVES over this channel")
		}
		// Re-subscribe on reconnect
		if err := a.setupSubscriptionsWithClient(c); err != nil {
			log.Printf("[mqtt] failed to setup subscriptions: %v", err)
		}
		// Publish online status
		if a.cfg.LWTEnabled {
			lwtTopic := a.cfg.LWTTopic
			if lwtTopic == "" {
				lwtTopic = a.topics.Status
			}
			c.Publish(lwtTopic, a.cfg.ResponseQoS, a.cfg.LWTRetain, "online")
		}
	})

	opts.SetConnectionLostHandler(func(c pahomqtt.Client, err error) {
		log.Printf("[mqtt] connection lost: %v", err)
		select {
		case a.lost <- struct{}{}:
		default:
		}
	})

	// The connection loop (connect.go) connects, and reconnects with jitter;
	// subscriptions and the online status are set up by the OnConnect handler
	// whenever a connection succeeds.
	//
	// Start does not wait for it. Waiting ConnectTimeout here held up every
	// adapter after this one, and main with them: a restart the self-update
	// deadline asked for sat unserved for the whole wait. The agent keeps
	// supervising its components however long the broker stays away.
	client := pahomqtt.NewClient(opts)
	a.mu.Lock()
	a.client = client
	a.lost = make(chan struct{}, 1)
	a.mu.Unlock()
	a.setState(stateConnecting)
	a.wg.Add(1)
	go a.keepConnected(a.ctx, client)

	// Start event publishers
	if a.cfg.PublishStateInterval > 0 {
		a.wg.Add(1)
		go a.publishStateLoop()
	}
	if a.cfg.PublishHealthInterval > 0 {
		a.wg.Add(1)
		go a.publishHealthLoop()
	}

	return nil
}

// Stop gracefully shuts down the MQTT adapter.
func (a *Adapter) Stop(ctx context.Context) error {
	log.Printf("[mqtt] stopping MQTT adapter")

	// Cancel background goroutines
	if a.cancel != nil {
		a.cancel()
	}

	// Wait for goroutines to finish
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("[mqtt] stop timed out waiting for goroutines")
	}

	// Publish offline status before disconnecting
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()

	if client != nil && client.IsConnected() {
		if a.cfg.LWTEnabled {
			lwtTopic := a.cfg.LWTTopic
			if lwtTopic == "" {
				lwtTopic = a.topics.Status
			}
			client.Publish(lwtTopic, a.cfg.ResponseQoS, a.cfg.LWTRetain, "offline")
		}
		client.Disconnect(250) // 250ms graceful disconnect
	}

	a.mu.Lock()
	a.client = nil
	a.mu.Unlock()

	return nil
}

// setupSubscriptions creates all command subscriptions.
func (a *Adapter) setupSubscriptions() error {
	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()
	return a.setupSubscriptionsWithClient(client)
}

func (a *Adapter) setupSubscriptionsWithClient(client pahomqtt.Client) error {
	if client == nil {
		return fmt.Errorf("not connected")
	}

	subs := map[string]pahomqtt.MessageHandler{
		a.topics.CmdApply:      a.guardMutating(a.topics.RespApply, a.handleApply),
		a.topics.CmdStop:       a.guardMutating(a.topics.RespStop, a.handleStop),
		a.topics.CmdStatus:     a.handleStatus,
		a.topics.CmdComponents: a.handleComponents,
		a.topics.CmdGraph:      a.handleGraph,
		a.topics.CmdRestart:    a.guardMutating(a.topics.RespRestart, a.handleRestart),
		a.topics.CmdStopComp:   a.guardMutating(a.topics.RespStopComp, a.handleStopComponent),
		a.topics.CmdHealth:     a.handleHealth,
		a.topics.CmdRecipes:    a.handleRecipes,
		a.topics.CmdAddRecipe:  a.guardMutating(a.topics.RespAddRecipe, a.handleAddRecipe),
		a.topics.CmdSelfUpdate: a.guardMutating(a.topics.RespSelfUpdate, a.handleSelfUpdate),
	}

	for topic, handler := range subs {
		token := client.Subscribe(topic, a.cfg.CommandQoS, handler)
		if !token.WaitTimeout(10 * time.Second) {
			return fmt.Errorf("subscription timeout for %s", topic)
		}
		if err := token.Error(); err != nil {
			return fmt.Errorf("failed to subscribe to %s: %w", topic, err)
		}
		log.Printf("[mqtt] subscribed to %s", topic)
	}

	return nil
}

// Command handlers

func (a *Adapter) handleApply(client pahomqtt.Client, msg pahomqtt.Message) {
	var req ApplyRequest
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		a.respond(a.topics.RespApply, "", rejectedApply("", fmt.Errorf("invalid request: %w", err)))
		return
	}

	if rejected := rejectPlanPath(msg.Payload()); rejected != nil {
		a.respond(a.topics.RespApply, req.CorrelationID, withCommand(rejectedApply(req.CorrelationID, rejected), req.CommandID))
		return
	}

	log.Printf("[mqtt] cmd/apply recipes=%d dry=%v", len(req.Recipes), req.Dry)

	// Store any inline recipes BEFORE reconciling the plan, so a plan and the
	// recipes it references arrive atomically in one apply (no add-recipe→apply
	// race). force=true: the controller is the source of truth for the version.
	for i, rec := range req.Recipes {
		if _, _, rerr := a.handler.AddRecipe(rec, true); rerr != nil {
			a.respond(a.topics.RespApply, req.CorrelationID, withCommand(rejectedApply(req.CorrelationID, fmt.Errorf("inline recipe %d: %w", i, rerr)), req.CommandID))
			return
		}
	}

	var err error
	var data any
	switch {
	case req.Content == "":
		err = fmt.Errorf("content required: the plan TOML must be supplied in the message")
	case req.Dry:
		// The answer to a dry run is the reconcile. The plan status would
		// describe the plan in force, which a dry run does not touch.
		data, err = a.handler.PreviewPlanContent(req.Content)
	default:
		if err = a.handler.ApplyPlanContent(req.Content, false); err == nil {
			data = a.handler.GetPlanStatus()
		}
	}

	var resp *Response
	if err != nil {
		resp = NewErrorResponse(req.CorrelationID, err)
	} else {
		resp = NewSuccessResponse(req.CorrelationID, data)
	}
	if !req.Dry {
		// A dry run changes nothing, so "applied" would be a lie and there is
		// no outcome to report: success and error say all there is.
		resp.Outcome = adapter.OutcomeOf(err)
	}
	a.respond(a.topics.RespApply, req.CorrelationID, withCommand(resp, req.CommandID))
}

// withCommand echoes the command's commandId on its response.
func withCommand(resp *Response, commandID string) *Response {
	resp.CommandID = commandID
	return resp
}

// rejectedApply answers an apply refused before it reached the agent.
func rejectedApply(correlationID string, err error) *Response {
	resp := NewErrorResponse(correlationID, err)
	resp.Outcome = adapter.OutcomeRejected
	return resp
}

// handleSelfUpdate replaces the agent's own binary.
//
// The response is published BEFORE the restart is requested, and the agent
// waits a moment before exiting: otherwise the command that ordered the update
// is the one whose answer never arrives, and the controller cannot tell "it
// worked and went away" from "it died".
func (a *Adapter) handleSelfUpdate(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SelfUpdateRequest
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		a.respond(a.topics.RespSelfUpdate, "", NewErrorResponse("", fmt.Errorf("invalid request: %w", err)))
		return
	}

	updater, ok := a.handler.(selfUpdater)
	if !ok {
		a.respond(a.topics.RespSelfUpdate, req.CorrelationID,
			NewErrorResponse(req.CorrelationID, fmt.Errorf("this agent does not support self-update")))
		return
	}

	log.Printf("[mqtt] cmd/self-update version=%s uri=%s", req.Version, req.URI)

	if err := updater.StageSelfUpdate(a.ctx, adapter.SelfUpdateSpec{
		Version: req.Version,
		URI:     req.URI,
		SHA256:  req.SHA256,
		SigURI:  req.SigURI,
		CertURI: req.CertURI,
	}); err != nil {
		a.respond(a.topics.RespSelfUpdate, req.CorrelationID, withCommand(NewErrorResponse(req.CorrelationID, err), req.CommandID))
		return
	}

	restart := req.Restart == nil || *req.Restart
	a.respond(a.topics.RespSelfUpdate, req.CorrelationID, withCommand(NewSuccessResponse(req.CorrelationID, &SelfUpdateResponse{
		Version:    req.Version,
		Installed:  true,
		Restarting: restart,
	}), req.CommandID))

	if restart {
		updater.RequestRestart(fmt.Sprintf("self-update to %s", req.Version))
	}
}

func (a *Adapter) handleStop(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/stop")

	if err := a.handler.StopPlan(); err != nil {
		a.respond(a.topics.RespStop, req.CorrelationID, NewErrorResponse(req.CorrelationID, err))
		return
	}

	a.respond(a.topics.RespStop, req.CorrelationID, NewSuccessResponse(req.CorrelationID, a.handler.GetPlanStatus()))
}

func (a *Adapter) handleStatus(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/status")
	a.respond(a.topics.RespStatus, req.CorrelationID, NewSuccessResponse(req.CorrelationID, a.handler.GetPlanStatus()))
}

func (a *Adapter) handleComponents(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/components")
	a.respond(a.topics.RespComponents, req.CorrelationID, NewSuccessResponse(req.CorrelationID, &ComponentsResponse{
		Components: a.handler.GetComponents(),
	}))
}

func (a *Adapter) handleGraph(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/graph")
	a.respond(a.topics.RespGraph, req.CorrelationID, NewSuccessResponse(req.CorrelationID, a.handler.GetPlanGraph()))
}

func (a *Adapter) handleRestart(client pahomqtt.Client, msg pahomqtt.Message) {
	var req RestartRequest
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		a.respond(a.topics.RespRestart, "", NewErrorResponse("", fmt.Errorf("invalid request: %w", err)))
		return
	}

	if req.Component == "" {
		a.respond(a.topics.RespRestart, req.CorrelationID, NewErrorResponse(req.CorrelationID, fmt.Errorf("component name required")))
		return
	}

	log.Printf("[mqtt] cmd/restart component=%s dry=%v", req.Component, req.Dry)

	// Dry-run
	if req.Dry {
		result := a.handler.RestartComponentDry(req.Component)
		a.respond(a.topics.RespRestart, req.CorrelationID, NewSuccessResponse(req.CorrelationID, result))
		return
	}

	// Parse timeout
	timeout := 60 * time.Second
	if req.Timeout != "" {
		if d, err := time.ParseDuration(req.Timeout); err == nil && d > 0 {
			timeout = d
		}
	}

	wait := req.Wait
	if wait == "" {
		wait = "pid"
	}

	result, err := a.handler.RestartComponent(req.Component, wait, timeout)
	if err != nil {
		a.respond(a.topics.RespRestart, req.CorrelationID, NewErrorResponse(req.CorrelationID, err))
		return
	}

	a.respond(a.topics.RespRestart, req.CorrelationID, NewSuccessResponse(req.CorrelationID, result))
}

func (a *Adapter) handleStopComponent(client pahomqtt.Client, msg pahomqtt.Message) {
	var req StopComponentRequest
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		a.respond(a.topics.RespStopComp, "", NewErrorResponse("", fmt.Errorf("invalid request: %w", err)))
		return
	}

	if req.Component == "" {
		a.respond(a.topics.RespStopComp, req.CorrelationID, NewErrorResponse(req.CorrelationID, fmt.Errorf("component name required")))
		return
	}

	log.Printf("[mqtt] cmd/stop-comp component=%s", req.Component)

	if err := a.handler.StopComponent(req.Component); err != nil {
		a.respond(a.topics.RespStopComp, req.CorrelationID, NewErrorResponse(req.CorrelationID, err))
		return
	}

	a.respond(a.topics.RespStopComp, req.CorrelationID, NewSuccessResponse(req.CorrelationID, map[string]string{"status": "stopped", "component": req.Component}))
}

func (a *Adapter) handleHealth(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/health")
	a.respond(a.topics.RespHealth, req.CorrelationID, NewSuccessResponse(req.CorrelationID, a.handler.GetHealth()))
}

func (a *Adapter) handleRecipes(client pahomqtt.Client, msg pahomqtt.Message) {
	var req SimpleRequest
	_ = json.Unmarshal(msg.Payload(), &req)

	log.Printf("[mqtt] cmd/recipes")

	recipes, err := a.handler.ListRecipes()
	if err != nil {
		a.respond(a.topics.RespRecipes, req.CorrelationID, NewErrorResponse(req.CorrelationID, err))
		return
	}

	a.respond(a.topics.RespRecipes, req.CorrelationID, NewSuccessResponse(req.CorrelationID, &RecipesResponse{Recipes: recipes}))
}

func (a *Adapter) handleAddRecipe(client pahomqtt.Client, msg pahomqtt.Message) {
	var req AddRecipeRequest
	if err := json.Unmarshal(msg.Payload(), &req); err != nil {
		a.respond(a.topics.RespAddRecipe, "", NewErrorResponse("", fmt.Errorf("invalid request: %w", err)))
		return
	}

	if req.Content == "" {
		a.respond(a.topics.RespAddRecipe, req.CorrelationID, NewErrorResponse(req.CorrelationID, fmt.Errorf("recipe content required")))
		return
	}

	log.Printf("[mqtt] cmd/add-recipe force=%v", req.Force)

	name, version, err := a.handler.AddRecipe(req.Content, req.Force)
	if err != nil {
		a.respond(a.topics.RespAddRecipe, req.CorrelationID, NewErrorResponse(req.CorrelationID, err))
		return
	}

	a.respond(a.topics.RespAddRecipe, req.CorrelationID, NewSuccessResponse(req.CorrelationID, &AddRecipeResponse{Name: name, Version: version}))
}

// respond sends a JSON response to the specified topic.
func (a *Adapter) respond(topic, correlationID string, resp *Response) {
	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		log.Printf("[mqtt] cannot respond: not connected")
		return
	}

	data, err := json.Marshal(resp)
	if err != nil {
		log.Printf("[mqtt] failed to marshal response: %v", err)
		return
	}

	token := client.Publish(topic, a.cfg.ResponseQoS, false, data)
	if !token.WaitTimeout(5 * time.Second) {
		log.Printf("[mqtt] response publish timeout to %s", topic)
		return
	}
	if err := token.Error(); err != nil {
		log.Printf("[mqtt] failed to publish response to %s: %v", topic, err)
	}
}

// Event publishers

func (a *Adapter) publishStateLoop() {
	defer a.wg.Done()

	ticker := time.NewTicker(a.cfg.PublishStateInterval)
	defer ticker.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.publishState()
		}
	}
}

func (a *Adapter) publishState() {
	status := a.handler.GetPlanStatus()

	event := StateEvent{
		Timestamp:    time.Now().UTC(),
		DeviceID:     a.cfg.DeviceID,
		Components:   status.Components,
		PlanStatus:   status.Status,
		PlanPath:     status.PlanPath,
		AgentVersion: version.Version,
		UpdateStatus: a.updateStatus(),
	}

	data, err := json.Marshal(event)
	if err != nil {
		log.Printf("[mqtt] failed to marshal state event: %v", err)
		return
	}

	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		return
	}

	// Wait for the publish before reading its error: Error() on a token that
	// has not completed is nil, and this success is what tells a pending
	// self-update that the control plane heard from the device.
	token := client.Publish(a.topics.EventState, a.cfg.EventQoS, false, data)
	if !token.WaitTimeout(5 * time.Second) {
		log.Printf("[mqtt] state event publish timed out")
		return
	}
	if err := token.Error(); err != nil {
		log.Printf("[mqtt] failed to publish state event: %v", err)
		return
	}

	// Proof that the way back in still works, which is the other half of
	// confirming a self-update: a version that supervises correctly but broke
	// its own reconnect is healthy by its own account and unreachable to the
	// operator.
	//
	// Publishing only counts as proof when the broker is somewhere else. To a
	// broker on this same device it proves nothing — the device would confirm
	// with its cable pulled out — so there the proof has to be a command
	// ARRIVING from outside, which markReachable() is called for instead.
	if !a.brokerLocal {
		a.markReachable()
	}
}

func (a *Adapter) publishHealthLoop() {
	defer a.wg.Done()

	ticker := time.NewTicker(a.cfg.PublishHealthInterval)
	defer ticker.Stop()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.publishHealth()
		}
	}
}

func (a *Adapter) publishHealth() {
	health := a.handler.GetHealth()

	event := HealthEvent{
		Timestamp: time.Now().UTC(),
		DeviceID:  a.cfg.DeviceID,
		Status:    health.Status,
		Uptime:    health.Uptime,
	}

	data, err := json.Marshal(event)
	if err != nil {
		log.Printf("[mqtt] failed to marshal health event: %v", err)
		return
	}

	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		return
	}

	token := client.Publish(a.topics.EventHealth, a.cfg.EventQoS, false, data)
	if err := token.Error(); err != nil {
		log.Printf("[mqtt] failed to publish health event: %v", err)
	}
}

// readSecretFile reads a password file for a connection attempt. A file that
// cannot be read gives an empty password: the broker refuses it, the refusal
// is logged, and the next attempt reads the file again.
func readSecretFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[mqtt] ERROR cannot read the password file %s: %v", path, err)
		return ""
	}
	return strings.TrimSpace(string(b))
}

// buildTLSConfig creates a TLS configuration from the adapter config.
func (a *Adapter) buildTLSConfig(announce bool) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	// Load client certificate if provided (for mTLS)
	if a.cfg.TLSCert != "" && a.cfg.TLSKey != "" {
		cert, err := tls.LoadX509KeyPair(a.cfg.TLSCert, a.cfg.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate: %w", err)
		}
		// Always offered. Go's default offers a client certificate only when
		// its issuer is among the CAs the broker names, and otherwise sends
		// none: a device holding the wrong certificate was then told
		// "handshake failure" (TLS 1.2) or "certificate required" (1.3),
		// never that its certificate was refused. Sent, it is judged, and
		// a refusal says so (see certificateRefused).
		tlsCfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		}
		if announce {
			log.Printf("[mqtt] loaded client certificate from %s", a.cfg.TLSCert)
		}
	}

	// Load CA certificate for server verification
	if a.cfg.TLSCA != "" {
		caCert, err := os.ReadFile(a.cfg.TLSCA)
		if err != nil {
			return nil, fmt.Errorf("failed to read CA certificate: %w", err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate from %s", a.cfg.TLSCA)
		}

		tlsCfg.RootCAs = caCertPool
		if announce {
			log.Printf("[mqtt] loaded CA certificate from %s", a.cfg.TLSCA)
		}
	}

	// Skip verification only if explicitly disabled
	tlsCfg.InsecureSkipVerify = !a.cfg.TLSVerify
	if tlsCfg.InsecureSkipVerify && announce {
		// Said out loud, like --insecure-skip-verify for artifacts. Skipping
		// verification accepts ANY certificate, so anyone who can intercept the
		// connection can impersonate the broker — and this is the channel that
		// carries plans. Pointing --mqtt-tls-ca at the self-signed certificate
		// keeps the encryption AND the identity check, and is what a device in
		// the field should use.
		log.Printf("[mqtt] WARNING: broker certificate verification is DISABLED (--mqtt-tls-verify=false); any certificate is accepted. Prefer --mqtt-tls-ca with the broker's own certificate")
	}

	return tlsCfg, nil
}

// ReloadIdentity reconnects so a client certificate renewed on disk is used
// now rather than at the next reconnect. The live connection keeps working
// with the old certificate until then, but the server has already superseded
// it, and a broker that checks that would drop the device at a moment of its
// choosing. A clean disconnect sends no last will.
func (a *Adapter) ReloadIdentity() {
	a.mu.RLock()
	c := a.client
	a.mu.RUnlock()
	if c == nil || (a.ctx != nil && a.ctx.Err() != nil) {
		return
	}
	log.Printf("[mqtt] reconnecting to use the renewed client certificate")
	c.Disconnect(250)
	token := c.Connect()
	go func() {
		if !token.WaitTimeout(a.cfg.ConnectTimeout) {
			log.Printf("[mqtt] WARNING reconnect with the renewed certificate is taking longer than %s; retrying in the background", a.cfg.ConnectTimeout)
		} else if err := token.Error(); err != nil {
			log.Printf("[mqtt] WARNING reconnect with the renewed certificate failed: %v", err)
		}
	}()
}

// Publish sends a message to a topic (for external use).
func (a *Adapter) Publish(topic string, payload []byte, qos byte, retain bool) error {
	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		return fmt.Errorf("not connected")
	}

	token := client.Publish(topic, qos, retain, payload)
	if !token.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("publish timeout")
	}
	return token.Error()
}

// Subscribe subscribes to a topic with a custom handler (for external use).
func (a *Adapter) Subscribe(topic string, qos byte, handler pahomqtt.MessageHandler) error {
	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()

	if client == nil || !client.IsConnected() {
		return fmt.Errorf("not connected")
	}

	token := client.Subscribe(topic, qos, handler)
	if !token.WaitTimeout(10 * time.Second) {
		return fmt.Errorf("subscribe timeout")
	}
	return token.Error()
}

// Connected returns true if the adapter is connected to the MQTT broker.
func (a *Adapter) Connected() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.client != nil && a.client.IsConnected()
}
