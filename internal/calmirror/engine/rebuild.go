package engine

// The admin "rebuild state" action rebuilds one rule's memory from the
// target collection after state.json was lost, quarantined or replaced. It is
// deliberately not a run: nothing is written to either calendar, no source
// object is read, and no deletion guard is consulted or lifted.
//
// What a run's adoption step does from the source side, a rebuild does from the
// target side. The target listing is the index — a copy's name is
// cm-<sha1(source_uid)[:20]>.ics — and every copy carries the source UID it was
// made from in its X-CALMIRROR-SOURCE-UID marker, so the pair (copy, source UID)
// can be recovered without reading the source collection at all. adoptByHref
// still makes the pairing: the marker is only a hint, and a copy whose name does
// not derive from the marker's UID is left alone.
//
// A record written here knows the target side of the pair but not the source
// side: the source href and the source token need a source read, which the
// rebuild does not do. That is safe: a record without a source href is not a
// deletion candidate (scanCandidates proves nothing from it), and the next run
// fills both in through the same adoption path it uses after a state loss. That
// run rewrites each copy once, because the stored token is empty; the quiet path
// is back on the run after it.

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
)

// copySourceUIDMarker is the informational property icskit.Stamp writes into
// every copy. Adoption never consults it — the deterministic name is the whole
// index (§9.4.3) — but a rebuild has no other way to learn the source UID of a
// copy, so it reads the marker here and lets adoptByHref verify that the name
// really derives from that UID. The name is spelled here rather than imported
// because icskit keeps it unexported next to the writer.
const (
	copySourceUIDMarker = "X-CALMIRROR-SOURCE-UID"
	copyRuleMarker      = "X-CALMIRROR"
)

