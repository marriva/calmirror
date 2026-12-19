// Package engine is calmirror's core: it mirrors one CalDAV collection into
// another, one direction, one object at a time.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

// CollectionClient is the CalDAV surface a run needs from one connection.
//
// It is an interface rather than *caldavkit.Client so a rule's two ends can be
// driven by an in-memory collection in tests, and so the engine never touches
// credentials: it works on clients somebody else has already built.
type CollectionClient interface {
	ListObjects(ctx context.Context, path string) ([]caldavkit.Object, error)
	GetObject(ctx context.Context, href string) ([]byte, string, error)
	PutObject(ctx context.Context, href string, body []byte, cond caldavkit.Cond) (string, error)
	DeleteObject(ctx context.Context, href string) error
}

// Deps is everything a Runner needs from its process.
type Deps struct {
	// Store is the opened accounts file: the rules and the connections.
	Store *store.Store
	// ClientFor returns the CalDAV client of one connection. The engine calls
	// it at most once per connection per run.
	ClientFor func(conn store.Connection) (CollectionClient, error)
	// Now is the clock. A run reads it once, so every record it writes carries
	// the same timestamp.
	Now func() time.Time
	// Log receives what an operator would want to see: a failed run and the
	// objects of a successful one that could not be handled. A nil Log means
	// slog.Default().
	Log *slog.Logger
	// DataDir holds state.json and status.json. It is required: writing the
	// mirror's memory into the working directory is never intended.
	DataDir string
	// Location is the zone the rule's dates are interpreted in: the sync window
	// and floating (TZID-less) times. A nil Location means UTC.
	Location *time.Location
}

// Result is what one run did. Partial reports a run that stopped at a deadline
// instead of finishing; Suppressed lists the safety guards that held deletions
// back. Both are filled in by later tasks, but the shape is the one notify and
// the admin page consume.
type Result struct {
	Counters   status.Counters
	Partial    bool
	Suppressed []status.Suppression
	Errors     []status.Entry
	// Connections is what this run learned about the connections it talked to:
	// the origin each client answered from and when. Empty for a run that never
	// built a client, and for a client that cannot report an origin (an
	// in-memory collection in a test). A successful run merges it into
	// status.json, where it survives a redirect to another shard.
	Connections map[string]status.ConnectionStatus
}

// ErrAlreadyRunning is returned by Run when the same rule is already being run.
// Two concurrent runs of one rule would both write the same copies, so the
// second call fails immediately instead of waiting: waiting would hold an HTTP
// handler or a scheduler tick for a whole run.
var ErrAlreadyRunning = errors.New("calmirror: a run for this rule is already in progress")

// errNoTargetETag reports a copy that the target listed without an ETag. Writing
// it would need an unconditional PUT, and an unconditional write is exactly what
// a mirror must never do: it would overwrite a concurrent change from another
// client of the same calendar.
var errNoTargetETag = errors.New("target object has no ETag in the listing: cannot write it conditionally")

