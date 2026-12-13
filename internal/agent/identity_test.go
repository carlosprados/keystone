package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/recipe"
)

var testIdentityEnv = []string{
	"KEYSTONE_DEVICE_ID=pi-1",
	"KEYSTONE_TENANT=acme",
	"KEYSTONE_DEVICE_TOKEN_FILE=/var/lib/keystone/enrol/current/device.token",
}

// TestOnlyARecipeThatAsksSeesTheIdentity: a component with device_identity
// gets KEYSTONE_DEVICE_* in its process and its install hook; one without
// gets neither, and no component gets the agent's MQTT password.
func TestOnlyARecipeThatAsksSeesTheIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	t.Setenv("KEYSTONE_MQTT_PASS", "agent-secret")
	dir := t.TempDir()
	chdir(t, dir)

	recipeFor := func(name string, ask bool) string {
		p := filepath.Join(dir, name+".recipe.toml")
		writeFile(t, p, `
[metadata]
name = "com.example.`+name+`"
version = "1.0.0"

[lifecycle.install]
script = "env > `+filepath.Join(dir, name+".install.env")+`"

[lifecycle.run]
type = "process"
restart_policy = "never"
device_identity = `+map[bool]string{true: "true", false: "false"}[ask]+`

[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", "env > `+filepath.Join(dir, name+".run.env")+`; exec sleep 60"]
`)
		return p
	}
	plan := filepath.Join(dir, "plan.toml")
	writeFile(t, plan, "[[components]]\nname = \"asks\"\nrecipe = \""+recipeFor("asks", true)+
		"\"\n\n[[components]]\nname = \"plain\"\nrecipe = \""+recipeFor("plain", false)+"\"\n")

	a := New(Options{InsecureSkipVerify: true, DeviceIdentityEnv: testIdentityEnv})
	t.Cleanup(func() { _ = a.Close() })
	if err := a.ApplyPlan(plan, false); err != nil {
		t.Fatal(err)
	}

	read := func(f string) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(filepath.Join(dir, f)); err == nil && len(b) > 0 {
				return string(b)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s was never written", f)
		return ""
	}
	for _, f := range []string{"asks.install.env", "asks.run.env"} {
		env := read(f)
		for _, kv := range testIdentityEnv {
			if !strings.Contains(env, kv) {
				t.Errorf("%s: %s missing", f, kv)
			}
		}
	}
	for _, f := range []string{"asks.install.env", "asks.run.env", "plain.install.env", "plain.run.env"} {
		env := read(f)
		if strings.Contains(env, "agent-secret") {
			t.Errorf("%s: the agent's MQTT password reached the component", f)
		}
		if strings.HasPrefix(f, "plain") && strings.Contains(env, "KEYSTONE_DEVICE_") {
			t.Errorf("%s: a component that did not ask got the identity", f)
		}
	}
}

func TestDeviceIdentityIsRefusedWhereItCannotBeHonoured(t *testing.T) {
	r := func(runType string) *recipe.Recipe {
		x := &recipe.Recipe{}
		x.Lifecycle.Run.Type = runType
		x.Lifecycle.Run.DeviceIdentity = true
		return x
	}
	if err := newTestAgent(t, Options{}).checkDeviceIdentity(r("process")); err == nil {
		t.Error("device_identity accepted on an agent with no identity")
	}
	withID := newTestAgent(t, Options{DeviceIdentityEnv: testIdentityEnv})
	if err := withID.checkDeviceIdentity(r("container")); err == nil {
		t.Error("device_identity accepted on a container")
	}
	if err := withID.checkDeviceIdentity(r("")); err != nil {
		t.Errorf("device_identity refused on a process: %v", err)
	}
}
