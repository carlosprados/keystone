package enrol

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	mqttadapter "github.com/carlosprados/keystone/internal/adapter/mqtt"
)

// ClaimBootstrapVersion is the bootstrap format for enrolment by token claim.
//
// The wire contract (version 2):
//
//   - A bootstrap file names the claim endpoint and carries a fleet claim
//     token. The same file can go on every device of a fleet: it does not name
//     the device, which comes from the device itself (--device).
//   - POST {claimUrl} with "Authorization: Bearer <claimToken>" and
//     {"entity_key": <device>, "nonce": <43 base64url>} returns 201 with a
//     JSON object holding the device's own "token" and whatever else the
//     server says about it. The token is returned once.
//   - The nonce makes a retry safe. It is written to disk before the first
//     attempt and sent again on every retry, so an answer lost on the way (or
//     an agent that died before storing the token) does not leave the device
//     locked out: the server mints a new token for the same nonce as long as
//     the previous one was never used.
//   - 409 means the device key already has a token. It is not retried: an
//     operator revokes that token on the server to enrol the device again.
const ClaimBootstrapVersion = 2

// ClaimBootstrap is the version 2 bootstrap file.
type ClaimBootstrap struct {
	Version    int    `json:"version"`
	ClaimURL   string `json:"claimUrl"`
	ClaimToken string `json:"claimToken"`
	Tenant     string `json:"tenant"`
	// CAPin is optional: without it the server is verified against the
	// system roots, which is right for a server with a public certificate.
	CAPin string `json:"caPin,omitempty"`
	// ExpiresAt is optional: a fleet token is often long-lived.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

const (
	nonceFile = ".claim-nonce"
	// claimBackoffMax caps the wait between attempts after a network error or
	// a 5xx. The overall limit is the caller's context.
	claimBackoffMax = 30 * time.Second
)

// claimSleep waits between claim attempts; tests replace it.
var claimSleep = sleepCtx

// ErrKeyTaken: the server already holds a token for this device key (409).
var ErrKeyTaken = errors.New("device key already claimed")

// BootstrapVersionOf reads only the version of a bootstrap file.
func BootstrapVersionOf(b []byte) (int, error) {
	var v struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return 0, fmt.Errorf("bootstrap: %w", err)
	}
	return v.Version, nil
}

// ParseClaimBootstrap reads and validates a version 2 bootstrap file.
func ParseClaimBootstrap(b []byte, allowHTTP bool) (*ClaimBootstrap, error) {
	var bs ClaimBootstrap
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&bs); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if bs.Version != ClaimBootstrapVersion {
		return nil, fmt.Errorf("bootstrap: version %d is not a claim bootstrap", bs.Version)
	}
	if err := validateClaimURL(bs.ClaimURL, allowHTTP); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if t := bs.ClaimToken; len(t) < 16 || len(t) > 512 || strings.ContainsFunc(t, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, fmt.Errorf("bootstrap: claimToken must be 16 to 512 printable ASCII characters without spaces")
	}
	if err := mqttadapter.ValidateTenant(bs.Tenant); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if bs.CAPin != "" {
		if _, err := ParsePin(bs.CAPin); err != nil {
			return nil, fmt.Errorf("bootstrap: %w", err)
		}
	}
	return &bs, nil
}

func validateClaimURL(s string, allowHTTP bool) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return fmt.Errorf("claimUrl %q is not an absolute URL", s)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowHTTP:
	case u.Scheme == "http":
		return fmt.Errorf("claimUrl %q is plain http: the claim token and the device token would cross the network in the clear. Use https, or --allow-http on a closed lab network", s)
	default:
		return fmt.Errorf("claimUrl %q must be https", s)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("claimUrl %q must not carry a query or fragment", s)
	}
	return nil
}

// ClaimOptions for Claim.
type ClaimOptions struct {
	BootstrapPath string
	// Bootstrap is the file's contents when the caller has read it already:
	// a pipe (--bootstrap <(…)) can be read only once.
	Bootstrap []byte
	Dir       string
	// Device is this device's ID: its MQTT device ID and the key it claims.
	Device string
	// Replace allows claiming over an existing identity.
	Replace bool
	// AllowHTTP accepts a plain http claimUrl. Lab networks only.
	AllowHTTP bool
	Now       func() time.Time
}

