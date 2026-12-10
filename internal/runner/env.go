package runner

import (
	"os"
	"strings"
)

// withheld are the agent's variables a component must not inherit.
//
// The MQTT password and the path to the MQTT client key are the agent's own
// credentials to its control plane. A component that needs the device's
// identity asks for it in its recipe (device_identity) and gets it as files.
//
// The dynamic loader's variables decide what code runs inside every
// component, hooks and health checks included, some of them as root. Whatever
// set them on the agent (a unit file, a debugging session, a shell profile)
// is not a decision about any component. A recipe that needs one declares it
// in [lifecycle.run.exec.env], which is passed as declared.
var withheld = []string{
	"KEYSTONE_MQTT_PASS", "KEYSTONE_MQTT_TLS_KEY",
	"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT",
}

// InheritedEnv is the agent's environment as a component, its health checks
// and its hooks receive it, followed by extra.
func InheritedEnv(extra ...string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(extra))
	for _, kv := range env {
		if !isWithheld(kv) {
			out = append(out, kv)
		}
	}
	return append(out, extra...)
}

func isWithheld(kv string) bool {
	name, _, _ := strings.Cut(kv, "=")
	for _, w := range withheld {
		if name == w {
			return true
		}
	}
	return false
}
