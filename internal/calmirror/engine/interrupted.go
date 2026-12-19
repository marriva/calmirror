package engine

// A run can stop without finishing: a deploy sends SIGTERM, or the run reaches
// its own deadline (half the rule's interval). That is neither a failure —
// nothing is broken, and the next run repeats the work idempotently — nor a
// success. It has its own shape (§9.4.7):
//
//   - the records the run completed are saved, because the copies they describe
//     are already on the target server; forgetting them would make the next run
//     adopt or rewrite them;
//   - status.json says partial, and nothing else moves: the fail streak, the last
//     success, the counters and the errors stay what the last finished run left
//     them;
//   - no notification is sent, because nothing about the mirror changed.
//
// The alternative, treating an interruption as a failure, is visibly wrong on a
// routine deploy: the status page shows "context canceled", the counters of the
// last real run are replaced by zeros, and after after_failures interrupted runs
// the next success sends "the rule has failed N times in a row" about an outage
// that never happened.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

// InterruptedError reports a run that stopped because its context ended before
// it finished: a shutdown, or the run's own deadline. Callers recognise it with
// errors.As and must not treat it as a rule failure.
type InterruptedError struct {
	// RuleID is the rule whose run was interrupted.
	RuleID string
	// Cause is what ended the run. It wraps context.Canceled or
	// context.DeadlineExceeded, so errors.Is keeps working through it.
	Cause error
}

func (e *InterruptedError) Error() string {
	return fmt.Sprintf("calmirror: rule %q: the run was interrupted before it finished: %v", e.RuleID, e.Cause)
}

// Unwrap exposes the cause, so errors.Is(err, context.Canceled) still answers
// and the reason survives the typed error.
func (e *InterruptedError) Unwrap() error { return e.Cause }

// interrupted reports whether the run was stopped rather than one that failed.
//
// The run's own context is the only evidence, and it must be the run's: net/http
// and caldavkit's request timeout produce errors that satisfy
// errors.Is(err, context.DeadlineExceeded) while the run's context is perfectly
// alive, and a CalDAV server that stops answering is the failure the fail streak,
// the status errors and the after_failures alert exist for. The daemon's run
// context carries both the shutdown cancellation and the run deadline (half the
// interval), so both of the ruled cases still classify as interruptions.
func interrupted(ctx context.Context) bool {
	return ctx.Err() != nil
}

// saveInterrupted records a run that stopped early without calling it a failure.
// It keeps every record the run completed and writes status.json with partial
// set; the fail streak, the last success, the counters and the errors are left
// exactly as the last finished run wrote them.
//
// A state this build cannot write is joined to the returned error rather than
// replacing it: the caller still has to know the run was interrupted.
func (r *Runner) saveInterrupted(
	rule store.Rule,
	st *state.State,
	statuses status.Status,
	now time.Time,
	runID string,
	stateChanged bool,
	cause error,
) error {
	interruptedErr := &InterruptedError{RuleID: rule.ID, Cause: cause}
	var errs []error

	if stateChanged {
		// Every object the run finished is in st. Complete stays false: this
		// state is not the result of a run that finished, and the field says so
		// to whoever reads the file next.
		st.RunID = runID
		st.Complete = false
		if err := state.Save(r.deps.DataDir, *st); err != nil {
			errs = append(errs, fmt.Errorf("calmirror: rule %q: save state after an interrupted run: %w", rule.ID, err))
		}
	}
	if err := r.saveInterruptedStatus(statuses, rule.ID, now, runID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(append([]error{interruptedErr}, errs...)...)
}

// saveInterruptedStatus marks the run as partial and leaves everything else
// alone. last_run_at moves because the run did happen; it is the one fact an
// operator can act on ("the deploy landed in the middle of a run").
func (r *Runner) saveInterruptedStatus(statuses status.Status, ruleID string, now time.Time, runID string) error {
	ruleStatus := copyRuleStatus(statuses.Rules[ruleID])
	ruleStatus.LastRunAt = now
	ruleStatus.Partial = true

	statuses.Rules[ruleID] = ruleStatus
	statuses.RunID = runID
	if err := status.Save(r.deps.DataDir, statuses); err != nil {
		return fmt.Errorf("calmirror: rule %q: save status after an interrupted run: %w", ruleID, err)
	}
	return nil
}