// Claim turns a version 2 bootstrap into a token identity in Dir.
func Claim(ctx context.Context, o ClaimOptions) (*Enrolment, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	b, err := readBootstrap(o.Bootstrap, o.BootstrapPath)
	if err != nil {
		return nil, err
	}
	bs, err := ParseClaimBootstrap(b, o.AllowHTTP)
	if err != nil {
		return nil, err
	}
	if bs.ExpiresAt != nil && !o.Now().Before(*bs.ExpiresAt) {
		return nil, fmt.Errorf("the claim token expired at %s; ask for a new bootstrap", bs.ExpiresAt.Format(time.RFC3339))
	}
	if err := validateDevice(o.Device); err != nil {
		return nil, fmt.Errorf("--device: %w", err)
	}
	store := Store{Dir: o.Dir}
	if _, err := store.Current(); err == nil && !o.Replace {
		return nil, fmt.Errorf("%s already holds an identity. To claim again, pass --replace", o.Dir)
	} else if err != nil && !errors.Is(err, ErrNotEnrolled) {
		return nil, err
	}

	nonce, err := loadOrMakeNonce(o.Dir)
	if err != nil {
		return nil, fmt.Errorf("cannot keep the claim nonce in %s: %w", o.Dir, err)
	}

	hc := &http.Client{Timeout: 60 * time.Second}
	if bs.CAPin != "" {
		pin, _ := ParsePin(bs.CAPin)
		hc.Transport = &http.Transport{TLSClientConfig: pinnedTLS(pin, o.Now), ForceAttemptHTTP2: true}
	}
	body, _ := json.Marshal(map[string]string{"entity_key": o.Device, "nonce": nonce})
	answer, err := claimWithRetry(ctx, hc, bs.ClaimURL, bs.ClaimToken, body, claimSleep)
	if err != nil {
		return nil, err
	}

	token, identity, err := splitClaimAnswer(answer, o.Device)
	if err != nil {
		return nil, fmt.Errorf("claim: the server's answer was not written: %w", err)
	}
	meta := Enrolment{
		Version:  ClaimBootstrapVersion,
		EnrolURL: bs.ClaimURL,
		CAPin:    bs.CAPin,
		Tenant:   bs.Tenant,
		Device:   o.Device,
	}
	if err := store.writeToken(token, identity, meta); err != nil {
		// The nonce stays: the next attempt gets a new token for it.
		return nil, fmt.Errorf("the claim succeeded but the token could not be written to %s (claim again: the same nonce gets a new token): %w", o.Dir, err)
	}
	_ = os.Remove(filepath.Join(o.Dir, nonceFile))
	syncDir(o.Dir)
	if err := removeBootstrap(o.BootstrapPath); err != nil {
		log.Printf("[enrol] note: %s was not removed (%v); it holds the fleet's claim token", o.BootstrapPath, err)
	}
	return &meta, nil
}

// loadOrMakeNonce returns the nonce kept in dir, creating and syncing one
// first if there is none. It must be on disk before the first request: a nonce
// that only lived in memory is lost exactly when it is needed.
func loadOrMakeNonce(dir string) (string, error) {
	p := filepath.Join(dir, nonceFile)
	if b, err := os.ReadFile(p); err == nil {
		if n := strings.TrimSpace(string(b)); len(n) == 43 {
			return n, nil
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	n := base64.RawURLEncoding.EncodeToString(raw)
	_ = os.Remove(p)
	if err := writeSynced(p, []byte(n), 0o600); err != nil {
		return "", err
	}
	syncDir(dir)
	return n, nil
}

// claimWithRetry posts the claim until it gets an answer to act on. A 429
// waits Retry-After; a network error or a 5xx backs off exponentially; the
// nonce makes both safe. Anything else is final.
func claimWithRetry(ctx context.Context, hc *http.Client, url, token string, body []byte, sleep func(context.Context, time.Duration) error) ([]byte, error) {
	backoff := time.Second
	for {
		answer, a := claimOnce(ctx, hc, url, token, body)
		var wait time.Duration
		switch {
		case a.retryAfter > 0:
			wait = a.retryAfter
		case a.transient:
			wait, backoff = backoff, min(backoff*2, claimBackoffMax)
		default:
			return answer, a.err
		}
		log.Printf("[enrol] claim: %v; retrying in %s", a.err, wait)
		if err := sleep(ctx, wait+jitter()); err != nil {
			return nil, fmt.Errorf("claim: %w (last error: %v)", err, a.err)
		}
	}
}

// attempt is how one claim request ended.
type attempt struct {
	err error
	// retryAfter > 0: rate limited, try again after it.
	retryAfter time.Duration
	// transient: a network error or a 5xx, worth retrying with backoff.
	transient bool
}

// claimOnce makes one request.
func claimOnce(ctx context.Context, hc *http.Client, url, token string, body []byte) ([]byte, attempt) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, attempt{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, attempt{err: ctx.Err()}
		}
		return nil, attempt{err: err, transient: true}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, attempt{err: err, transient: true}
	}
	if len(b) > maxBody {
		return nil, attempt{err: fmt.Errorf("claim: response over %d bytes", maxBody)}
	}
	switch c := resp.StatusCode; {
	case c == http.StatusCreated || c == http.StatusOK:
		return b, attempt{}
	case c == http.StatusTooManyRequests:
		return nil, attempt{err: errors.New("rate limited"), retryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	case c >= 500:
		return nil, attempt{err: fmt.Errorf("server answered %d: %s", c, serverError(b)), transient: true}
	case c == http.StatusConflict:
		return nil, attempt{err: fmt.Errorf("%w: %s. Revoke this device's token on the server, then claim again", ErrKeyTaken, serverError(b))}
	case c == http.StatusUnauthorized || c == http.StatusForbidden:
		return nil, attempt{err: fmt.Errorf("%w: the server refused the claim token (%d: %s)", ErrRefused, c, serverError(b))}
	case c == http.StatusBadRequest:
		return nil, attempt{err: fmt.Errorf("%w: %s", ErrBadRequest, serverError(b))}
	default:
		return nil, attempt{err: fmt.Errorf("claim: server answered %d: %s", c, serverError(b))}
	}
}

// splitClaimAnswer takes the token out of the server's answer and returns the
// rest as it came. The server is trusted to issue, not to be right: an answer
// for another device is not written.
func splitClaimAnswer(answer []byte, device string) (string, []byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(answer, &m); err != nil {
		return "", nil, fmt.Errorf("unreadable answer: %w", err)
	}
	var token string
	if raw, ok := m["token"]; !ok || json.Unmarshal(raw, &token) != nil || strings.TrimSpace(token) == "" {
		return "", nil, errors.New("the answer carries no token")
	}
	if raw, ok := m["entity_key"]; ok {
		var key string
		if json.Unmarshal(raw, &key) == nil && key != "" && key != device {
			return "", nil, fmt.Errorf("the token is for %q, not this device (%q)", key, device)
		}
	}
	delete(m, "token")
	identity, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", nil, err
	}
	return token, identity, nil
}
