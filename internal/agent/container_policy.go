package agent

import (
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/carlosprados/keystone/internal/metrics"
	"github.com/carlosprados/keystone/internal/recipe"
)

// ContainerPolicy decides what the agent does with a container recipe that
// reaches into the host: privileged mode, the host's network, or a bind mount
// of a path that controls the host.
type ContainerPolicy string

const (
	// ContainerPolicyPermissive runs it, and says so: a warning at each
	// apply and keystone_container_host_access_total. The default, because
	// such recipes exist (a device manager, a network probe) and turning them
	// away would break deployments that work today.
	ContainerPolicyPermissive ContainerPolicy = "permissive"
	// ContainerPolicyStrict refuses it: an apply is turned away before
	// anything stops, and a component already planned does not start.
	ContainerPolicyStrict ContainerPolicy = "strict"
)

// ParseContainerPolicy reads --container-policy.
func ParseContainerPolicy(s string) (ContainerPolicy, error) {
	switch p := ContainerPolicy(strings.ToLower(strings.TrimSpace(s))); p {
	case "", ContainerPolicyPermissive:
		return ContainerPolicyPermissive, nil
	case ContainerPolicyStrict:
		return p, nil
	}
	return "", fmt.Errorf("--container-policy %q: want permissive or strict", s)
}

// hostControlPaths are host paths whose bind mount, read-only or not, hands
// the container the host: its configuration and secrets, its boot, or a
// container runtime's socket or store, which start privileged containers on
// request. /etc, /dev, /proc and /sys have finer rules in hostControlMount.
var hostControlPaths = []string{
	"/etc", "/root", "/boot",
	"/var/run/docker.sock", "/run/docker.sock",
	"/run/containerd", "/var/run/containerd",
	"/run/podman", "/var/run/podman",
	"/var/lib/docker", "/var/lib/containerd",
}

// harmlessEtc are what containers routinely read from /etc. Read-only they
// give nothing away; writable they would set the host's name or resolver.
var harmlessEtc = map[string]bool{
	"/etc/localtime": true, "/etc/timezone": true, "/etc/hostname": true,
	"/etc/hosts": true, "/etc/resolv.conf": true, "/etc/machine-id": true,
}

// hostDisks are the device nodes that give raw memory or storage: whoever
// writes them owns the host regardless of what else is confined. A single
// serial port, I2C bus or GPIO chip is the reason edge containers mount /dev
// at all, and is not on this list.
var hostDisks = []string{
	"/dev/mem", "/dev/kmem", "/dev/port",
	"/dev/sd", "/dev/hd", "/dev/vd", "/dev/nvme", "/dev/mmcblk",
	"/dev/loop", "/dev/dm-", "/dev/mapper",
}

// containerHostAccess lists what in a container recipe reaches into the
// host, in words an operator can act on; nil for anything else.
func containerHostAccess(r *recipe.Recipe) []string {
	if r.Lifecycle.Run.Type != "container" {
		return nil
	}
	c := r.Lifecycle.Run.Container
	var found []string
	if c.Privileged {
		found = append(found, "privileged = true")
	}
	if strings.EqualFold(strings.TrimSpace(c.NetworkMode), "host") {
		found = append(found, `network_mode = "host"`)
	}
	for _, m := range c.Mounts {
		if t := strings.ToLower(strings.TrimSpace(m.Type)); t != "" && t != "bind" {
			continue
		}
		src := expandContainerMountEnv(m.Source)
		if !filepath.IsAbs(src) {
			continue
		}
		if why := hostControlMount(filepath.Clean(src), m.ReadOnly); why != "" {
			found = append(found, fmt.Sprintf("bind mount of %s (%s)", src, why))
		}
	}
	return found
}

// hostControlMount says why a bind mount of src hands the container the host,
// or "" when it does not.
func hostControlMount(src string, readOnly bool) string {
	under := func(p string) bool { return src == p || strings.HasPrefix(src, p+"/") }
	switch {
	case src == "/":
		return "the host's root"
	case under("/etc") && readOnly && harmlessEtc[src]:
		return ""
	case under("/dev"):
		if src == "/dev" {
			return "every device"
		}
		for _, d := range hostDisks {
			if strings.HasPrefix(src, d) {
				return "raw memory or storage"
			}
		}
		return ""
	case src == "/proc" || src == "/sys":
		return "the host's kernel interface"
	case under("/proc") || under("/sys"):
		if readOnly {
			return ""
		}
		return "writable kernel interface"
	}
	for _, p := range hostControlPaths {
		if under(p) {
			return "under " + p
		}
	}
	return ""
}

// checkContainerPolicy applies the policy to one component. A permissive
// agent warns only when warn is set, which the plan load does once per apply;
// a component start would otherwise repeat it at every restart.
func (a *Agent) checkContainerPolicy(name string, r *recipe.Recipe, warn bool) error {
	found := containerHostAccess(r)
	if len(found) == 0 {
		return nil
	}
	if a.containerPolicy == ContainerPolicyStrict {
		if warn {
			metrics.ObserveContainerHostAccess("refused")
		}
		return fmt.Errorf("component %s reaches into the host (%s), which --container-policy=strict refuses",
			name, strings.Join(found, ", "))
	}
	if warn {
		metrics.ObserveContainerHostAccess("allowed")
		log.Printf("[agent] WARNING component %s reaches into the host: %s. Allowed by --container-policy=permissive; strict would refuse it",
			name, strings.Join(found, ", "))
	}
	return nil
}
