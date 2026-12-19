package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

// The reasons a run records for holding its deletions back (§9.4.5). They are
// part of status.json and the admin page groups by them, so they are spelled
// once here and never built from a sentence.
const (
	// SuppressionReadErrors means the run could not read every source object:
	// a source it failed to read looks exactly like a source that is gone.
	SuppressionReadErrors = "read-errors"
	// SuppressionEmptySource means the source listing came back empty while the
	// rule remembers copies: the one case that needs a human to look.
	SuppressionEmptySource = "empty-source"
	// SuppressionShrink means the source lost more than a fifth of its objects
	// since the last-known-good run.
	SuppressionShrink = "shrink"
	// SuppressionThreshold means more candidates appeared than the per-run
	// budget allows.
	SuppressionThreshold = "threshold"
)

// The reasons a copy is a deletion candidate: the source object is no longer in
// the listing, or it is there but must not be copied. An object that fell out of
// the filter loses the copy it already has (§9.3 steps 5 and 6).
const (
	candidateSourceGone    = "source-gone"
	candidateCancelled     = "cancelled"
	candidatePrivate       = "private"
	candidateOutsideWindow = "outside-window"
)

// The reasons a copy of a rule is listed but not deleted by the rule-deletion
// flow. They are the guard's answers in the candidate list's vocabulary: a copy
// that became an invitation, and one whose body could not be read, are shown so
// the operator sees why they survive.
const (
	candidateInvitation = "invitation"
	candidateUnverified = "unverified"
)

// ErrListChanged reports that the copy list an operator confirmed is not the
// list the target holds now. Nothing is deleted: the operator approves a list,
// not a command to delete whatever is there.
var ErrListChanged = errors.New("calmirror: the confirmed copy list changed; nothing was deleted")

// Candidate is one target object a run would delete: a copy whose source object
// is gone, cancelled or no longer passes the rule's filter. The list is computed
// on the server from the current source listing and state — never accepted from
// a caller — because it is also the list an operator is asked to approve.
type Candidate struct {
	Href   string `json:"href"`
	UID    string `json:"uid"`
	Reason string `json:"reason"`
}

// Suppression is one safety guard that held a run's deletions back, as status
// records it. It is an alias so the web and notify layers can name the type
// without importing the status package.
type Suppression = status.Suppression

// CandidateHash is the confirmation token of a deletion list: the SHA-256 of the
// candidate hrefs, sorted, one per line, as lowercase hex. The admin form shows
// the operator exactly the list the server computed; the confirmation returns
// this token, and a run applies it only when its own recomputed list hashes to
// the same value. Sorting makes the token independent of listing order.
func CandidateHash(candidates []Candidate) string {
	hrefs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		hrefs = append(hrefs, candidate.Href)
	}
	slices.Sort(hrefs)

	var joined strings.Builder
	for _, href := range hrefs {
		joined.WriteString(href)
		joined.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(joined.String()))
	return hex.EncodeToString(sum[:])
}