// Runner performs runs. It owns the per-rule mutex: the mutex is the engine's,
// while the HTTP 409 for a second manual run belongs to the web layer.
type Runner struct {
	deps Deps

	// persist serializes the whole-file read-modify-write of state.json and
	// status.json. Both files hold every rule, so a run that loaded before
	// another run saved would write its stale view back and drop the other
	// rule's records. Runs of different rules therefore take turns; a second run
	// of the *same* rule still fails fast on its own mutex instead of waiting.
	persist sync.Mutex

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New builds a Runner from deps, filling in the defaults a run may leave out.
func New(deps Deps) *Runner {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	return &Runner{deps: deps, locks: map[string]*sync.Mutex{}}
}

// Run mirrors one rule once and records what it did.
//
// A run lists both ends first (§9.4.1): a target listing that failed or came back
// incomplete ends the run before a single write, because an unread target looks
// exactly like "every copy disappeared" and would start a storm of rewrites. The
// per-object decisions then follow §9.3 through plan.go's decide.
//
// dry runs the same code without writing anything: no PUT, no DELETE, no state,
// no status, no counters in the persisted files. The result is for the caller to
// show.
func (r *Runner) Run(ctx context.Context, ruleID string, dry bool) (Result, error) {
	if r.deps.Store == nil {
		return Result{}, errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return Result{}, errors.New("calmirror: engine: Deps.DataDir is required")
	}

	unlock, ok := r.tryLock(ruleID)
	if !ok {
		return Result{}, ErrAlreadyRunning
	}
	defer unlock()

	accounts := r.deps.Store.Accounts()
	rule, ok := findRule(accounts, ruleID)
	if !ok {
		return Result{}, fmt.Errorf("calmirror: rule %q does not exist", ruleID)
	}

	// state.Load and state.Save are two ends of one read-modify-write over a file
	// that holds every rule, and status.json is the same. Held until this run has
	// written (or deliberately not written) both files; see Runner.persist.
	r.persist.Lock()
	defer r.persist.Unlock()

	now := r.now()
	runID := newRunID(now)

	st, err := state.Load(r.deps.DataDir)
	if err != nil {
		return Result{}, fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	statuses, statusErr := r.loadStatus()
	if statusErr != nil {
		// status.json is disposable by design: a file this build cannot read is
		// reported, not quarantined, and the caller writes a fresh one. Losing
		// last run's counters is recoverable; blocking the mirror is not.
		r.log().Warn("calmirror: starting a fresh status", "rule", ruleID, "error", statusErr)
	}

	result, sourceSize, readErrors, stateChanged, err := r.sync(ctx, rule, accounts, &st, statuses, now, dry)
	if err != nil {
		if interrupted(ctx) {
			// A stopped run is neither a success nor a failure: it keeps the
			// records it completed, leaves the fail streak, the last success and
			// the counters alone, writes partial, and announces nothing. A deploy
			// must not read as "the rule broke"; see interrupted.go.
			//
			// A dry run writes nothing at all, interrupted or not, so it only
			// hands the typed error back.
			if dry {
				return Result{}, &InterruptedError{RuleID: ruleID, Cause: err}
			}
			return Result{}, r.saveInterrupted(rule, &st, statuses, now, runID, stateChanged, err)
		}
		r.log().Error("calmirror: run failed", "rule", ruleID, "error", err)
		if dry {
			// A dry run is a preview, and a preview leaves no trace: not state,
			// not status, no fail streak. An operator dry-running a rule whose
			// target is down must not change what the next real run reports.
			return Result{}, err
		}
		entry := entryFor(now, "run", "", "", err)
		var failure *runError
		if errors.As(err, &failure) {
			entry.Action, entry.UID, entry.Href = failure.action, failure.uid, failure.href
		}
		saveErr := r.saveFailure(statuses, ruleID, now, runID, entry)
		return Result{}, errors.Join(err, saveErr)
	}
	// Every object a run could not handle is visible without opening status.json
	// or the log file: the entry is in Result and in status, and it is repeated
	// here so a log-only operator sees it too.
	for _, entry := range result.Errors {
		r.log().Warn("calmirror: object not handled", "rule", ruleID,
			"action", entry.Action, "uid", entry.UID, "href", entry.Href, "error", entry.Text)
	}
	if dry {
		return result, nil
	}

	// state is written only when a record actually changed; status is written on
	// every run, because last_success_at and source_size change even when not a
	// single object did. The order is state, then status (§9.2): a crash between
	// them loses a status, never a state that points at writes status had not
	// seen yet. When state is untouched it keeps the run id of the run that wrote
	// it; status always carries this run's id.
	if stateChanged {
		st.RunID = runID
		st.Complete = true
		if err := state.Save(r.deps.DataDir, st); err != nil {
			stateErr := &runError{action: "state", err: fmt.Errorf("calmirror: rule %q: save state: %w", ruleID, err)}
			saveErr := r.saveFailure(statuses, ruleID, now, runID, entryFor(now, stateErr.action, "", "", stateErr))
			return Result{}, errors.Join(stateErr, saveErr)
		}
	}

	if err := r.saveSuccess(statuses, ruleID, now, runID, result, sourceSize, readErrors); err != nil {
		return Result{}, err
	}
	return result, nil
}

// sync lists both ends and handles every source object. It fills st and reports
// whether st changed, so Run decides whether to write it.
func (r *Runner) sync(
	ctx context.Context,
	rule store.Rule,
	accounts store.Accounts,
	st *state.State,
	statuses status.Status,
	now time.Time,
	dry bool,
) (result Result, sourceSize int, readErrors, changed bool, err error) {
	from, err := syncFrom(rule)
	if err != nil {
		return result, 0, false, false, &runError{action: "rule", href: rule.Source.Calendar, err: err}
	}

	clients := make(map[string]CollectionClient, 2)
	clientOf := func(connectionID string) (CollectionClient, error) {
		return r.clientOf(accounts, connectionID, clients)
	}

	srcClient, err := clientOf(rule.Source.Connection)
	if err != nil {
		return result, 0, false, false, &runError{action: "connect", href: rule.Source.Calendar, err: err}
	}
	tgtClient, err := clientOf(rule.Target.Connection)
	if err != nil {
		return result, 0, false, false, &runError{action: "connect", href: rule.Target.Calendar, err: err}
	}

	srcObjs, err := srcClient.ListObjects(ctx, rule.Source.Calendar)
	if err != nil {
		return result, 0, false, false, &runError{action: "list-source", href: rule.Source.Calendar, err: err}
	}
	sourceSize = len(srcObjs)
	tgtObjs, err := tgtClient.ListObjects(ctx, rule.Target.Calendar)
	if err != nil {
		// caldavkit.IsIncomplete errors land here too: both mean the target is
		// unknown, and an unknown target must never be read as an empty one.
		if isNotFound(err) {
			// Automatic rediscovery is phase two, so the run cannot follow a
			// moved shard itself. What it can do is say exactly what the operator
			// must do, and that nothing is lost: the copies already in the moved
			// calendar are adopted by name, not duplicated.
			return result, sourceSize, false, false, &runError{
				action: "list-target",
				href:   rule.Target.Calendar,
				err: fmt.Errorf("calmirror: rule %q: target calendar %s was not found: the server may have moved it (an iCloud shard move does this). "+
					"Recreate the rule with the calendar's new path — the copies that already exist will be adopted, not duplicated", rule.ID, rule.Target.Calendar),
			}
		}
		return result, sourceSize, false, false, &runError{action: "list-target", href: rule.Target.Calendar, err: err}
	}

	ruleState := st.Rules[rule.ID]
	ruleFP := ruleFingerprint(rule)
	ruleChanged := false
	if ruleState == nil {
		// A rule waking up with no memory has nothing to rewrite yet: the
		// fingerprint describes the rule that is about to write every copy.
		ruleState = &state.RuleState{RuleFP: ruleFP, Objects: map[string]*state.ObjectState{}}
		st.Rules[rule.ID] = ruleState
		changed = true
	} else if ruleState.RuleFP != ruleFP {
		// The rule copies different fields now (or includes what it used to
		// exclude): every existing copy is stale until it is rewritten (§9.3.8).
		// The new fingerprint is stored at the end of the run, so a run that
		// stops on a cancellation or a deadline rewrites again.
		ruleChanged = true
	}
	if ruleState.Objects == nil {
		ruleState.Objects = map[string]*state.ObjectState{}
	}

	targets := make(map[string]caldavkit.Object, len(tgtObjs))
	for _, object := range tgtObjs {
		key := canonicalHref(object.Href)
		if _, exists := targets[key]; !exists {
			targets[key] = object
		}
	}

	bySourceHref := make(map[string]string, len(ruleState.Objects))
	for uid, record := range ruleState.Objects {
		bySourceHref[canonicalHref(record.SourceHref)] = uid
	}

	// What reading each source body told this run. The deletion scan below reads
	// it instead of fetching a body a second time; a body the object loop could
	// not read is remembered as unreadable so the scan does not fail the run for
	// a problem already reported.
	judgments := make(map[string]sourceJudgment, len(srcObjs))

	// Copies already in place under the deterministic name but without a record
	// are collected here and adopted after the loop. The loop is the only place
	// that reads source bodies; the pairing waits until every UID is known so
	// adoptByHref can match names with UIDs in one pass.
	adoptions := make(map[string]adoption)

	// §9.4.5: the deletion budget compares this run's source against the
	// last-known-good size, and an operator's one-shot confirmation in status may
	// lift it.
	var priorSourceSize int
	var pending *status.PendingConfirm
	if previous := statuses.Rules[rule.ID]; previous != nil {
		priorSourceSize = previous.SourceSize
		pending = previous.PendingConfirm
	}
	// status.json is disposable, so a run that cannot read it starts from a zero
	// baseline — and a zero baseline switches the shrink guard off exactly when the
	// run has least to go on. The copies the rule remembers are the one size that
	// survives a lost or corrupt status, so they stand in for it; the state can
	// only make the guard more cautious, never less.
	if priorSourceSize == 0 && len(ruleState.Objects) > 0 {
		priorSourceSize = len(ruleState.Objects)
	}

	for _, object := range srcObjs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A deadline or a graceful restart can land anywhere; the run must
			// stop as a failed run, not keep turning every later object into a
			// per-object error while still claiming success.
			return result, sourceSize, readErrors, changed, cancelledErr(rule, ctxErr)
		}
		href := canonicalHref(object.Href)
		uid := bySourceHref[href]
		record := ruleState.Objects[uid]

		// The copy is resolved before the source is read, so the decisions that
		// need no source body — the guard, and the skip of a quiet object —
		// never depend on reading one. A create has no record yet, so its
		// computed href is replaced once the source UID is known.
		mirror := targetHref(rule, uid)
		if record != nil {
			mirror = record.TargetHref
		}
		target, exists := targets[canonicalHref(mirror)]
		var targetPtr *caldavkit.Object
		if exists {
			targetPtr = &target
		}

		// An unchanged listing ETag means the stored token is still current, so
		// the body is not read at all: a no-op run makes two listings and
		// nothing else, which is what keeps a 10-minute interval cheap. The
		// control pass bounds that shortcut to an hour (§9.4.4): an ETag that
		// stayed put does not prove the body did, so a record whose last read is
		// older than controlReadInterval is read again. The copy is still judged,
		// because the source staying quiet says nothing about the target: a
		// schedule-tag can appear on a copy without its ETag moving, and a rule
		// that now copies other fields has to rewrite it.
		if record != nil && tokenHasETag(record.SourceToken, object.ETag) &&
			!ruleChanged && !foreignEdit(record, target) && !controlReadDue(record, now) {
			// The copy is calmirror's own and the rule has not changed, so the
			// guard's state signal allows the copy and the server's schedule-tag
			// is the only thing left that can refuse it. The source-side filter
			// is not re-run: the fingerprint covers every input it reads
			// (fields, include_private, sync_from), so an unchanged fingerprint
			// means the object that was a candidate before still is.
			src := source{href: href, uid: uid, token: record.SourceToken, eligible: true}
			if action, reason := decide(src, targetPtr, record, rule); action == ActionBlocked {
				reportBlocked(&result, now, uid, mirror, reason)
			} else {
				result.Counters.Skipped++
			}
			continue
		}

		data, etag, getErr := srcClient.GetObject(ctx, object.Href)
		if getErr != nil {
			readErrors = true
			judgments[href] = sourceJudgment{unreadable: true}
			result.Errors = append(result.Errors, entryFor(now, "get", "", href, getErr))
			continue
		}
		if etag == "" {
			etag = object.ETag
		}

		sourceUID, uidErr := icskit.SourceUID(data)
		if uidErr != nil {
			readErrors = true
			judgments[href] = sourceJudgment{unreadable: true}
			result.Errors = append(result.Errors, entryFor(now, "parse", "", href, uidErr))
			continue
		}
		uid = sourceUID
		record = ruleState.Objects[uid]
		if record != nil && canonicalHref(record.SourceHref) != href {
			// The source object moved inside its collection. Its identity is the
			// UID, so the copy stays where it is and only the memory of where the
			// source lives moves.
			record.SourceHref = href
			changed = true
		}

		token, tokenErr := icskit.SourceToken(etag, data)
		if tokenErr != nil {
			readErrors = true
			judgments[href] = sourceJudgment{unreadable: true}
			result.Errors = append(result.Errors, entryFor(now, "parse", uid, href, tokenErr))
			continue
		}
		exclusionReason, exclusionErr := r.exclusion(rule, data, from)
		if exclusionErr != nil {
			readErrors = true
			judgments[href] = sourceJudgment{unreadable: true}
			result.Errors = append(result.Errors, entryFor(now, "parse", uid, href, exclusionErr))
			continue
		}
		// The run's judgment is what the deletion scan will reuse: "" means the
		// object is a candidate for a copy, anything else is the reason its copy
		// must go.
		judgments[href] = sourceJudgment{uid: uid, reason: exclusionReason}
		eligible := exclusionReason == ""

		// The copy's href is derived from the source UID, so it can be computed;
		// the record, when there is one, wins: it is what was actually written.
		// The UID is final only now, so the copy is looked up again.
		mirror = targetHref(rule, uid)
		if record != nil {
			mirror = record.TargetHref
		}
		target, exists = targets[canonicalHref(mirror)]
		targetPtr = nil
		if exists {
			targetPtr = &target
		}

		// The guard's second signal, and the run's only read of a copy: the
		// copy's body is needed exactly when its ETag is not one calmirror
		// wrote, because an edit from outside is the only way a copy becomes an
		// invitation without the listing saying so. An unchanged copy is never
		// read, which keeps a no-op run two listings and nothing else.
		src := source{
			href:        href,
			uid:         uid,
			token:       token,
			eligible:    eligible,
			ruleChanged: ruleChanged,
		}
		src.guardBody, src.guardErr = r.readCopy(ctx, tgtClient, targetPtr, record)

		action, reason := decide(src, targetPtr, record, rule)
		if action == ActionBlocked {
			// A copy that may have become an invitation is refused before any
			// write, and the run says which copy and why: an operator has to see
			// the conflict instead of a mirror that silently stopped.
			reportBlocked(&result, now, uid, mirror, reason)
			continue
		}
		if action == ActionAdopt {
			// Nothing is written: the copy is already in place under this UID's
			// name. Remember what the source body said and build the record
			// after the loop, so every pairing goes through adoptByHref.
			adoptions[uid] = adoption{sourceHref: href, token: token, bodyRead: true}
			continue
		}
		if action != ActionCreate && action != ActionUpdate && action != ActionRestore {
			if action == ActionNone && record != nil {
				// The copy this object already has is a deletion candidate. The
				// deletion phase counts it — as deleted, or as skipped when a
				// guard holds the run back — so it is not counted twice here.
				continue
			}
			if action == ActionSkip && record != nil {
				// The body was read and parsed and the stored token is still the
				// current one, so the control pass has had its read (§9.4.4):
				// remember when, so an unchanged ETag is trusted for another hour.
				// A write that failed below never reaches this line, which is what
				// makes the next run retry it instead of trusting a token it could
				// not store.
				record.BodyReadAt = now
				changed = true
			}
			countAction(&result.Counters, action)
			continue
		}
		if dry {
			// A dry run stops exactly here: it reports what would happen and
			// writes nothing, so the next real run starts from the same state.
			if action == ActionUpdate && foreignEdit(record, target) {
				result.Counters.Repaired++
			}
			countAction(&result.Counters, action)
			continue
		}

		copyUID := targetUID(uid)
		body, buildErr := mirrorBody(data, rule, uid, copyUID)
		if buildErr != nil {
			readErrors = true
			result.Errors = append(result.Errors, entryFor(now, "parse", uid, href, buildErr))
			continue
		}

		cond := caldavkit.Cond{IfNoneMatch: true}
		if action == ActionUpdate {
			if target.ETag == "" {
				result.Errors = append(result.Errors, entryFor(now, "put", uid, mirror, errNoTargetETag))
				continue
			}
			// The ETag comes from the listing this run just made, so the write
			// fails with 412 if somebody else changed the copy in between
			// instead of silently overwriting them.
			cond = caldavkit.Cond{IfMatch: target.ETag}
		}

		settled, adopted, putErr := r.writeCopy(ctx, tgtClient, rule, uid, mirror, body, cond)
		if putErr != nil {
			result.Errors = append(result.Errors, entryFor(now, "put", uid, mirror, putErr))
			continue
		}
		if settled == "" {
			// Some servers answer a PUT without an ETag. Read the object back
			// once so the stored ETag is one the server actually holds, and the
			// next run's If-Match has something to match.
			_, readETag, readBackErr := tgtClient.GetObject(ctx, mirror)
			if readBackErr != nil {
				result.Errors = append(result.Errors, entryFor(now, "get-target", uid, mirror, readBackErr))
			} else {
				settled = readETag
			}
		}
		if adopted {
			// The copy appeared between the listing and the write, and its markers
			// say it is this rule's (§9.4.4 create-412): take it over instead of
			// duplicating it. Nothing was written, so PendingETag stays empty and
			// the first write that needs the body verifies it through the guard.
			ruleState.Objects[uid] = &state.ObjectState{
				SourceHref:  href,
				SourceToken: token,
				TargetUID:   copyUID,
				TargetHref:  canonicalHref(mirror),
				TargetETag:  settled,
				UpdatedAt:   now,
				BodyReadAt:  now,
			}
			changed = true
			result.Counters.Adopted++
			continue
		}

		ruleState.Objects[uid] = &state.ObjectState{
			SourceHref:  href,
			SourceToken: token,
			TargetUID:   copyUID,
			TargetHref:  canonicalHref(mirror),
			TargetETag:  settled,
			// The write is settled: the ETag came from the PUT answer or from
			// the read-back, so it is both the stored one and the pending one.
			// The guard's "own write, not a foreign edit" check compares it.
			PendingETag: settled,
			UpdatedAt:   now,
			// The source body was read and parsed by this run, so the control
			// pass starts its hour from here.
			BodyReadAt: now,
		}
		changed = true
		if action == ActionUpdate && foreignEdit(record, target) {
			// The rewrite undoes an edit made outside calmirror (§9.3.9), so it
			// is counted apart from an ordinary update: an operator must be able
			// to see that somebody's manual change was overridden.
			result.Counters.Repaired++
		}
		countAction(&result.Counters, action)
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		// Cancellation during the last object's write would otherwise fall
		// through to a successful run, advancing last_success_at for work that
		// may not have finished.
		return result, sourceSize, readErrors, changed, cancelledErr(rule, ctxErr)
	}

	// Adoption writes nothing; it only fills the map a lost state.json cannot.
	// It runs before the deletion scan so the copies this run just claimed are
	// already the rule's own and cannot come back as candidates.
	if adopted, skipped := adoptRecords(ruleState, targets, tgtObjs, adoptions, now); adopted > 0 || skipped > 0 {
		result.Counters.Adopted += adopted
		result.Counters.Skipped += skipped
		if adopted > 0 {
			changed = true
		}
	}

	// §9.4.5: deletions last, after every write, so the copies a rule still wants
	// are settled before the ones it no longer wants are removed.
	candidates, scanErr := r.scanCandidates(ctx, rule, from, ruleState, srcObjs, targets, srcClient, judgments, ruleChanged)
	if scanErr != nil {
		return result, sourceSize, readErrors, changed, &runError{action: "candidates", href: rule.Source.Calendar, err: scanErr}
	}
	if len(candidates) > 0 {
		suppression := deletionBudget(readErrors, sourceSize, priorSourceSize, len(candidates), len(ruleState.Objects))
		if confirmationApplies(pending, candidates) {
			// The operator approved exactly this list, and that is what lifts a
			// guard — every one of them, including read-errors. The lift is
			// deliberate: one source object that can never be read again must not
			// block every deletion forever, or the guard becomes the sticky failure
			// it exists to prevent.
			//
			// It is safe because of the precondition this run enforces before the
			// budget is consulted: scanCandidates never turns a source object whose
			// body could not be read into a candidate. The approved list therefore
			// holds only copies whose source was read or was genuinely absent from
			// the listing, so a confirmed run deletes a subset of a complete run's
			// deletions — never more — and the copy of an unreadable object stays
			// where it is, with its state record.
			//
			// The token is the only gate: the run that consumes a confirmation
			// necessarily has a new id, so the id it carries is provenance.
			r.log().Info("calmirror: deleting a confirmed candidate list",
				"rule", rule.ID, "confirmed_run", pending.RunID, "count", len(candidates))
			suppression = nil
		}
		if suppression != nil {
			// §9.4.5: a suppressed run deletes nothing, and the copies it held
			// back are counted as skipped, the same way a copy that needed no
			// write is: the run looked at them and left them alone.
			result.Suppressed = append(result.Suppressed, *suppression)
			result.Counters.Skipped += len(candidates)
			r.log().Warn("calmirror: deletions held back", "rule", rule.ID,
				"reason", suppression.Reason, "count", suppression.Count)
		} else if r.deleteCandidates(ctx, ruleState, candidates, targets, tgtClient, &result, now, dry) {
			changed = true
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		// A cancellation in the middle of the deletions stops the run the same
		// way: the records already dropped are not written, and the next run
		// derives the same candidates and finishes the job (a DELETE of a copy
		// already gone is a 404 that counts as success).
		return result, sourceSize, readErrors, changed, cancelledErr(rule, ctxErr)
	}
	if ruleChanged {
		// Every copy has been rewritten above; only now is the stored
		// fingerprint the rule's own, so a cancellation cannot hide the work.
		ruleState.RuleFP = ruleFP
		changed = true
	}

	// The origins the clients currently answer from are a runtime fact, so they
	// belong in status.json and not in the accounts file a human edits. They are
	// read here, after every request: a fresh client starts out reporting the
	// configured URL and only knows the shard it resolved to — an iCloud account
	// moved between shards — once it has followed the redirect. A run that fails
	// before this point returns early with no connections, and status keeps the
	// previous entry (§9.2).
	result.Connections = runOrigins(rule, srcClient, tgtClient, now)
	return result, sourceSize, readErrors, changed, nil
}

// confirmationApplies reports whether the operator's pending confirmation names
// exactly the candidate list this run computed. A confirmation of any other list
// is spent without effect by saveSuccess: the run that comes next has a list of
// its own.
func confirmationApplies(pending *status.PendingConfirm, candidates []Candidate) bool {
	return pending != nil && pending.Hash == CandidateHash(candidates)
}

// runOrigins reports the origin each of the rule's ends currently answers from.
// Call it after the run's requests: a client that has not talked to the server
// yet still reports the configured URL, not the shard it resolves to. A client
// that cannot report one (the engine's interface does not require it)
// contributes nothing: an invented origin would be worse than no entry.
func runOrigins(rule store.Rule, srcClient, tgtClient CollectionClient, now time.Time) map[string]status.ConnectionStatus {
	connections := make(map[string]status.ConnectionStatus, 2)
	if origin := originOf(srcClient); origin != "" {
		connections[rule.Source.Connection] = status.ConnectionStatus{Origin: origin, DiscoveredAt: now}
	}
	if origin := originOf(tgtClient); origin != "" {
		connections[rule.Target.Connection] = status.ConnectionStatus{Origin: origin, DiscoveredAt: now}
	}
	if len(connections) == 0 {
		return nil
	}
	return connections
}

// originOf asks a client where it currently talks. *caldavkit.Client implements
// this after following an iCloud shard redirect; a collection in a test does not
// have to.
func originOf(client CollectionClient) string {
	reporter, ok := client.(interface{ Origin() string })
	if !ok {
		return ""
	}
	return reporter.Origin()
}

// writeCopy performs one conditional write and handles the two 412 cases §9.4.4
// names. A 412 means the copy moved between the listing and the write, so the
// stored ETag no longer describes it:
//
//   - an If-Match write of an existing copy re-reads it and retries once with the
//     fresh ETag. The re-read body goes through the guard first: the change that
//     beat us may have turned the copy into an invitation, and rewriting one is
//     exactly what §9.3.3 forbids;
//   - an If-None-Match create finds a copy that appeared in the same window. If
//     its deterministic name and its X-CALMIRROR-SOURCE-UID marker say it is ours,
//     it is adopted (adopted=true) instead of overwritten; anything else keeps
//     its name and the operator is told so.
//
// A 412 the helper cannot resolve is returned with the HTTP code still reachable
// through errors.As, so the admin page can show it.
func (r *Runner) writeCopy(
	ctx context.Context,
	client CollectionClient,
	rule store.Rule,
	uid, mirror string,
	body []byte,
	cond caldavkit.Cond,
) (settled string, adopted bool, err error) {
	settled, putErr := client.PutObject(ctx, mirror, body, cond)
	if putErr == nil {
		return settled, false, nil
	}
	var dav *caldavkit.StatusError
	if !errors.As(putErr, &dav) || dav.Code != http.StatusPreconditionFailed {
		return "", false, putErr
	}

	if cond.IfMatch != "" {
		fresh, freshETag, getErr := client.GetObject(ctx, mirror)
		if getErr != nil {
			return "", false, fmt.Errorf("the copy changed while it was written (HTTP 412) and could not be re-read: %w", getErr)
		}
		if icskit.HasSchedulingProps(fresh) {
			return "", false, fmt.Errorf("the copy %s became an invitation while it was written (HTTP 412): not overwriting it: %w", mirror, dav)
		}
		if freshETag == "" {
			return "", false, fmt.Errorf("the copy %s changed while it was written (HTTP 412) and the server reports no ETag: cannot retry conditionally", mirror)
		}
		settled, retryErr := client.PutObject(ctx, mirror, body, caldavkit.Cond{IfMatch: freshETag})
		if retryErr != nil {
			return "", false, fmt.Errorf("the copy %s changed while it was written (HTTP 412); the retry failed: %w", mirror, retryErr)
		}
		return settled, false, nil
	}

	// If-None-Match: a copy appeared at the deterministic name.
	data, freshETag, getErr := client.GetObject(ctx, mirror)
	if getErr != nil {
		return "", false, fmt.Errorf("the name %s was taken while it was written (HTTP 412) and the object could not be read: %w", mirror, getErr)
	}
	markerRule, markerUID, markerErr := copyMarkers(data)
	if markerErr != nil {
		return "", false, fmt.Errorf("the name is taken by %s: it is not a readable calmirror copy: %w", mirror, markerErr)
	}
	if markerRule != rule.ID || markerUID != uid {
		return "", false, fmt.Errorf(
			"the name is taken by %s: its X-CALMIRROR marker is %q and its X-CALMIRROR-SOURCE-UID is %q, not this rule's %q: %w",
			mirror, markerRule, markerUID, uid, dav)
	}
	return freshETag, true, nil
}

// exclusion returns why a source object must not be copied — private while
// include_private is off, cancelled, outside the sync window — and "" when it is
// a candidate for a copy. The reason doubles as the deletion candidate's reason:
// an object that fell out of the filter loses the copy it already has (§9.3
// steps 5 and 6).
func (r *Runner) exclusion(rule store.Rule, data []byte, from time.Time) (string, error) {
	if !rule.IncludePrivate {
		private, err := isPrivate(data)
		if err != nil {
			return "", err
		}
		if private {
			return candidatePrivate, nil
		}
	}

	cancelled, err := icskit.IsCancelled(data)
	if err != nil {
		return "", err
	}
	if cancelled {
		return candidateCancelled, nil
	}

	touches, err := icskit.TouchesOnOrAfter(data, from, r.deps.Location)
	if err != nil {
		// The window check is fail-open: an object it cannot understand is kept,
		// because a false answer lets a later task delete the existing copy.
		r.log().Warn("calmirror: sync window check failed; keeping the object",
			"rule", rule.ID, "error", err)
		return "", nil
	}
	if !touches {
		return candidateOutsideWindow, nil
	}
	return "", nil
}

// saveSuccess records a successful run. It updates source_size only when the run
// read every source object and no safety guard held deletions back: source_size
// is the baseline the shrink protection of Task 10 compares against, so it must
// be last-known-good, never a partial view.
func (r *Runner) saveSuccess(
	statuses status.Status,
	ruleID string,
	now time.Time,
	runID string,
	result Result,
	sourceSize int,
	readErrors bool,
) error {
	ruleStatus := copyRuleStatus(statuses.Rules[ruleID])
	ruleStatus.LastRunAt = now
	ruleStatus.LastSuccessAt = now
	ruleStatus.FailStreak = 0
	ruleStatus.Partial = result.Partial
	ruleStatus.Counters = result.Counters
	ruleStatus.Suppressed = result.Suppressed
	ruleStatus.Errors = result.Errors
	if result.Connections != nil {
		if statuses.Connections == nil {
			statuses.Connections = map[string]status.ConnectionStatus{}
		}
		for id, connection := range result.Connections {
			statuses.Connections[id] = connection
		}
	}
	// A suppressed run is a streak: three in a row is what Task 12 notifies
	// about, so a run that held nothing back ends it.
	if len(result.Suppressed) > 0 {
		ruleStatus.SuppressedRuns++
	} else {
		ruleStatus.SuppressedRuns = 0
	}
	// A confirmation is one-shot: this run either applied it or did not, and
	// either way it is spent, so a later list can never inherit an old approval.
	ruleStatus.PendingConfirm = nil
	if !readErrors && len(result.Suppressed) == 0 {
		ruleStatus.SourceSize = sourceSize
	}

	statuses.Rules[ruleID] = ruleStatus
	statuses.RunID = runID
	if err := status.Save(r.deps.DataDir, statuses); err != nil {
		return fmt.Errorf("calmirror: rule %q: save status: %w", ruleID, err)
	}
	return nil
}

// saveFailure records a run that failed before it could finish: the fail streak
// grows, the last success and the last-known-good source size stay, and the
// error is kept where the admin page can show it without a log.
func (r *Runner) saveFailure(
	statuses status.Status,
	ruleID string,
	now time.Time,
	runID string,
	entry status.Entry,
) error {
	ruleStatus := copyRuleStatus(statuses.Rules[ruleID])
	ruleStatus.LastRunAt = now
	ruleStatus.FailStreak++
	ruleStatus.Partial = false
	ruleStatus.Counters = status.Counters{}
	ruleStatus.Suppressed = nil
	// A failed run is not a suppressed one. The streak counts consecutive runs
	// that held deletions back, and a run that failed before it could look at the
	// source held nothing back; carrying the streak over would let a later failure
	// re-announce the suppression message with a count of zero.
	ruleStatus.SuppressedRuns = 0
	ruleStatus.Errors = []status.Entry{entry}

	statuses.Rules[ruleID] = ruleStatus
	statuses.RunID = runID
	if err := status.Save(r.deps.DataDir, statuses); err != nil {
		return fmt.Errorf("calmirror: rule %q: save status: %w", ruleID, err)
	}
	return nil
}

// loadStatus reads status.json and returns a value whose maps a run can record
// into. A file this build cannot read still yields usable maps: the run reports
// into a fresh status rather than stopping.
func (r *Runner) loadStatus() (status.Status, error) {
	loaded, err := status.Load(r.deps.DataDir)
	if err != nil {
		loaded = status.Status{}
	}
	if loaded.Connections == nil {
		loaded.Connections = map[string]status.ConnectionStatus{}
	}
	if loaded.Rules == nil {
		loaded.Rules = map[string]*status.RuleStatus{}
	}
	return loaded, err
}

// copyRuleStatus returns a value the run can modify without touching the
// pointer it read, treating a missing entry as a fresh one.
func copyRuleStatus(ruleStatus *status.RuleStatus) *status.RuleStatus {
	if ruleStatus == nil {
		return &status.RuleStatus{}
	}
	copied := *ruleStatus
	return &copied
}

// clientOf returns the client of one connection, building it at most once per
// cache. A rule whose two ends share a connection pays for one client, and a run
// that already built one hands it back instead of connecting twice.
func (r *Runner) clientOf(accounts store.Accounts, connectionID string, clients map[string]CollectionClient) (CollectionClient, error) {
	if client, ok := clients[connectionID]; ok {
		return client, nil
	}
	connection, ok := findConnection(accounts, connectionID)
	if !ok {
		return nil, fmt.Errorf("connection %q does not exist", connectionID)
	}
	client, err := r.deps.ClientFor(connection)
	if err != nil {
		return nil, fmt.Errorf("connection %q: %w", connectionID, err)
	}
	if clients != nil {
		clients[connectionID] = client
	}
	return client, nil
}

// tryLock takes the rule's mutex without waiting. A map entry per rule is
// bounded by the number of rules in accounts.json, so entries are never removed.
func (r *Runner) tryLock(ruleID string) (unlock func(), ok bool) {
	r.mu.Lock()
	lock, exists := r.locks[ruleID]
	if !exists {
		lock = &sync.Mutex{}
		r.locks[ruleID] = lock
	}
	r.mu.Unlock()

	if !lock.TryLock() {
		return nil, false
	}
	return lock.Unlock, true
}

func (r *Runner) now() time.Time { return r.deps.Now() }

func (r *Runner) log() *slog.Logger { return r.deps.Log }

// entryFor builds the status entry of one failed action. A CalDAV answer keeps
// its HTTP code so the admin page can tell a 412 from an unreachable server.
func entryFor(now time.Time, action, uid, href string, err error) status.Entry {
	entry := status.Entry{At: now, UID: uid, Href: href, Action: action, Text: err.Error()}
	var dav *caldavkit.StatusError
	if errors.As(err, &dav) {
		entry.Code = dav.Code
	}
	return entry
}

// countAction records one decision in the run's counters. Every source object
// the run looked at lands in exactly one counter: a non-candidate (private,
// cancelled, outside the window) and an untouched copy both count as skipped.
func countAction(counters *status.Counters, action Action) {
	switch action {
	case ActionCreate:
		counters.Created++
	case ActionUpdate:
		counters.Updated++
	case ActionRestore:
		counters.Restored++
	case ActionAdopt:
		counters.Adopted++
	default:
		counters.Skipped++
	}
}

// newRunID names one run. The timestamp makes it sortable and readable in a log;
// the random suffix keeps two runs in the same second apart. state and status
// carry the same id, so an operator can match them.
func newRunID(now time.Time) string {
	return "run-" + now.UTC().Format("20060102T150405Z") + "-" + uuid.NewString()[:8]
}

// cancelledErr turns a context error into a run-level failure. A run that was
// interrupted has not finished, so it must not advance last_success_at or reset
// the fail streak; the caller's scheduler decides whether to retry.
func cancelledErr(rule store.Rule, err error) error {
	return &runError{
		action: "cancel",
		href:   rule.Source.Calendar,
		err:    fmt.Errorf("calmirror: rule %q: run interrupted: %w", rule.ID, err),
	}
}

// runError is a run-level failure: what the run was doing and where, so the
// status entry can point at it without parse-time guesswork.
type runError struct {
	action string
	href   string
	uid    string
	err    error
}

func (e *runError) Error() string { return e.err.Error() }

func (e *runError) Unwrap() error { return e.err }

// findRule returns the rule with id, or false when accounts.json does not
// describe it.
func findRule(accounts store.Accounts, id string) (store.Rule, bool) {
	for _, rule := range accounts.Rules {
		if rule.ID == id {
			return rule, true
		}
	}
	return store.Rule{}, false
}

// findConnection returns the connection with id, or false.
func findConnection(accounts store.Accounts, id string) (store.Connection, bool) {
	for _, connection := range accounts.Connections {
		if connection.ID == id {
			return connection, true
		}
	}
	return store.Connection{}, false
}
