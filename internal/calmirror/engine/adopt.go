package engine

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

// The deterministic name of a copy: cm-<sha1(source_uid)[:20]>.ics. It is the
// copy's identity in the target listing and the only thing adoption needs: the
// name is derived from the source UID, so the listing is an index of the copies
// and no copy body has to be read to rebuild the map (§9.4.3).
const (
	copyPrefix  = "cm-"
	copySuffix  = ".ics"
	copyHashLen = 20
)

// copyNameForUID returns the file name a source UID produces in the target.
func copyNameForUID(sourceUID string) string {
	sum := sha1.Sum([]byte(sourceUID))
	return copyPrefix + hex.EncodeToString(sum[:])[:copyHashLen] + copySuffix
}

// isCopyName reports whether name is one of calmirror's deterministic copy
// names. A target object with any other name is not ours and is never a
// candidate for adoption or orphan cleanup.
func isCopyName(name string) bool {
	hash, ok := strings.CutPrefix(name, copyPrefix)
	if !ok {
		return false
	}
	hash, ok = strings.CutSuffix(hash, copySuffix)
	if !ok || len(hash) != copyHashLen {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// adoptByHref matches the copies in tgt to source UIDs by name alone: the
// result maps each matching copy's canonical href to the source UID whose
// cm-<sha1(uid)[:20]>.ics it is.
//
// sourceUIDs is the set of UIDs that still need a record — the adoption
// candidates the run collected while reading source bodies. A UID whose copy is
// not in the listing, or whose name is not a copy name, simply does not appear
// in the result; the caller writes a record only for what matched, so adoption
// can never invent a pair.
//
// The listing is the index (§9.4.3): no copy body is read here, and the
// informational X-CALMIRROR-SOURCE-UID marker is not consulted. That is what
// lets a rule recreated with a new id, or a state.json rebuilt from scratch,
// take over the copies that are already there without rewriting them.
func adoptByHref(tgt []caldavkit.Object, sourceUIDs map[string]bool) map[string]string {
	byName := make(map[string]string, len(tgt))
	for _, object := range tgt {
		href := canonicalHref(object.Href)
		name := path.Base(href)
		if !isCopyName(name) {
			continue
		}
		// The same name twice is the same copy seen twice: the first listing
		// entry wins, exactly as the run's own target index does.
		if _, exists := byName[name]; !exists {
			byName[name] = href
		}
	}

	matched := make(map[string]string, len(sourceUIDs))
	for uid := range sourceUIDs {
		href, ok := byName[copyNameForUID(uid)]
		if !ok {
			continue
		}
		if _, exists := matched[href]; !exists {
			matched[href] = uid
		}
	}
	return matched
}

// adoption is what reading one source body told a run about a copy that is
// already in place but has no record: where the source lives and the token of
// its current body. The run collects these while it reads, and turns them into
// records after the loop through adoptByHref.
type adoption struct {
	sourceHref string
	token      string
	// bodyRead reports that this run read and parsed the source body. A rebuild
	// claims copies from their names and markers without reading the source, so
	// its records keep body_read_at zero and the next run performs the control
	// read (§9.4.4) instead of trusting a token nobody verified.
	bodyRead bool
}

// adoptRecords turns the object loop's adoption candidates into state records.
// The target listing is passed to adoptByHref, which is the single authority on
// which name belongs to which source UID, so the record can only be built for a
// copy that is really there. It reports how many records it created and how many
// candidates the name index did not match — a copy renamed between the listing
// and this call is left alone, like any copy without our name.
//
// The record carries the listing's TargetETag, which is what makes the next run
// the quiet path: the copy is calmirror's own and needs no body read. Nothing
// was written, so PendingETag stays empty — there is no write to settle.
func adoptRecords(
	ruleState *state.RuleState,
	targets map[string]caldavkit.Object,
	tgtObjs []caldavkit.Object,
	adoptions map[string]adoption,
	now time.Time,
) (adopted, skipped int) {
	if len(adoptions) == 0 {
		return 0, 0
	}
	sourceUIDs := make(map[string]bool, len(adoptions))
	for uid := range adoptions {
		sourceUIDs[uid] = true
	}

	adoptedUIDs := make(map[string]bool, len(adoptions))
	for href, uid := range adoptByHref(tgtObjs, sourceUIDs) {
		pending := adoptions[uid]
		target, exists := targets[href]
		if !exists {
			continue
		}
		record := &state.ObjectState{
			SourceHref:  canonicalHref(pending.sourceHref),
			SourceToken: pending.token,
			TargetUID:   targetUID(uid),
			TargetHref:  href,
			TargetETag:  target.ETag,
			UpdatedAt:   now,
		}
		if pending.bodyRead {
			record.BodyReadAt = now
		}
		ruleState.Objects[uid] = record
		adoptedUIDs[uid] = true
		adopted++
	}
	for uid := range adoptions {
		if !adoptedUIDs[uid] {
			skipped++
		}
	}
	return adopted, skipped
}

// Orphans returns the copies in one target collection that no live rule in
// accounts.json covers: above all the cm- objects of deleted rules, which are
// candidates for the shared deletion budget (§9.3, §9.4.5). A copy whose source
// object vanished is reported too when the state that remembered the pair is
// gone: it can no longer be adopted, and it is a rebuild candidate for the same
// budget.
//
// A disabled rule is still a live rule, so its copies are never orphans. A copy
// without a state record is an adoption candidate, not an orphan: a rule
// recreated with a new id, or one whose state was lost, still covers its copies
// because their names derive from the source UIDs. The classification therefore
// covers a copy when either
//
//   - a live rule's state still records it, or
//   - a live rule writing this collection has a source object whose UID produces
//     its name (the same rule the next run would adopt it into).
//
// The source bodies are read only when some cm- object is not covered by state,
// so a collection whose live rules have intact records costs one listing. A
// source object that cannot be read fails the whole classification: it could be
// the object that covers an unrecorded copy, and guessing there would report a
// live rule's copy as an orphan.
//
// This is a candidate list, not a deletion plan. Purging is a later task, and a
// purge must pass every copy's body through guardAllows/copyMayBeWritten at the
// DELETE site (§9.3.3): a copy that became an invitation is never deleted, and
// this helper deliberately does not read or judge bodies. The deletion budget
// applies to the result exactly as it applies to a rule's own candidates.
func (r *Runner) Orphans(ctx context.Context, connectionID, calendarPath string) ([]caldavkit.Object, error) {
	if r.deps.Store == nil {
		return nil, errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return nil, errors.New("calmirror: engine: Deps.DataDir is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if connectionID == "" {
		return nil, errors.New("calmirror: orphans: the connection id is required")
	}
	collection := collectionHref(canonicalHref(calendarPath))
	if collection == "" {
		return nil, errors.New("calmirror: orphans: the collection path is required")
	}

	accounts := r.deps.Store.Accounts()
	clients := make(map[string]CollectionClient, 2)
	target, err := r.clientOf(accounts, connectionID, clients)
	if err != nil {
		return nil, fmt.Errorf("calmirror: orphans: %w", err)
	}
	tgtObjs, err := target.ListObjects(ctx, collection)
	if err != nil {
		// An unknown target is not an empty one: classifying against a failed
		// listing would report every copy as an orphan.
		return nil, fmt.Errorf("calmirror: orphans: list target %s: %w", collection, err)
	}

	covered, err := r.copyCoverage(ctx, accounts, connectionID, collection, tgtObjs, clients)
	if err != nil {
		return nil, err
	}

	orphans := make([]caldavkit.Object, 0)
	seen := make(map[string]bool, len(tgtObjs))
	for _, object := range tgtObjs {
		href := canonicalHref(object.Href)
		if seen[href] || covered[href] || !isCopyName(path.Base(href)) {
			continue
		}
		seen[href] = true
		orphans = append(orphans, object)
	}
	slices.SortFunc(orphans, func(a, b caldavkit.Object) int {
		return strings.Compare(canonicalHref(a.Href), canonicalHref(b.Href))
	})
	return orphans, nil
}

// copyCoverage returns the target hrefs the live rules already account for in
// one collection. The state is read, never written: classification is a
// question, not a run. A file this build cannot read at all is an error rather
// than an empty memory; a file state.Load quarantines as corrupt is the lost
// memory case, which the source-name coverage below already handles safely.
func (r *Runner) copyCoverage(
	ctx context.Context,
	accounts store.Accounts,
	connectionID, collection string,
	tgtObjs []caldavkit.Object,
	clients map[string]CollectionClient,
) (map[string]bool, error) {
	st, err := state.Load(r.deps.DataDir)
	if err != nil {
		return nil, fmt.Errorf("calmirror: orphans: %w", err)
	}

	covered := make(map[string]bool, len(tgtObjs))
	for _, rule := range accounts.Rules {
		// A state entry is looked up only for a rule that is still in
		// accounts.json: records of a deleted rule are exactly what makes its
		// copies orphans, so they must not cover anything.
		ruleState := st.Rules[rule.ID]
		if ruleState == nil {
			continue
		}
		for _, record := range ruleState.Objects {
			if record != nil {
				covered[canonicalHref(record.TargetHref)] = true
			}
		}
	}

	unrecorded := false
	for _, object := range tgtObjs {
		href := canonicalHref(object.Href)
		if isCopyName(path.Base(href)) && !covered[href] {
			unrecorded = true
			break
		}
	}
	if !unrecorded {
		return covered, nil
	}

	// Some cm- object has no live rule's record. It can still be a live rule's
	// copy — a rule recreated under a new id, or one whose state was lost — so
	// the names a live rule would adopt are computed from its source objects.
	// Bodies are read for their UIDs only; eligibility is irrelevant, because a
	// copy that fell out of the filter is still that rule's copy, not an orphan.
	cache := make(map[sourceObjectKey]string)
	for _, rule := range accounts.Rules {
		if rule.Target.Connection != connectionID ||
			collectionHref(canonicalHref(rule.Target.Calendar)) != collection {
			continue
		}
		hrefs, err := r.expectedCopyHrefs(ctx, accounts, rule, clients, cache)
		if err != nil {
			return nil, fmt.Errorf("calmirror: orphans: rule %q: %w", rule.ID, err)
		}
		for _, href := range hrefs {
			covered[href] = true
		}
	}
	return covered, nil
}

// sourceObjectKey identifies one source object across rules that share a
// source collection, so two rules reading the same calendar read each body
// once.
type sourceObjectKey struct {
	connection, calendar, href string
}

// expectedCopyHrefs returns the target hrefs the source objects of one live
// rule produce, one per distinct source UID. Reading a source object that
// cannot be parsed is an error: an incomplete index could report a live rule's
// copy as an orphan, which is the one mistake this helper must not make.
func (r *Runner) expectedCopyHrefs(
	ctx context.Context,
	accounts store.Accounts,
	rule store.Rule,
	clients map[string]CollectionClient,
	cache map[sourceObjectKey]string,
) ([]string, error) {
	client, err := r.clientOf(accounts, rule.Source.Connection, clients)
	if err != nil {
		return nil, err
	}
	srcObjs, err := client.ListObjects(ctx, rule.Source.Calendar)
	if err != nil {
		return nil, fmt.Errorf("list source %s: %w", rule.Source.Calendar, err)
	}

	hrefs := make([]string, 0, len(srcObjs))
	seen := make(map[string]bool, len(srcObjs))
	for _, object := range srcObjs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		href := canonicalHref(object.Href)
		key := sourceObjectKey{
			connection: rule.Source.Connection,
			calendar:   rule.Source.Calendar,
			href:       href,
		}
		uid, cached := cache[key]
		if !cached {
			data, _, getErr := client.GetObject(ctx, object.Href)
			if getErr != nil {
				return nil, fmt.Errorf("read source object %s: %w", href, getErr)
			}
			uid, getErr = icskit.SourceUID(data)
			if getErr != nil {
				return nil, fmt.Errorf("read source object %s: %w", href, getErr)
			}
			cache[key] = uid
		}
		copyHref := canonicalHref(targetHref(rule, uid))
		if seen[copyHref] {
			continue
		}
		seen[copyHref] = true
		hrefs = append(hrefs, copyHref)
	}
	return hrefs, nil
}
