package agent

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/carlosprados/keystone/internal/state"
)

// Seams, for tests.
var (
	bootIDPath = "/proc/sys/kernel/random/boot_id"
	procRoot   = "/proc"
)

// currentIdentity reads who holds pid right now, in this boot.
func currentIdentity(name string, pid int) (state.ProcessIdentity, bool) {
	boot, err := os.ReadFile(bootIDPath)
	if err != nil || pid <= 0 {
		return state.ProcessIdentity{}, false
	}
	stat, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", procRoot, pid))
	if err != nil {
		return state.ProcessIdentity{}, false
	}
	// comm, field 2, is in parentheses and may hold spaces or ')': count
	// fields from the last ')'. starttime is field 22, the 20th after it.
	s := string(stat)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return state.ProcessIdentity{}, false
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return state.ProcessIdentity{}, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return state.ProcessIdentity{}, false
	}
	return state.ProcessIdentity{Name: name, PID: pid, BootID: strings.TrimSpace(string(boot)), StartTicks: ticks}, true
}

// sameProcess says whether pid is still the process id was taken from.
func sameProcess(id state.ProcessIdentity) bool {
	now, ok := currentIdentity(id.Name, id.PID)
	return ok && now.BootID == id.BootID && now.StartTicks == id.StartTicks
}

// survivorIdentities indexes a snapshot's identities by component, or returns
// nil for a snapshot written before identities were recorded.
func survivorIdentities(snap state.Snapshot) map[string]state.ProcessIdentity {
	if !snap.ProcessesPinned {
		return nil
	}
	out := make(map[string]state.ProcessIdentity, len(snap.Processes))
	for _, p := range snap.Processes {
		out[p.Name] = p
	}
	return out
}

// stillOurs says whether the survivor recorded for name can still be signalled
// or adopted as pid. Without recorded identities (an older snapshot) only the
// init-orphan test applies, as before; with them, pid must also be the very
// process recorded, and one recorded without an identity is nobody's.
func (a *Agent) stillOurs(name string, pid int) bool {
	if a.survivorIDs == nil {
		return true
	}
	id, ok := a.survivorIDs[name]
	return ok && id.PID == pid && sameProcess(id)
}
