package runner

import (
	"strings"
	"testing"
)

// TestTheAgentsMQTTSecretsAreNotInherited: a component gets the agent's
// environment minus its credentials to the control plane.
func TestTheAgentsMQTTSecretsAreNotInherited(t *testing.T) {
	t.Setenv("KEYSTONE_MQTT_PASS", "s3cret")
	t.Setenv("KEYSTONE_MQTT_TLS_KEY", "/etc/keystone/device.key")
	t.Setenv("KEYSTONE_MQTT_BROKER", "tcp://b:1883")
	env := strings.Join(InheritedEnv("EXTRA=1"), "\n")
	for _, gone := range []string{"KEYSTONE_MQTT_PASS=", "KEYSTONE_MQTT_TLS_KEY="} {
		if strings.Contains(env, gone) {
			t.Errorf("%s reached the component", gone)
		}
	}
	for _, kept := range []string{"KEYSTONE_MQTT_BROKER=tcp://b:1883", "EXTRA=1"} {
		if !strings.Contains(env, kept) {
			t.Errorf("%s did not reach the component", kept)
		}
	}
}

// TestTheLoaderVariablesAreNotInherited: LD_PRELOAD and friends set on the
// agent do not reach a component; declared by the recipe, they do.
func TestTheLoaderVariablesAreNotInherited(t *testing.T) {
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("LD_LIBRARY_PATH", "/tmp/lib")
	t.Setenv("LD_AUDIT", "/tmp/audit.so")
	env := strings.Join(InheritedEnv("LD_LIBRARY_PATH=/opt/app/lib"), "\n")
	for _, gone := range []string{"LD_PRELOAD=", "LD_AUDIT=", "LD_LIBRARY_PATH=/tmp/lib"} {
		if strings.Contains(env, gone) {
			t.Errorf("%s reached the component", gone)
		}
	}
	if !strings.Contains(env, "LD_LIBRARY_PATH=/opt/app/lib") {
		t.Error("the recipe's own LD_LIBRARY_PATH did not reach the component")
	}
}
