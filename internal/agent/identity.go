package agent

import (
	"fmt"

	"github.com/carlosprados/keystone/internal/recipe"
)

// identityEnv is the device identity a recipe asked for, or nothing.
func (a *Agent) identityEnv(r *recipe.Recipe) []string {
	if !r.Lifecycle.Run.DeviceIdentity {
		return nil
	}
	return a.opts.DeviceIdentityEnv
}

// checkDeviceIdentity refuses a device_identity the agent cannot honour.
// Starting the component without it would have it fall back to whatever it
// does unenrolled — for an updater, claiming an identity of its own, which the
// server refuses because the device already has one.
func (a *Agent) checkDeviceIdentity(r *recipe.Recipe) error {
	if !r.Lifecycle.Run.DeviceIdentity {
		return nil
	}
	if t := r.Lifecycle.Run.Type; t != "" && t != "process" {
		return fmt.Errorf("device_identity is for processes only; a %s does not see the agent's files", t)
	}
	if len(a.opts.DeviceIdentityEnv) == 0 {
		return fmt.Errorf("device_identity is set, but this agent has no device identity: start it with --enrol-dir")
	}
	return nil
}
