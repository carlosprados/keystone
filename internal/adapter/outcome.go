package adapter

import "errors"

// ApplyOutcome says what an apply left on the device. It exists because the
// error text alone could not: "apply failed" and "apply failed and was rolled
// back" leave a device in opposite states, and a controller running a campaign
// has to tell them apart without parsing prose.
type ApplyOutcome string

const (
	// OutcomeApplied: the new plan is in effect and every component it started
	// came up (and, where the recipe asks for it, stayed) healthy.
	OutcomeApplied ApplyOutcome = "applied"
	// OutcomeRejected: refused before anything on the device changed — an
	// invalid plan, a recipe that does not verify, another apply in progress.
	OutcomeRejected ApplyOutcome = "rejected"
	// OutcomeFailed: the apply failed and there was nothing to roll back to
	// (the first plan, or a re-apply of the plan already in effect). The
	// device is as the failed apply left it: read the plan status.
	OutcomeFailed ApplyOutcome = "failed"
	// OutcomeRolledBack: the apply failed and the previous plan is running
	// again.
	OutcomeRolledBack ApplyOutcome = "rolled_back"
	// OutcomeRollbackFailed: the apply failed and so did re-applying the
	// previous plan. The device needs attention.
	OutcomeRollbackFailed ApplyOutcome = "rollback_failed"
	// OutcomeRollbackRefused: the apply failed and the rollback was not
	// attempted because it would cross a declared state migration.
	OutcomeRollbackRefused ApplyOutcome = "rollback_refused"
)

// ApplyError carries the outcome of a failed apply. The message is unchanged
// from before it existed, so a caller reading only Error() sees no difference.
type ApplyError struct {
	Outcome ApplyOutcome
	Err     error
}

func (e *ApplyError) Error() string { return e.Err.Error() }
func (e *ApplyError) Unwrap() error { return e.Err }

// OutcomeOf classifies the error an apply returned. An error that carries no
// outcome was returned before the apply touched the device, so it is a
// rejection.
func OutcomeOf(err error) ApplyOutcome {
	if err == nil {
		return OutcomeApplied
	}
	var ae *ApplyError
	if errors.As(err, &ae) {
		return ae.Outcome
	}
	return OutcomeRejected
}

// ApplyReport records the most recent apply that was not a dry run, so its
// outcome can be read back when the reply to the command itself was lost.
type ApplyReport struct {
	// At is when the apply finished, RFC 3339.
	At      string       `json:"at"`
	Outcome ApplyOutcome `json:"outcome"`
	Error   string       `json:"error,omitempty"`
}
