package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/carlosprados/keystone/internal/clock"
	"github.com/carlosprados/keystone/internal/enrol"
	"github.com/carlosprados/keystone/internal/security"
)

// enrolCommand is the mode that turns a bootstrap file into a device identity.
const enrolCommand = "enrol"

// runEnrol implements `keystone enrol`. It runs once, on the device, before the
// agent is configured to use the identity with --enrol-dir.
func runEnrol(args []string) int {
	fs := flag.NewFlagSet("keystone enrol", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `Usage: keystone enrol --bootstrap <file> [--dir <dir>] [--device <id>] [--replace]

Enrol this device. What happens depends on the bootstrap file's version:

  version 1, certificate: generate a P-256 key that never leaves the device,
  send a certificate request to the enrolment server named in the file,
  trusting only the CA pinned there, and store the certificate, key and
  broker CA. The token is single-use. The agent renews the certificate.

  version 2, token claim: exchange the fleet's claim token for this device's
  own token, and store it with the server's description of the device. The
  same file can go on every device of a fleet; --device names this one. A
  retry after a lost answer is safe: a nonce kept in --dir lets the server
  issue the token again.

The bootstrap file is deleted on success. Then run the agent with --enrol-dir
(KEYSTONE_ENROL_DIR) set to the same directory: it takes its MQTT identity,
tenant and device ID from there.

`)
		fs.PrintDefaults()
	}
	bootstrap := fs.String("bootstrap", "", "Bootstrap file from the operator (required)")
	dir := fs.String("dir", os.Getenv("KEYSTONE_ENROL_DIR"), "Directory for the identity (or KEYSTONE_ENROL_DIR)")
	replace := fs.Bool("replace", false, "Enrol over an existing identity, with a new token: after a refused renewal or an expired certificate")
	timeout := fs.Duration("timeout", 5*time.Minute, "Give up after this long, including waits the server asks for")
	device := fs.String("device", os.Getenv("KEYSTONE_MQTT_DEVICE_ID"), "This device's ID, for a version 2 bootstrap (or KEYSTONE_MQTT_DEVICE_ID)")
	allowHTTP := fs.Bool("allow-http", false, "Accept a plain http claim URL in a version 2 bootstrap. The tokens then cross the network in the clear: closed lab networks only")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *bootstrap == "" || *dir == "" {
		fs.Usage()
		return 2
	}

	policy := clock.PolicyHighWater
	if p := os.Getenv("KEYSTONE_CLOCK_POLICY"); p != "" {
		var err error
		if policy, err = clock.ParsePolicy(p); err != nil {
			fmt.Fprintf(os.Stderr, "enrol: %v\n", err)
			return 1
		}
	}
	clk := clock.New(policy, filepath.Join("runtime", "state"))

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	raw, err := os.ReadFile(*bootstrap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "enrol: %v\n", err)
		return 1
	}
	if v, err := enrol.BootstrapVersionOf(raw); err == nil && v == enrol.ClaimBootstrapVersion {
		return runClaim(ctx, *bootstrap, raw, *dir, *device, *replace, *allowHTTP, clk.Now)
	}
	if *allowHTTP {
		fmt.Fprintln(os.Stderr, "enrol: --allow-http applies to a version 2 (claim) bootstrap only; a certificate enrolment is always https")
		return 2
	}
	e, err := enrol.Enrol(ctx, enrol.Options{
		BootstrapPath: *bootstrap,
		Bootstrap:     raw,
		Dir:           *dir,
		Replace:       *replace,
		Now:           clk.Now,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "enrol: %v\n", err)
		return 1
	}

	store := enrol.Store{Dir: *dir}
	fmt.Printf("enrolled %s/%s; certificate valid until %s, renewed after %s\n",
		e.Tenant, e.Device, e.NotAfter.Format(time.RFC3339), e.RenewAfter.Format(time.RFC3339))
	fmt.Printf("identity in %s\n", filepath.Join(*dir, "current"))
	fmt.Printf("run the agent with: KEYSTONE_ENROL_DIR=%s (and --mqtt-broker)\n", *dir)

	// Said now rather than at the agent's next start, which would refuse it.
	if err := security.CheckTransportSeparation(os.Getenv("KEYSTONE_TRUST_BUNDLE"), store.BrokerCAPath(), store.CertPath()); err != nil {
		fmt.Fprintf(os.Stderr, "enrol: WARNING the agent will refuse to start with this identity: %v\n", err)
		return 1
	}
	return 0
}

