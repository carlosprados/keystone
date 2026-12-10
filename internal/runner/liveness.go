package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/client"

	sysrt "github.com/carlosprados/keystone/internal/runtime"
)

// LivenessChecker is implemented by runners that can say whether what a handle
// points at is still running, independently of the loop watching it exit.
//
// The answer has three values, and the third is the reason for the error:
// (true, nil) it runs, (false, nil) it definitely does not, and (_, err) the
// runtime could not be asked. A caller must not read an error as "dead": a
// containerd or CLI hiccup would then restart a healthy workload.
type LivenessChecker interface {
	Alive(ctx context.Context, h Handle) (bool, error)
}

// errNotOurHandle is returned when a handle reaches a runner that did not
// create it, which is a wiring bug rather than a verdict about the workload.
var errNotOurHandle = errors.New("handle does not belong to this runner")

// Alive reports whether the process is still running.
func (r *ProcessRunner) Alive(_ context.Context, h Handle) (bool, error) {
	ph, ok := h.(*ProcessHandle)
	if !ok {
		return false, errNotOurHandle
	}
	return sysrt.IsProcessRunning(ph.PID()), nil
}

// Alive asks containerd for the task's status. A task containerd no longer
// knows is a definite "not running"; Unknown is no verdict at all.
func (r *ContainerRunner) Alive(ctx context.Context, h Handle) (bool, error) {
	ch, ok := h.(*ContainerHandle)
	if !ok || ch.task == nil {
		return false, errNotOurHandle
	}
	st, err := ch.task.Status(ctx)
	if err != nil {
		if isNotFoundLike(err) {
			return false, nil
		}
		return false, err
	}
	switch st.Status {
	case client.Stopped:
		return false, nil
	case client.Unknown:
		return false, fmt.Errorf("containerd reports the task of %s as %q", ch.containerID, st.Status)
	default: // Running, Created, Paused, Pausing: the container exists and holds its process.
		return true, nil
	}
}

// Alive asks the CLI whether the container runs. A container the CLI does not
// know is a definite "not running"; any other failure is no verdict.
func (r *CLIRunner) Alive(ctx context.Context, h Handle) (bool, error) {
	ch, ok := h.(*CLIHandle)
	if !ok {
		return false, errNotOurHandle
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, r.cli, "inspect", "--format", "{{.State.Running}}", ch.containerID).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if strings.Contains(strings.ToLower(text), "no such") {
			return false, nil
		}
		return false, fmt.Errorf("%s inspect %s: %v: %s", r.cli, shortID(ch.containerID), err, text)
	}
	switch text {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s inspect %s answered %q", r.cli, shortID(ch.containerID), text)
}

// watchRetryDelay is how long a watcher that lost track of a container waits
// before looking again.
var watchRetryDelay = 2 * time.Second

// stillRunningAfterWatchError decides what a failed exit watch means. The
// watch failing (the CLI's wait killed, the daemon or containerd restarted,
// a broken event stream) says nothing about the container, and reading it as
// an exit made the supervision loop kill a healthy container and start
// another. It returns true when the watch should simply be resumed: the
// container still runs, or the runtime cannot say yet. It returns false only
// for a definite "not running", or when ctx is done.
func stillRunningAfterWatchError(ctx context.Context, lc LivenessChecker, h Handle, watchErr error, logf func(string, ...any)) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		alive, err := lc.Alive(ctx, h)
		if err == nil && !alive {
			return false
		}
		if err == nil {
			logf("component=%s container_id=%s error=%v msg=lost the exit watch but the container still runs; watching again", h.Name(), shortID(h.ID()), watchErr)
			return true
		}
		logf("component=%s container_id=%s error=%v msg=lost the exit watch and cannot ask the runtime yet; not assuming it exited", h.Name(), shortID(h.ID()), err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(watchRetryDelay):
		}
	}
}
