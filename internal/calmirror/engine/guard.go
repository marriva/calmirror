package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/icskit"
)

// guardAllows reports whether calmirror may rewrite or delete the existing copy
// obj, and the reason when it may not.
//
// A copy that has become an invitation is the one thing the mirror must never
// touch: rewriting it sends the attendees another iTIP message, and deleting it
// sends a cancellation. calmirror did not send the first invitation and must not
// send either of the others, so the answer rests on two independent signals
// (§9.3):
//
//   - obj.ScheduleTag, when the server reports one in its listing, is the
//     server's own word that the object is a scheduling object;
//   - body, when the run read it, is checked for ORGANIZER/ATTENDEE by parsing,
//     never by looking for those words in the bytes: a SUMMARY that happens to
//     contain "ATTENDEE: bob" is not an invitation.
//
// When neither signal is available the copy cannot be verified, and an
// unverified copy is not touched: the guard fails closed. body is nil exactly
// when the run did not read the copy this time.
func guardAllows(obj caldavkit.Object, body []byte) (bool, string) {
	if obj.ScheduleTag != "" {
		return false, fmt.Sprintf(
			"target object %s carries schedule-tag %q: the copy is an invitation and must not be rewritten or deleted",
			obj.Href, obj.ScheduleTag)
	}
	if len(body) == 0 {
		return false, fmt.Sprintf(
			"target object %s could not be verified: the server reports no schedule-tag and the copy's body was not read",
			obj.Href)
	}
	if icskit.HasSchedulingProps(body) {
		return false, fmt.Sprintf(
			"target object %s carries ATTENDEE or ORGANIZER: the copy is a scheduling object and must not be rewritten or deleted",
			obj.Href)
	}
	return true, ""
}

// foreignEdit reports whether the copy's current ETag is one calmirror never
// recorded: neither the last stable ETag nor the one its own last write was
// pending on. A copy edited from outside is the only kind that can have become
// an invitation without the listing saying so, which is why its body — and only
// its body — is read.
//
// A listing without an ETag is an edit from outside for the same reason: nothing
// proves the copy is the one calmirror wrote, and an unverifiable copy is not
// treated as calmirror's own.
func foreignEdit(st *state.ObjectState, obj caldavkit.Object) bool {
	if st == nil || obj.ETag == "" {
		return true
	}
	return obj.ETag != st.TargetETag && obj.ETag != st.PendingETag
}

// copyMayBeWritten is the guard as a decision needs it: may the existing copy
// tgt, remembered by st, be rewritten or deleted? src carries the copy's body
// when the run read it, and why the read failed when it did.
//
// The two guard signals are consulted in the order §9.3 gives them, and the
// state answers the question the body would otherwise have to: a copy whose ETag
// still matches calmirror's own write (or the write it is pending on) is exactly
// the object the run wrote, so its body cannot have gained an ATTENDEE since and
// no read is needed. Anything else is unverified, and unverified is refused.
func copyMayBeWritten(src source, tgt caldavkit.Object, st *state.ObjectState) (bool, string) {
	if tgt.ScheduleTag != "" {
		return guardAllows(tgt, nil)
	}
	if src.guardErr != nil {
		return false, fmt.Sprintf(
			"target object %s could not be verified: reading the copy failed: %v", tgt.Href, src.guardErr)
	}
	if len(src.guardBody) > 0 {
		return guardAllows(tgt, src.guardBody)
	}
	if st == nil || foreignEdit(st, tgt) {
		// No record, or a record this ETag does not match: nothing verifies the
		// copy, so it stays alone.
		return guardAllows(tgt, nil)
	}
	return true, ""
}

// readCopy reads the copy's body when — and only when — its ETag is not one
// calmirror wrote: an edit from outside is the only way a copy becomes an
// invitation without the listing saying so. An unchanged copy is never read, so
// a no-op run still makes two listings and nothing else.
//
// A record with a TargetETag but no PendingETag is a copy calmirror never
// wrote: adoption records the listing's ETag so the next run is quiet, but that
// ETag only says "this is the copy that was listed", not "calmirror wrote this
// body". The first run that could write it — a changed source, a changed rule,
// a deletion — has to verify the body through the guard first, or a copy that
// was already an invitation at adoption (or changed without moving its ETag)
// would be rewritten unverified.
func (r *Runner) readCopy(
	ctx context.Context,
	client CollectionClient,
	tgt *caldavkit.Object,
	st *state.ObjectState,
) ([]byte, error) {
	if tgt == nil || st == nil {
		return nil, nil
	}
	if !foreignEdit(st, *tgt) && st.PendingETag != "" {
		return nil, nil
	}
	body, _, err := client.GetObject(ctx, tgt.Href)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// reportBlocked records a copy the guard refused. The run writes nothing, counts
// the object as skipped, and leaves an entry with the UID and href an operator
// can act on; a blocked copy never turns into a failed run.
func reportBlocked(result *Result, now time.Time, uid, href, reason string) {
	result.Errors = append(result.Errors, entryFor(now, "guard", uid, href, errors.New(reason)))
	countAction(&result.Counters, ActionBlocked)
}