// applyTokenIdentity sets the MQTT credentials from a token enrolment: the
// device ID as user name, and the token, read from its file at every
// connection so a re-issued token is used without a restart.
func applyTokenIdentity(dir string, store enrol.Store, e *enrol.Enrolment, id mqttIdentity) error {
	if *id.cert != "" || *id.key != "" {
		return fmt.Errorf("--mqtt-tls-cert/--mqtt-tls-key are set, but the identity in %s is a token: it connects with a user name and the token, not a client certificate; remove them", dir)
	}
	if *id.user != "" && *id.user != e.Device {
		return fmt.Errorf("--mqtt-user is %q but the identity in %s connects as %q; remove it, the enrolment provides it", *id.user, dir, e.Device)
	}
	if *id.pass != "" {
		return fmt.Errorf("--mqtt-pass (KEYSTONE_MQTT_PASS) is set, but the identity in %s provides the password; remove it", dir)
	}
	*id.user = e.Device
	*id.passFile = store.TokenPath()
	return nil
}

// runClaim enrols by token claim (bootstrap version 2).
func runClaim(ctx context.Context, bootstrap string, raw []byte, dir, device string, replace, allowHTTP bool, now func() time.Time) int {
	if device == "" {
		fmt.Fprintln(os.Stderr, "enrol: a claim bootstrap does not name the device: pass --device (or KEYSTONE_MQTT_DEVICE_ID)")
		return 2
	}
	if allowHTTP {
		fmt.Fprintln(os.Stderr, "enrol: WARNING --allow-http: the claim token and the device token cross the network in the clear")
	}
	e, err := enrol.Claim(ctx, enrol.ClaimOptions{
		BootstrapPath: bootstrap,
		Bootstrap:     raw,
		Dir:           dir,
		Device:        device,
		Replace:       replace,
		AllowHTTP:     allowHTTP,
		Now:           now,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "enrol: %v\n", err)
		return 1
	}
	fmt.Printf("claimed a device token for %s/%s\n", e.Tenant, e.Device)
	fmt.Printf("identity in %s\n", filepath.Join(dir, "current"))
	fmt.Printf("run the agent with: KEYSTONE_ENROL_DIR=%s (and --mqtt-broker)\n", dir)
	return 0
}

// mqttIdentity is the part of the MQTT configuration an enrolment decides.
type mqttIdentity struct {
	tenant, deviceID, cert, key, ca *string
	user, pass, passFile            *string
}

// applyEnrolment fills the MQTT identity from the enrolment in dir.
//
// A value set explicitly that disagrees with the enrolment is refused rather
// than preferred: a device ID that differs from the certificate's name would
// put the device under topics its certificate does not cover, and the broker's
// ACL would drop its publishes without a word.
func applyEnrolment(dir string, id mqttIdentity) (*enrol.Store, error) {
	store := enrol.Store{Dir: dir}
	e, err := store.Current()
	if err != nil {
		return nil, fmt.Errorf("--enrol-dir %s: %w", dir, err)
	}
	for _, c := range []struct {
		name, want string
		got        *string
	}{
		{"--mqtt-tenant", e.Tenant, id.tenant},
		{"--mqtt-device-id", e.Device, id.deviceID},
	} {
		if *c.got != "" && *c.got != c.want {
			return nil, fmt.Errorf("%s is %q but the enrolment in %s is for %q; remove it, the enrolment provides it", c.name, *c.got, dir, c.want)
		}
		*c.got = c.want
	}
	if e.IdentityKind() == enrol.KindToken {
		return &store, applyTokenIdentity(dir, store, e, id)
	}
	for _, c := range []struct {
		name string
		got  *string
		path string
	}{
		{"--mqtt-tls-cert", id.cert, store.CertPath()},
		{"--mqtt-tls-key", id.key, store.KeyPath()},
		{"--mqtt-tls-ca", id.ca, store.BrokerCAPath()},
	} {
		if *c.got != "" && *c.got != c.path {
			return nil, fmt.Errorf("%s is set to %s, but --enrol-dir provides the MQTT identity; remove it", c.name, *c.got)
		}
		*c.got = c.path
	}
	return &store, nil
}
