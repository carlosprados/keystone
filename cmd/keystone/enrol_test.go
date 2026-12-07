package main

import (
	"os"
	"path/filepath"
	"testing"
)

func enrolDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gen := filepath.Join(dir, "gen-1")
	if err := os.Mkdir(gen, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"version":1,"enrolUrl":"https://e.example","caPin":"sha256:00","tenant":"acme","device":"pi-1"}`
	if err := os.WriteFile(filepath.Join(gen, "enrolment.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen-1", filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestEnrolmentFillsTheMQTTIdentity(t *testing.T) {
	dir := enrolDir(t)
	var tenant, device, cert, key, ca string
	if _, err := applyEnrolment(dir, mqttIdentity{&tenant, &device, &cert, &key, &ca, new(string), new(string), new(string)}); err != nil {
		t.Fatal(err)
	}
	if tenant != "acme" || device != "pi-1" {
		t.Errorf("identity %s/%s, want acme/pi-1", tenant, device)
	}
	if cert != filepath.Join(dir, "current", "device.crt") || key != filepath.Join(dir, "current", "device.key") || ca != filepath.Join(dir, "current", "broker-ca.pem") {
		t.Errorf("TLS paths not taken through current/: %s %s %s", cert, key, ca)
	}
}

// TestEnrolmentRefusesAConflictingSetting: a device ID that disagrees with the
// certificate would put the device under topics its certificate does not
// cover, and the broker would drop its publishes silently.
func TestEnrolmentRefusesAConflictingSetting(t *testing.T) {
	dir := enrolDir(t)
	for name, id := range map[string]func() mqttIdentity{
		"device ID": func() mqttIdentity {
			d := "pi-2"
			return mqttIdentity{new(string), &d, new(string), new(string), new(string), new(string), new(string), new(string)}
		},
		"tenant": func() mqttIdentity {
			tn := "other"
			return mqttIdentity{&tn, new(string), new(string), new(string), new(string), new(string), new(string), new(string)}
		},
		"TLS cert": func() mqttIdentity {
			c := "/etc/x.pem"
			return mqttIdentity{new(string), new(string), &c, new(string), new(string), new(string), new(string), new(string)}
		},
	} {
		if _, err := applyEnrolment(dir, id()); err == nil {
			t.Errorf("a conflicting %s was accepted", name)
		}
	}
	same := "pi-1"
	if _, err := applyEnrolment(dir, mqttIdentity{new(string), &same, new(string), new(string), new(string), new(string), new(string), new(string)}); err != nil {
		t.Errorf("a device ID that matches was refused: %v", err)
	}
	if _, err := applyEnrolment(t.TempDir(), mqttIdentity{new(string), new(string), new(string), new(string), new(string), new(string), new(string), new(string)}); err == nil {
		t.Error("an empty directory was accepted as an enrolment")
	}
}

func tokenEnrolDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gen := filepath.Join(dir, "gen-1")
	if err := os.Mkdir(gen, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"version":2,"kind":"token","enrolUrl":"https://c.example/claim","tenant":"acme","device":"pi-1"}`
	for name, body := range map[string]string{"enrolment.json": meta, "device.token": "wos_x"} {
		if err := os.WriteFile(filepath.Join(gen, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("gen-1", filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestATokenIdentityConnectsAsTheDevice: user = device, password read from
// the token file through current/, so a re-issued token needs no restart.
func TestATokenIdentityConnectsAsTheDevice(t *testing.T) {
	dir := tokenEnrolDir(t)
	var tenant, device, cert, key, ca, user, pass, passFile string
	if _, err := applyEnrolment(dir, mqttIdentity{&tenant, &device, &cert, &key, &ca, &user, &pass, &passFile}); err != nil {
		t.Fatal(err)
	}
	if user != "pi-1" || passFile != filepath.Join(dir, "current", "device.token") {
		t.Errorf("user %q, password file %q", user, passFile)
	}
	if cert != "" || key != "" {
		t.Errorf("a token identity set a client certificate: %q %q", cert, key)
	}
}

func TestATokenIdentityRefusesConflictingCredentials(t *testing.T) {
	dir := tokenEnrolDir(t)
	other, pw, crt := "someone", "secret", "/etc/x.pem"
	for name, id := range map[string]mqttIdentity{
		"--mqtt-user":     {new(string), new(string), new(string), new(string), new(string), &other, new(string), new(string)},
		"--mqtt-pass":     {new(string), new(string), new(string), new(string), new(string), new(string), &pw, new(string)},
		"--mqtt-tls-cert": {new(string), new(string), &crt, new(string), new(string), new(string), new(string), new(string)},
	} {
		if _, err := applyEnrolment(dir, id); err == nil {
			t.Errorf("%s was accepted alongside a token identity", name)
		}
	}
	same := "pi-1"
	if _, err := applyEnrolment(dir, mqttIdentity{new(string), new(string), new(string), new(string), new(string), &same, new(string), new(string)}); err != nil {
		t.Errorf("--mqtt-user equal to the device was refused: %v", err)
	}
}
