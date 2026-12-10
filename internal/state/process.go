package state

// ProcessIdentity pins a PID to one process: the boot it ran in and when it
// started within that boot. A PID alone names whatever holds it now; after a
// reboot, or once the process has died and the number has been handed out
// again, that is someone else — often a system service, which like an orphaned
// component has init as its parent.
type ProcessIdentity struct {
	Name   string `json:"name"`
	PID    int    `json:"pid"`
	BootID string `json:"boot_id"`
	// StartTicks is field 22 of /proc/<pid>/stat: clock ticks since boot.
	StartTicks uint64 `json:"start_ticks"`
}