// Rebuild restores one rule's state from the target collection and saves it.
// It fails without writing anything when the target cannot be listed or a copy
// cannot be read: a memory rebuilt from an incomplete listing would be worse
// than an empty one, because the next run would treat what the rebuild missed as
// something to write or delete.
//
// A rule that has never run has no records to rebuild: Rebuild then writes the
// rule's entry with an empty object map, which is what a run would have written.
// Nothing else in state.json is touched, so rebuilding one rule never drops
// another rule's records.
func (r *Runner) Rebuild(ctx context.Context, ruleID string) error {
	if r.deps.Store == nil {
		return errors.New("calmirror: engine: Deps.Store is required")
	}
	if r.deps.DataDir == "" {
		return errors.New("calmirror: engine: Deps.DataDir is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	accounts := r.deps.Store.Accounts()
	rule, ok := findRule(accounts, ruleID)
	if !ok {
		return fmt.Errorf("calmirror: rule %q does not exist", ruleID)
	}
	client, err := r.clientOf(accounts, rule.Target.Connection, nil)
	if err != nil {
		return fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	tgtObjs, err := client.ListObjects(ctx, rule.Target.Calendar)
	if err != nil {
		return fmt.Errorf("calmirror: rule %q: list target: %w", ruleID, err)
	}
	targets := make(map[string]caldavkit.Object, len(tgtObjs))
	for _, object := range tgtObjs {
		key := canonicalHref(object.Href)
		if _, exists := targets[key]; !exists {
			targets[key] = object
		}
	}

	// The copy bodies are read before the state lock is taken: they are the slow
	// part of a rebuild, and a run of another rule only adds its own records,
	// which the load below sees.
	adoptions, err := r.copyAdoptions(ctx, client, tgtObjs)
	if err != nil {
		return fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}

	r.persist.Lock()
	defer r.persist.Unlock()

	st, err := state.Load(r.deps.DataDir)
	if err != nil {
		return fmt.Errorf("calmirror: rule %q: %w", ruleID, err)
	}
	ruleState := st.Rules[rule.ID]
	changed := false
	if ruleState == nil {
		ruleState = &state.RuleState{RuleFP: ruleFingerprint(rule), Objects: map[string]*state.ObjectState{}}
		st.Rules[rule.ID] = ruleState
		changed = true
	}
	if ruleState.Objects == nil {
		ruleState.Objects = map[string]*state.ObjectState{}
	}

	// A copy the state already remembers is not a rebuild candidate: its record
	// carries the source token, and replacing it with a rebuilt one would throw
	// that away. Both halves are checked — a record is keyed by source UID and
	// names a target href, and either one being present means the pair is known.
	recordedHrefs := make(map[string]bool, len(ruleState.Objects))
	for _, record := range ruleState.Objects {
		if record != nil {
			recordedHrefs[canonicalHref(record.TargetHref)] = true
		}
	}
	for uid := range adoptions {
		if _, exists := ruleState.Objects[uid]; exists {
			delete(adoptions, uid)
			continue
		}
		copyHref := canonicalHref(collectionHref(rule.Target.Calendar) + copyNameForUID(uid))
		if recordedHrefs[copyHref] {
			delete(adoptions, uid)
		}
	}

	// adoptByHref is the one authority on which name belongs to which UID, so a
	// copy whose name does not match its marker is not recorded.
	if adopted, _ := adoptRecords(ruleState, targets, tgtObjs, adoptions, r.now()); adopted > 0 {
		changed = true
	}
	if !changed {
		return nil
	}
	if err := state.Save(r.deps.DataDir, st); err != nil {
		return fmt.Errorf("calmirror: rule %q: save state: %w", ruleID, err)
	}
	return nil
}

// copyAdoptions reads the source UID of every copy in the target listing. A copy
// whose body cannot be read fails the rebuild: leaving it out would silently
// record an incomplete memory. An object that is not a calmirror copy name, or
// that carries no marker (something else wrote it), is skipped — it is not this
// rule's copy to claim.
//
// The GET uses the href exactly as the listing reported it, while the index is
// keyed by the canonical path, so two spellings of one object are read once.
func (r *Runner) copyAdoptions(ctx context.Context, client CollectionClient, tgtObjs []caldavkit.Object) (map[string]adoption, error) {
	adoptions := make(map[string]adoption, len(tgtObjs))
	seen := make(map[string]bool, len(tgtObjs))
	for _, object := range tgtObjs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		href := canonicalHref(object.Href)
		if seen[href] || !isCopyName(path.Base(href)) {
			continue
		}
		seen[href] = true
		data, _, err := client.GetObject(ctx, object.Href)
		if err != nil {
			return nil, fmt.Errorf("read copy %s: %w", href, err)
		}
		uid, err := copySourceUID(data)
		if err != nil {
			return nil, fmt.Errorf("read copy %s: %w", href, err)
		}
		if uid == "" {
			continue
		}
		// The same source UID twice is the same copy seen twice: like
		// adoptByHref, the first listing entry wins.
		if _, exists := adoptions[uid]; exists {
			continue
		}
		adoptions[uid] = adoption{}
	}
	return adoptions, nil
}

// copySourceUID reads the informational source-UID marker of one copy. A copy
// without the marker yields "", which the caller reads as "not ours"; a body
// that does not parse is an error, because a copy that cannot be understood
// cannot be paired with anything.
func copySourceUID(data []byte) (string, error) {
	_, uid, err := copyMarkers(data)
	return uid, err
}

// copyMarkers reads both informational markers of one copy: the rule that wrote
// it and the source UID it mirrors. A missing marker yields "", which its caller
// reads as "not ours"; a body that does not parse is an error, because a copy
// that cannot be understood cannot be paired with anything.
func copyMarkers(data []byte) (ruleID, sourceUID string, err error) {
	calendar, err := decodeCalendar(data)
	if err != nil {
		return "", "", err
	}
	ruleID, err = calendar.Component.Props.Text(copyRuleMarker)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", copyRuleMarker, err)
	}
	sourceUID, err = calendar.Component.Props.Text(copySourceUIDMarker)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", copySourceUIDMarker, err)
	}
	return ruleID, sourceUID, nil
}
