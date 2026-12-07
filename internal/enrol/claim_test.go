package enrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const claimTestToken = "fleet-claim-token-0123456789"

// claimServer answers claims from a script: one entry per request, the last
// one repeated. "drop" closes the connection without an answer — the claim
// may or may not have been minted, which is the case the nonce exists for.
type claimServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	script []string
	bodies []map[string]string
	key    string // entity_key the 201 answers with; empty = the one asked
}

func newClaimServer(t *testing.T, script ...string) *claimServer {
	t.Helper()
	c := &claimServer{script: script}
	c.srv = httptest.NewServer(http.HandlerFunc(c.handle))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *claimServer) handle(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	step := c.script[min(len(c.bodies), len(c.script))-1]
	key := c.key
	c.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+claimTestToken {
		step = "401"
	}
	switch step {
	case "drop":
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	case "201":
		if key == "" {
			key = body["entity_key"]
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"id":"tok-1","entity_key":%q,"kind":"device","token":"wos_secret"}`, key)
	case "429":
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
	default:
		var code int
		fmt.Sscan(step, &code)
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error":"scripted %d"}`, code)
	}
}

func (c *claimServer) requests() []map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]string(nil), c.bodies...)
}

func (c *claimServer) bootstrap(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bootstrap.json")
	b := fmt.Sprintf(`{"version":2,"claimUrl":%q,"claimToken":%q,"tenant":"acme"}`, c.srv.URL+"/ingest-tokens/claim", claimTestToken)
	if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// recordSleeps replaces the wait between attempts with a record of it.
func recordSleeps(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	old := claimSleep
	claimSleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	t.Cleanup(func() { claimSleep = old })
	return &waits
}

func claimOpts(bs, dir string) ClaimOptions {
	return ClaimOptions{BootstrapPath: bs, Dir: dir, Device: "pi-1", AllowHTTP: true}
}

func TestClaimWritesTheToken(t *testing.T) {
	c := newClaimServer(t, "201")
	bs := c.bootstrap(t)
	dir := filepath.Join(t.TempDir(), "enrol")

	if _, err := Claim(context.Background(), claimOpts(bs, dir)); err != nil {
		t.Fatal(err)
	}
	s := Store{Dir: dir}
	e, err := s.Current()
	if err != nil || e.IdentityKind() != KindToken || e.Tenant != "acme" || e.Device != "pi-1" {
		t.Fatalf("current enrolment %+v, %v", e, err)
	}
	tok, err := os.ReadFile(s.TokenPath())
	if err != nil || string(tok) != "wos_secret" {
		t.Fatalf("token file %q, %v", tok, err)
	}
	for _, p := range []string{s.TokenPath(), s.IdentityPath()} {
		if fi, _ := os.Stat(p); fi == nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is not 0600", p)
		}
	}
	id, _ := os.ReadFile(s.IdentityPath())
	if strings.Contains(string(id), "wos_secret") || !strings.Contains(string(id), `"entity_key"`) {
		t.Errorf("identity file must keep the answer without the token: %s", id)
	}
	if _, err := os.Stat(filepath.Join(dir, nonceFile)); !os.IsNotExist(err) {
		t.Error("the nonce outlived a stored token")
	}
	if _, err := os.Stat(bs); !os.IsNotExist(err) {
		t.Error("the bootstrap, which holds the fleet token, was left behind")
	}
	if _, err := Claim(context.Background(), claimOpts(c.bootstrap(t), dir)); err == nil {
		t.Error("claimed over an existing identity without --replace")
	}
}

// TestClaimRetriesWithTheSameNonce: a 5xx and a dropped connection are both
// retried, with backoff, and every attempt carries the nonce of the first.
func TestClaimRetriesWithTheSameNonce(t *testing.T) {
	waits := recordSleeps(t)
	c := newClaimServer(t, "503", "drop", "201")
	if _, err := Claim(context.Background(), claimOpts(c.bootstrap(t), filepath.Join(t.TempDir(), "e"))); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	n := reqs[0]["nonce"]
	if len(n) != 43 {
		t.Fatalf("nonce %q is not 43 base64url characters", n)
	}
	for i, r := range reqs {
		if r["nonce"] != n || r["entity_key"] != "pi-1" {
			t.Errorf("request %d: %v, want the first nonce and pi-1", i, r)
		}
	}
	if len(*waits) != 2 || (*waits)[1] < 2*time.Second {
		t.Errorf("waits %v, want two with exponential backoff", *waits)
	}
}