// Candidates recomputes one rule's deletion list from the current source listing,
// the target listing and state, and returns it: this is the list the admin form
// shows, and the list a confirmation must match. It writes nothing and takes no
// run lock, so it can be served while a run of another rule is in progress; both
// machine files are read atomically, so it sees the state the last finished run
// left.
//
// The list is what a run would consider deleting, not what it would delete: the
// per-copy guard (§9.3.3) and the run's own budget still decide at deletion time.
// A copy that has become an invitation is listed and refused, not silently
// dropped, because the refusal is what the operator has to see.
//
// It reports a source object it cannot read as an error rather than leaving it
// out silently: a list an operator is asked to approve must not be quietly
// incomplete. A run, by contrast, suppresses its own deletions on a read error
// (SuppressionReadErrors) and keeps going.
func (r *Runner) Candidates(ctx context.Context, ruleID string) ([]Candidate, error) {
	if r.deps.Store == nil {
		return nil, errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return nil, errors.New("calmirror: engine: Deps.DataDir is required")
	}

	accounts := r.deps.Store.Accounts()
	rule, ok := findRule(accounts, ruleID)
	if !ok {
		return nil, fmt.Errorf("calmirror: rule %q does not exist", ruleID)
	}
	from, err := syncFrom(rule)
	if err != nil {
		return nil, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	st, err := state.Load(r.deps.DataDir)
	if err != nil {
		return nil, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	ruleState := st.Rules[rule.ID]
	if ruleState == nil {
		// A rule that never ran has no copies, so it has no candidates. The
		// empty value is used rather than written back: Candidates writes nothing.
		ruleState = &state.RuleState{RuleFP: ruleFingerprint(rule), Objects: map[string]*state.ObjectState{}}
	}

	clients := make(map[string]CollectionClient, 2)
	client, err := r.clientOf(accounts, rule.Source.Connection, clients)
	if err != nil {
		return nil, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	tgtClient, err := r.clientOf(accounts, rule.Target.Connection, clients)
	if err != nil {
		return nil, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	srcObjs, err := client.ListObjects(ctx, rule.Source.Calendar)
	if err != nil {
		return nil, fmt.Errorf("calmirror: rule %q: list source: %w", ruleID, err)
	}
	tgtObjs, err := tgtClient.ListObjects(ctx, rule.Target.Calendar)
	if err != nil {
		// The target listing is an input of the run's own decisions (a copy
		// edited from outside is read before it is judged), so a list computed
		// without it could not be the list the run recomputes.
		return nil, fmt.Errorf("calmirror: rule %q: list target: %w", ruleID, err)
	}
	targets := make(map[string]caldavkit.Object, len(tgtObjs))
	for _, object := range tgtObjs {
		key := canonicalHref(object.Href)
		if _, exists := targets[key]; !exists {
			targets[key] = object
		}
	}

	// A changed rule may have changed which objects it copies, so the listing's
	// unchanged ETag no longer proves an object is still a candidate; the scan
	// reads the bodies it needs to answer.
	ruleChanged := ruleState.RuleFP != ruleFingerprint(rule)
	return r.scanCandidates(ctx, rule, from, ruleState, srcObjs, targets, client, nil, ruleChanged)
}

// ruleCopy is one copy a rule owns in its target collection, as the
// rule-deletion screen and the confirmed deletion see it. record is the state
// entry when the rule remembers the copy; body carries the copy's bytes when the
// listing alone could not prove the copy is calmirror's own (state was lost) or
// when the guard had to read it (the copy's ETag is not one calmirror wrote).
type ruleCopy struct {
	href    string
	uid     string
	target  caldavkit.Object
	record  *state.ObjectState
	body    []byte
	bodyErr error
}

// ruleCopiesListing is everything RuleCopies and DeleteRuleCopies read, so both
// see one listing and one state: the list an operator confirms is the list the
// deletion checks.
type ruleCopiesListing struct {
	rule      store.Rule
	state     state.State
	ruleState *state.RuleState
	client    CollectionClient
	copies    []ruleCopy
}

// RuleCopies returns every copy one rule owns in its target collection: the
// copies its state remembers and the cm- objects that carry the rule's own
// X-CALMIRROR marker but were lost from state. This is the server's list for
// the "delete the rule and its copies" screen, and the list a confirmation has
// to match (§9.7): the browser is shown it, never asked for it.
//
// The list is not the deletion candidate list: those are copies a run would
// delete on its own because their source disappeared or fell out of the filter,
// and they are handled with the deletion budget. These are all the rule's copies
// whatever the source says, so only an explicit operator confirmation may delete
// them, and the budget does not apply. The guard does: a copy that became an
// invitation, or that cannot be verified, is listed with the reason and is never
// deleted.
func (r *Runner) RuleCopies(ctx context.Context, ruleID string) ([]Candidate, error) {
	listing, err := r.ruleCopiesFor(ctx, ruleID)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(listing.copies))
	for _, copy := range listing.copies {
		out = append(out, Candidate{Href: copy.href, UID: copy.uid, Reason: copyRefusalReason(copy)})
	}
	return out, nil
}

// DeleteRuleCopies deletes exactly the list an operator confirmed: all copies
// the rule owns, as RuleCopies computed them and the page showed them. It
// recomputes the list itself and refuses a hash that no longer matches, so a
// browser can neither add an href nor reuse an old approval.
//
// It runs under the rule's run lock (§9.4, "per-rule mutex"), so a scheduled run
// of the same rule cannot write the copies back in the middle of the deletion.
// Each copy passes the guard at the DELETE site (§9.3.3): an invitation, or a
// copy whose body cannot be read, stays where it is and is reported. The records
// of the deleted copies are dropped and the state is saved, so the next run does
// not read them as disappeared copies to restore — but a rule that is still
// enabled will recreate the copies it still wants, which is why the screen
// deletes the rule right after this.
func (r *Runner) DeleteRuleCopies(ctx context.Context, ruleID, runID, listHash string) (Result, error) {
	hash, err := normalizeCandidateHash(listHash)
	if err != nil {
		return Result{}, err
	}
	unlock, ok := r.tryLock(ruleID)
	if !ok {
		return Result{}, ErrAlreadyRunning
	}
	defer unlock()

	// The whole read-modify-write of state.json takes the same lock a run does:
	// a run of another rule that saved in between would be overwritten by this
	// one's stale view.
	r.persist.Lock()
	defer r.persist.Unlock()

	listing, err := r.ruleCopiesFor(ctx, ruleID)
	if err != nil {
		return Result{}, err
	}
	want := CandidateHash(candidatesOfCopies(listing.copies))
	if !strings.EqualFold(hash, want) {
		return Result{}, fmt.Errorf("%w: confirmed %s, the target holds %s", ErrListChanged, hash, want)
	}

	now := r.now()
	result := Result{}
	changed := false
	for _, copy := range listing.copies {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if allowed, reason := copyGuard(copy); !allowed {
			reportBlocked(&result, now, copy.uid, copy.href, reason)
			continue
		}
		if err := listing.client.DeleteObject(ctx, copy.href); err != nil && !isNotFound(err) {
			result.Errors = append(result.Errors, entryFor(now, "delete", copy.uid, copy.href, err))
			continue
		}
		result.Counters.Deleted++
		if copy.record != nil {
			delete(listing.ruleState.Objects, copy.uid)
			changed = true
		}
	}
	if changed {
		if err := state.Save(r.deps.DataDir, listing.state); err != nil {
			return result, fmt.Errorf("calmirror: rule %q: save state: %w", ruleID, err)
		}
	}
	r.log().Info("calmirror: rule copies deleted", "rule", listing.rule.ID, "run", runID,
		"deleted", result.Counters.Deleted, "kept", len(result.Errors))
	return result, nil
}

// ruleCopiesFor resolves the rule, its state, its target client and its copy
// list in one place, so the screen and the deletion cannot disagree about any of
// them.
func (r *Runner) ruleCopiesFor(ctx context.Context, ruleID string) (ruleCopiesListing, error) {
	var listing ruleCopiesListing
	if r.deps.Store == nil {
		return listing, errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return listing, errors.New("calmirror: engine: Deps.DataDir is required")
	}
	accounts := r.deps.Store.Accounts()
	rule, ok := findRule(accounts, ruleID)
	if !ok {
		return listing, fmt.Errorf("calmirror: rule %q does not exist", ruleID)
	}
	st, err := state.Load(r.deps.DataDir)
	if err != nil {
		return listing, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	ruleState := st.Rules[rule.ID]
	if ruleState == nil {
		// A rule that never ran owns no recorded copies; the marker pass below
		// can still find the ones it wrote before its state was lost.
		ruleState = &state.RuleState{Objects: map[string]*state.ObjectState{}}
	}
	if ruleState.Objects == nil {
		ruleState.Objects = map[string]*state.ObjectState{}
	}

	client, err := r.clientOf(accounts, rule.Target.Connection, make(map[string]CollectionClient, 1))
	if err != nil {
		return listing, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	tgtObjs, err := client.ListObjects(ctx, rule.Target.Calendar)
	if err != nil {
		// An unknown target is not an empty one: a list computed from a failed
		// listing could confirm the deletion of nothing while reporting success.
		return listing, fmt.Errorf("calmirror: rule %q: list target: %w", ruleID, err)
	}
	targets := make(map[string]caldavkit.Object, len(tgtObjs))
	for _, object := range tgtObjs {
		key := canonicalHref(object.Href)
		if _, exists := targets[key]; !exists {
			targets[key] = object
		}
	}

	copies, err := r.ruleCopies(ctx, rule, ruleState, targets, tgtObjs, client)
	if err != nil {
		return listing, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	return ruleCopiesListing{rule: rule, state: st, ruleState: ruleState, client: client, copies: copies}, nil
}

// ruleCopies builds the rule's copy list from the target listing: the recorded
// copies first, then the cm- objects whose marker names this rule but whose
// record is gone. Two rules can write the same target collection, so the marker
// is read for every unrecorded cm- object and only this rule's marker claims it.
func (r *Runner) ruleCopies(
	ctx context.Context,
	rule store.Rule,
	ruleState *state.RuleState,
	targets map[string]caldavkit.Object,
	tgtObjs []caldavkit.Object,
	client CollectionClient,
) ([]ruleCopy, error) {
	copies := make([]ruleCopy, 0, len(ruleState.Objects))
	seen := make(map[string]bool, len(tgtObjs))
	for _, uid := range slices.Sorted(maps.Keys(ruleState.Objects)) {
		record := ruleState.Objects[uid]
		if record == nil {
			continue
		}
		href := canonicalHref(record.TargetHref)
		target, exists := targets[href]
		if !exists || seen[href] {
			// The copy is already gone: that is the restore path's business, not
			// a copy to delete.
			continue
		}
		seen[href] = true
		body, bodyErr := r.readCopy(ctx, client, &target, record)
		copies = append(copies, ruleCopy{href: href, uid: uid, target: target, record: record, body: body, bodyErr: bodyErr})
	}

	for _, object := range tgtObjs {
		href := canonicalHref(object.Href)
		if seen[href] || !isCopyName(path.Base(href)) {
			continue
		}
		seen[href] = true
		data, _, err := client.GetObject(ctx, object.Href)
		if err != nil {
			return nil, fmt.Errorf("read copy %s: %w", href, err)
		}
		markerRule, uid, err := copyMarkers(data)
		if err != nil {
			return nil, fmt.Errorf("read copy %s: %w", href, err)
		}
		if markerRule != rule.ID {
			// A copy name without this rule's marker: another rule's copy, or
			// something a human made. It is not ours to delete.
			continue
		}
		copies = append(copies, ruleCopy{href: href, uid: uid, target: object, body: data})
	}

	slices.SortFunc(copies, func(a, b ruleCopy) int {
		return strings.Compare(a.href, b.href)
	})
	return copies, nil
}

// copyGuard answers the §9.3.3 question for one listed copy at the DELETE site.
func copyGuard(copy ruleCopy) (bool, string) {
	return copyMayBeWritten(source{
		href:      copy.href,
		uid:       copy.uid,
		guardBody: copy.body,
		guardErr:  copy.bodyErr,
	}, copy.target, copy.record)
}

// copyRefusalReason names the guard's answer for the screen, or "" when the copy
// may be deleted. The distinction matters to a person: an invitation is the
// attendee's, an unverifiable copy is the operator's to inspect.
func copyRefusalReason(copy ruleCopy) string {
	if allowed, _ := copyGuard(copy); allowed {
		return ""
	}
	if copy.target.ScheduleTag != "" || icskit.HasSchedulingProps(copy.body) {
		return candidateInvitation
	}
	return candidateUnverified
}

// candidatesOfCopies is the copy list in the candidate shape CandidateHash hashes,
// so the screen and the deletion use one digest.
func candidatesOfCopies(copies []ruleCopy) []Candidate {
	out := make([]Candidate, 0, len(copies))
	for _, copy := range copies {
		out = append(out, Candidate{Href: copy.href, UID: copy.uid})
	}
	return out
}

// ConfirmDelete records an operator's approval of one deletion list: the list// the admin form showed them, during the run named by runID, hashed by
// CandidateHash. It is a one-shot record in status.json: the next run either
// applies it — when its own recomputed candidates hash to the same value — or
// spends it without effect.
//
// A token that cannot be a SHA-256 digest of any list is refused here, because
// no run could ever match it. A well-formed token of the wrong list is stored
// and simply fails to apply: the run's own hash is the gate, since comparing the
// token against a list the server has not computed yet would approve nothing.
func (r *Runner) ConfirmDelete(ctx context.Context, ruleID, runID, listHash string) error {
	if r.deps.Store == nil {
		return errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return errors.New("calmirror: engine: Deps.DataDir is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hash, err := normalizeCandidateHash(listHash)
	if err != nil {
		return err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return errors.New("calmirror: confirm delete: the run id is required: a list that names no run cannot be approved")
	}
	if _, ok := findRule(r.deps.Store.Accounts(), ruleID); !ok {
		return fmt.Errorf("calmirror: rule %q does not exist", ruleID)
	}

	// The confirmation is written into status.json, so it takes the same lock a
	// run holds while it reads and rewrites the file: the record can never be
	// overwritten by a run's stale view of the status.
	r.persist.Lock()
	defer r.persist.Unlock()

	statuses, err := status.Load(r.deps.DataDir)
	if err != nil {
		// A status this build cannot read names no run at all; writing a fresh
		// one here would drop what the operator needs to see to run again.
		return fmt.Errorf("calmirror: rule %q: confirm delete: %w", ruleID, err)
	}
	if statuses.Rules == nil {
		statuses.Rules = map[string]*status.RuleStatus{}
	}
	ruleStatus := statuses.Rules[ruleID]
	if ruleStatus == nil {
		ruleStatus = &status.RuleStatus{}
	}
	ruleStatus.PendingConfirm = &status.PendingConfirm{RunID: runID, Hash: hash}
	statuses.Rules[ruleID] = ruleStatus
	if err := status.Save(r.deps.DataDir, statuses); err != nil {
		return fmt.Errorf("calmirror: rule %q: confirm delete: %w", ruleID, err)
	}
	return nil
}

// normalizeCandidateHash accepts the hex digest CandidateHash writes. Both cases
// are accepted and the result is lowercase, so a form may upper-case it.
func normalizeCandidateHash(listHash string) (string, error) {
	hash := strings.ToLower(strings.TrimSpace(listHash))
	decoded, err := hex.DecodeString(hash)
	if err != nil || len(decoded) != sha256.Size {
		return "", fmt.Errorf("calmirror: confirm delete: %q is not a SHA-256 hex digest of a candidate list", listHash)
	}
	return hash, nil
}

// sourceJudgment is what reading one source body told the run: the object's UID,
// why it is not a candidate for a copy ("" when it is), or that the body could
// not be read at all. The object loop fills it in and the deletion scan reads it,
// so a body is never fetched twice in one run.
type sourceJudgment struct {
	uid        string
	reason     string
	unreadable bool
}

// scanCandidates returns the deletion candidates of one rule from the source
// listing, the target listing and the state. known caches the object loop's
// reads: a run passes the judgments it made, so the scan fetches nothing; nil
// means the list is computed on its own (Candidates), in which case the scan
// reads the bodies it needs and reports a read failure to the caller.
//
// A record is a candidate when its source object is no longer listed, when the
// href now holds a different source object, or when the object is listed but is
// cancelled or outside the rule's filter. A record whose source object is listed
// with the ETag its token was built from, under an unchanged rule, and whose copy
// was not edited from outside, is left alone: the object was a candidate when the
// copy was written and nothing has moved since. The conditions are the run's own
// fast path, so the list an operator confirms is the list the next run recomputes.
func (r *Runner) scanCandidates(
	ctx context.Context,
	rule store.Rule,
	from time.Time,
	ruleState *state.RuleState,
	srcObjs []caldavkit.Object,
	targets map[string]caldavkit.Object,
	client CollectionClient,
	known map[string]sourceJudgment,
	ruleChanged bool,
) ([]Candidate, error) {
	listed := make(map[string]caldavkit.Object, len(srcObjs))
	for _, object := range srcObjs {
		key := canonicalHref(object.Href)
		if _, exists := listed[key]; !exists {
			listed[key] = object
		}
	}

	// Sorted so the form and the run report the same list in the same order
	// (the confirmation hashes the hrefs, so order does not change the token).
	candidates := make([]Candidate, 0)
	for _, uid := range slices.Sorted(maps.Keys(ruleState.Objects)) {
		record := ruleState.Objects[uid]
		if record == nil {
			continue
		}
		key := canonicalHref(record.SourceHref)
		if key == "" {
			// A record with no source href comes from a state rebuilt from the
			// target alone (Runner.Rebuild): it knows the copy but nothing about
			// its source, so it proves neither presence nor absence. Reporting
			// it as "source gone" would turn every rebuilt record into a
			// deletion candidate; the next run pairs it by UID and fills the
			// source side in.
			continue
		}
		object, present := listed[key]
		if !present {
			candidates = append(candidates, Candidate{Href: record.TargetHref, UID: uid, Reason: candidateSourceGone})
			continue
		}

		judgment, judged := known[key] // a nil map reads as "not known"
		if !judged {
			target, exists := targets[canonicalHref(record.TargetHref)]
			if exists && tokenHasETag(record.SourceToken, object.ETag) &&
				!ruleChanged && !foreignEdit(record, target) {
				continue
			}
			if known != nil {
				// Inside a run the object loop read every body this run needed.
				// A record it did not judge is one it could not match to a
				// listed object: leaving it alone is the safe answer, and the
				// run's read-errors guard covers the rest.
				continue
			}
			data, _, err := client.GetObject(ctx, object.Href)
			if err != nil {
				return nil, fmt.Errorf("calmirror: rule %q: read source object %s: %w", rule.ID, key, err)
			}
			sourceUID, err := icskit.SourceUID(data)
			if err != nil {
				return nil, fmt.Errorf("calmirror: rule %q: read source object %s: %w", rule.ID, key, err)
			}
			reason, err := r.exclusion(rule, data, from)
			if err != nil {
				return nil, fmt.Errorf("calmirror: rule %q: read source object %s: %w", rule.ID, key, err)
			}
			judgment = sourceJudgment{uid: sourceUID, reason: reason}
		}
		if judgment.unreadable {
			continue
		}
		if judgment.uid != uid {
			// The href now holds a different source object: the object this
			// record mirrors is gone, whatever moved into its place.
			candidates = append(candidates, Candidate{Href: record.TargetHref, UID: uid, Reason: candidateSourceGone})
			continue
		}
		if judgment.reason != "" {
			candidates = append(candidates, Candidate{Href: record.TargetHref, UID: uid, Reason: judgment.reason})
		}
	}
	return candidates, nil
}

// deletionBudget returns the guard that holds this run's deletions back, and nil
// when the candidates may be deleted. The guards are evaluated in the order
// §9.4.5 gives them and the first one that fires is the reason the run reports:
// the emptiest explanation is the one an operator can act on.
//
// sourceSize is what the source listing returned this run; lastKnownGood is
// status.SourceSize, which only a run without read errors and without a
// suppression writes. remembered is how many copies the rule's state holds.
func deletionBudget(readErrors bool, sourceSize, lastKnownGood, candidates, remembered int) *status.Suppression {
	count := candidates
	switch {
	case readErrors:
		return &status.Suppression{Reason: SuppressionReadErrors, Count: count}
	case sourceSize == 0 && remembered > 0:
		return &status.Suppression{Reason: SuppressionEmptySource, Count: count}
	case lastKnownGood > 0 && (lastKnownGood-sourceSize)*100 > lastKnownGood*20:
		return &status.Suppression{Reason: SuppressionShrink, Count: count}
	case candidates > max(3, lastKnownGood/10):
		return &status.Suppression{Reason: SuppressionThreshold, Count: count}
	default:
		return nil
	}
}

// deleteCandidates performs the deletions of one run: the guard first, then one
// DELETE per candidate, and the state record dropped when the copy is gone. 404
// is success — the copy the mirror wanted gone is gone — and the real client
// already reports it that way; the engine checks it too so a client that does
// not cannot turn a finished job into an error.
//
// A guard refusal is per copy, not per run: the invitation stays, the run says
// so, and the other candidates are still deleted. A dry run walks the same
// decisions and counts what it would delete without writing anything.
func (r *Runner) deleteCandidates(
	ctx context.Context,
	ruleState *state.RuleState,
	candidates []Candidate,
	targets map[string]caldavkit.Object,
	client CollectionClient,
	result *Result,
	now time.Time,
	dry bool,
) (changed bool) {
	for _, candidate := range candidates {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A deadline in the middle of the deletions stops here. The records
			// already dropped are not saved because the run fails, and the next
			// run derives the same candidates again and finishes the job: the
			// copy is already gone, so its DELETE is a 404 that counts as
			// success.
			break
		}
		record := ruleState.Objects[candidate.UID]
		if record == nil {
			continue
		}
		target, exists := targets[canonicalHref(record.TargetHref)]
		if exists {
			// §9.3.3 before the DELETE: a copy that is, or may have become, an
			// invitation is never deleted, because deleting it sends the
			// attendees a cancellation calmirror must not send.
			src := source{href: record.SourceHref, uid: candidate.UID}
			src.guardBody, src.guardErr = r.readCopy(ctx, client, &target, record)
			if allowed, reason := copyMayBeWritten(src, target, record); !allowed {
				// The record stays, so a later run reports the refusal again
				// instead of silently forgetting the copy.
				reportBlocked(result, now, candidate.UID, record.TargetHref, reason)
				continue
			}
		}
		if dry {
			if exists {
				result.Counters.Deleted++
			} else {
				// Nothing to delete: the copy is already gone and only the record
				// is cleaned up. The object was looked at and left alone.
				result.Counters.Skipped++
			}
			continue
		}
		if exists {
			if err := client.DeleteObject(ctx, record.TargetHref); err != nil && !isNotFound(err) {
				result.Errors = append(result.Errors, entryFor(now, "delete", candidate.UID, record.TargetHref, err))
				continue
			}
			result.Counters.Deleted++
		} else {
			// The copy is already gone; only the stale record is dropped.
			result.Counters.Skipped++
		}
		delete(ruleState.Objects, candidate.UID)
		changed = true
	}
	return changed
}

// isNotFound reports a CalDAV 404, which a DELETE treats as "already gone".
func isNotFound(err error) bool {
	var dav *caldavkit.StatusError
	return errors.As(err, &dav) && dav.Code == http.StatusNotFound
}