// TestTheNonceSurvivesTheAgent: an agent that dies mid-claim comes back with
// the same nonce, which is what lets the server answer it instead of a 409.
func TestTheNonceSurvivesTheAgent(t *testing.T) {
	old := claimSleep
	claimSleep = func(context.Context, time.Duration) error { return context.Canceled }
	defer func() { claimSleep = old }()

	c := newClaimServer(t, "drop", "201")
	dir := filepath.Join(t.TempDir(), "e")
	bs := c.bootstrap(t)
	if _, err := Claim(context.Background(), claimOpts(bs, dir)); err == nil {
		t.Fatal("the first claim was meant to die")
	}
	claimSleep = old
	if _, err := Claim(context.Background(), claimOpts(bs, dir)); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	if len(reqs) != 2 || reqs[0]["nonce"] != reqs[1]["nonce"] {
		t.Errorf("the second run did not reuse the nonce: %v", reqs)
	}
}

func TestFinalClaimAnswersAreNotRetried(t *testing.T) {
	recordSleeps(t)
	for code, want := range map[string]error{"409": ErrKeyTaken, "401": ErrRefused, "403": ErrRefused, "400": ErrBadRequest} {
		c := newClaimServer(t, code, "201")
		bs := c.bootstrap(t)
		dir := filepath.Join(t.TempDir(), "e")
		_, err := Claim(context.Background(), claimOpts(bs, dir))
		if !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", code, err, want)
		}
		if n := len(c.requests()); n != 1 {
			t.Errorf("%s: %d requests, want 1", code, n)
		}
		if _, err := (Store{Dir: dir}).Current(); !errors.Is(err, ErrNotEnrolled) {
			t.Errorf("%s: an identity was written", code)
		}
		if _, err := os.Stat(bs); err != nil {
			t.Errorf("%s: the bootstrap was removed although the claim failed", code)
		}
	}
}

func TestClaimWaitsOutRateLimiting(t *testing.T) {
	waits := recordSleeps(t)
	c := newClaimServer(t, "429", "201")
	if _, err := Claim(context.Background(), claimOpts(c.bootstrap(t), filepath.Join(t.TempDir(), "e"))); err != nil {
		t.Fatal(err)
	}
	if len(*waits) != 1 || (*waits)[0] < 7*time.Second {
		t.Errorf("waits %v, want Retry-After (7s)", *waits)
	}
}

func TestATokenForAnotherDeviceIsNotWritten(t *testing.T) {
	c := newClaimServer(t, "201")
	c.key = "pi-2"
	dir := filepath.Join(t.TempDir(), "e")
	if _, err := Claim(context.Background(), claimOpts(c.bootstrap(t), dir)); err == nil {
		t.Fatal("a token for another device was accepted")
	}
	if _, err := (Store{Dir: dir}).Current(); !errors.Is(err, ErrNotEnrolled) {
		t.Error("the answer was written although it was refused")
	}
}

func TestPlainHTTPNeedsAllowHTTP(t *testing.T) {
	c := newClaimServer(t, "201")
	o := claimOpts(c.bootstrap(t), filepath.Join(t.TempDir(), "e"))
	o.AllowHTTP = false
	if _, err := Claim(context.Background(), o); err == nil {
		t.Fatal("a plain http claimUrl was used without --allow-http")
	}
	if len(c.requests()) != 0 {
		t.Error("the claim token was sent in the clear")
	}
}

func TestComponentEnvPointsAtTheIdentity(t *testing.T) {
	c := newClaimServer(t, "201")
	dir := filepath.Join(t.TempDir(), "e")
	if _, err := Claim(context.Background(), claimOpts(c.bootstrap(t), dir)); err != nil {
		t.Fatal(err)
	}
	s := Store{Dir: dir}
	e, _ := s.Current()
	env, err := ComponentEnv(s, e)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
	}
	if got["KEYSTONE_DEVICE_ID"] != "pi-1" || got["KEYSTONE_TENANT"] != "acme" {
		t.Errorf("identity %v", got)
	}
	for _, k := range []string{"KEYSTONE_DEVICE_TOKEN_FILE", "KEYSTONE_DEVICE_IDENTITY_FILE"} {
		if !filepath.IsAbs(got[k]) || !strings.Contains(got[k], "/current/") {
			t.Errorf("%s=%q is not an absolute path through current/", k, got[k])
		}
	}
	if b, _ := os.ReadFile(got["KEYSTONE_DEVICE_TOKEN_FILE"]); string(b) != "wos_secret" {
		t.Error("KEYSTONE_DEVICE_TOKEN_FILE does not hold the token")
	}
	for _, kv := range env {
		if strings.Contains(kv, "wos_secret") {
			t.Error("the token itself is in the environment")
		}
	}
}
