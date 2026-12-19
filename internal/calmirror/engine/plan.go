package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

// mirrorNamespace is calmirror's fixed UUID namespace. It is a constant of the
// project, never derived from a connection or a collection path: a copy's UID
// must survive a shard move, a rule recreation and a lost state.json, because
// the next run finds the copy by that UID.
var mirrorNamespace = uuid.MustParse("fbf444ad-6b2e-599d-bed9-5c9a52d7613f")

// sourceTokenSeparator is the field separator of icskit.SourceToken. The token
// starts with the source ETag, and a run uses that prefix to decide whether the
// body must be read again: an unchanged listing ETag means an unchanged token.
const sourceTokenSeparator = "\x1e"

// Action is what a run does with one source object. The order of the decisions
// is the specification's (§9.3): the first matching case wins, and a later
// task adds its case in front of the ones it must precede.
type Action int

const (
	// ActionNone means the source object is not a candidate at all: private
	// while include_private is off, cancelled, or outside the sync window.
	// Nothing is written; removing a copy that already exists is a deletion
	// decision and belongs to a later task.
	ActionNone Action = iota
	// ActionSkip means the copy needs no write.
	ActionSkip
	// ActionCreate means no copy exists yet; it is written with If-None-Match.
	ActionCreate
	// ActionUpdate means the copy exists and its source token changed; it is
	// rewritten with If-Match.
	ActionUpdate
	// ActionRestore means the rule remembers a copy the target no longer holds
	// (§9.3 step 7). The body is built as for a create and written with
	// If-None-Match: a copy that reappears in the same moment belongs to somebody
	// else and is never overwritten blind.
	ActionRestore
	// ActionBlocked means an existing copy must not be rewritten or deleted:
	// it is, or may have become, a scheduling object — an invitation — or it
	// could not be verified. Nothing is written; the run reports the reason.
	ActionBlocked
	// ActionAdopt means a copy is already in place under the deterministic
	// name but the state has no record of it. The run records the pair and
	// writes nothing: the name alone proves the copy is ours (§9.4.3).
	ActionAdopt
)

func (a Action) String() string {
	switch a {
	case ActionCreate:
		return "create"
	case ActionUpdate:
		return "update"
	case ActionRestore:
		return "restore"
	case ActionBlocked:
		return "blocked"
	case ActionAdopt:
		return "adopt"
	case ActionSkip:
		return "skip"
	default:
		return "none"
	}
}

// source is everything a run knows about one source object when it decides.
// eligible is the result of the source-side filter (privacy, cancellation, the
// sync window); token is the token stored for the copy, or the freshly computed
// one when the body was read.
type source struct {
	href     string
	uid      string
	token    string
	eligible bool
	// guardBody is the existing copy's body, read by the run only when the
	// copy's ETag is not one calmirror wrote: an edit from outside is the only
	// way a copy becomes an invitation without the listing saying so. nil means
	// the body was not read.
	guardBody []byte
	// guardErr is why that read failed, when it did. A copy that cannot be read
	// cannot be verified, and an unverified copy is not touched.
	guardErr error
	// ruleChanged reports that the rule's fingerprint moved since this copy was
	// written: the rule now copies different fields, or includes what it used
	// to exclude, so every existing copy is rewritten even when its source did
	// not change (§9.3.8).
	ruleChanged bool
}

// decide returns what to do with one source object, in the specification's
// order (§9.3), and the reason when the answer is ActionBlocked. This task
// implements the scheduling guard, adoption, re-creation of a copy that
// disappeared (§9.3 step 7), the rewrite of an existing copy when the rule's
// fingerprint moved (§9.3.8) or when the copy was edited from outside (§9.3.9),
// plus skip, create and update.
//
// The guard is made before every case that touches an existing copy, so it wins
// over the rule_fp rewrite, over repaired, over deletion and over any force path
// a later task adds. Only the two cases below that touch nothing — the object is
// not a candidate, or there is no copy of ours — may precede it.
//
// A copy with neither a record nor a schedule-tag has no signal at all: adoption
// (§9.4.3) claims such a copy without writing it. The claim rests on the name,
// which is derived from the source UID alone; a copy that carries a schedule-tag
// is blocked above and is never adopted.
func decide(src source, tgt *caldavkit.Object, st *state.ObjectState, rule store.Rule) (Action, string) {
	if tgt != nil && (st != nil || tgt.ScheduleTag != "") {
		if allowed, reason := copyMayBeWritten(src, *tgt, st); !allowed {
			return ActionBlocked, reason
		}
	}

	switch {
	case !src.eligible:
		return ActionNone, ""
	case st == nil && tgt == nil:
		// No copy and no memory of one: create it.
		return ActionCreate, ""
	case st == nil:
		// A copy is already there under the deterministic name, but the state
		// has no record of it: adopt it (§9.4.3). The run writes nothing; the
		// name alone identifies the copy. This is the map rebuild, not a §9.3
		// step: the copy is ours by name, so step 2's "foreign object" rule does
		// not apply.
		return ActionAdopt, ""
	case tgt == nil:
		// A record with no copy: the copy disappeared from the target, and the
		// source still wants it (§9.3 step 7). It is written again from the same
		// source body under the same deterministic name, so a restore cannot
		// duplicate anything.
		return ActionRestore, ""
	case src.ruleChanged, src.token != st.SourceToken, foreignEdit(st, *tgt):
		// A changed rule rewrites every copy (§9.3.8); so does an ETag that is
		// neither of calmirror's own (§9.3.9) — that copy was edited from the
		// outside, and the run undoes the edit and counts it as repaired.
		return ActionUpdate, ""
	default:
		return ActionSkip, ""
	}
}

// targetUID returns the copy's UID for a source UID. It is a UUIDv5 in
// calmirror's namespace plus the "@calmirror" domain, so it can never collide
// with a source object and does not change when the rule or the collection does.
func targetUID(sourceUID string) string {
	return uuid.NewSHA1(mirrorNamespace, []byte(sourceUID)).String() + "@calmirror"
}

// targetHref returns the copy's canonical path in the target collection. The
// name is derived from the source UID alone, which makes the target listing an
// index of the copies should state.json be lost.
func targetHref(rule store.Rule, sourceUID string) string {
	return collectionHref(rule.Target.Calendar) + copyNameForUID(sourceUID)
}

// collectionHref keeps one trailing slash on a collection path, so a rule whose
// calendar was written without one still produces a path inside the
// collection. Every path calmirror learns from discovery already ends in "/".
func collectionHref(path string) string {
	if path == "" || strings.HasSuffix(path, "/") {
		return path
	}
	return path + "/"
}

// canonicalHref is the engine's own spelling of CanonicalHref: the same rule
// under a name the rest of the package already reads.
func canonicalHref(href string) string {
	return CanonicalHref(href)
}

// CanonicalHref turns a resource href into the path calmirror stores and
// compares: no scheme or host, percent-decoding normalized. Two hrefs for the
// same resource that differ in encoding are the same object (§9.5), and a
// listing that answers an absolute URL names the object state.json recorded as
// a path.
func CanonicalHref(href string) string {
	parsed, err := url.Parse(href)
	if err != nil {
		return href
	}
	path := parsed.Path
	if decoded, err := url.PathUnescape(path); err == nil {
		path = decoded
	}
	return path
}

// fieldsFor converts the rule's field names into the filter icskit.Filter
// understands. "date" is always on: an event without a date cannot be placed on
// a calendar, and the store refuses a rule that drops it. A name the filter does
// not know is ignored here — rules are validated elsewhere, and guessing would
// silently copy more than the rule allows.
func fieldsFor(rule store.Rule) icskit.Fields {
	fields := icskit.Fields{Date: true}
	for _, name := range rule.Fields {
		switch name {
		case "title":
			fields.Title = true
		case "date":
			fields.Date = true
		case "recurrence":
			fields.Recurrence = true
		case "description":
			fields.Description = true
		case "location":
			fields.Location = true
		case "url":
			fields.URL = true
		case "alarms":
			fields.Alarms = true
		case "attendees":
			fields.Attendees = true
		}
	}
	return fields
}

// mirrorBody builds the bytes written to the target: the source filtered down to
// the rule's fields, the UID replaced with the copy's own UID, and the
// informational calmirror markers stamped after BEGIN:VCALENDAR.
func mirrorBody(sourceBytes []byte, rule store.Rule, sourceUID, uid string) ([]byte, error) {
	filtered, err := icskit.Filter(sourceBytes, fieldsFor(rule))
	if err != nil {
		return nil, err
	}
	reidentifed, err := replaceUID(filtered, uid)
	if err != nil {
		return nil, err
	}
	return icskit.Stamp(reidentifed, rule.ID, sourceUID)
}

// replaceUID sets the UID of every VEVENT to the copy's UID. The copy needs its
// own identity: a mirror that kept the source UID would collide with the source
// object on a server that holds both calendars, and a rule whose UID is its own
// can co-exist with anything a human created.
func replaceUID(data []byte, uid string) ([]byte, error) {
	calendar, err := decodeCalendar(data)
	if err != nil {
		return nil, fmt.Errorf("replace uid: %w", err)
	}

	replaced := false
	for _, component := range calendar.Component.Children {
		if component.Name != ical.CompEvent {
			continue
		}
		component.Props.SetText(ical.PropUID, uid)
		replaced = true
	}
	if !replaced {
		return nil, fmt.Errorf("replace uid: no VEVENT components")
	}

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(calendar); err != nil {
		return nil, fmt.Errorf("replace uid: encode: %w", err)
	}
	return buf.Bytes(), nil
}

// isPrivate reports whether any VEVENT of the object is classified PRIVATE. The
// property is read from the parsed object, so the same word inside SUMMARY or
// DESCRIPTION does not count; the filter drops CLASS from the copy, so this
// decision must be made before filtering.
func isPrivate(data []byte) (bool, error) {
	calendar, err := decodeCalendar(data)
	if err != nil {
		return false, fmt.Errorf("read class: %w", err)
	}
	for _, component := range calendar.Component.Children {
		if component.Name != ical.CompEvent {
			continue
		}
		class, err := component.Props.Text(ical.PropClass)
		if err != nil {
			return false, fmt.Errorf("read class: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(class), "PRIVATE") {
			return true, nil
		}
	}
	return false, nil
}

// decodeCalendar parses an iCalendar object. go-ical panics on some malformed
// content lines, and a corrupt source object must become an ordinary error, not
// a crash of the daemon.
func decodeCalendar(data []byte) (calendar *ical.Calendar, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			calendar, err = nil, fmt.Errorf("parse ics: malformed input: %v", recovered)
		}
	}()
	calendar, err = ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("parse ics: %w", err)
	}
	return calendar, nil
}

// tokenHasETag reports whether token was built from etag. SourceToken starts
// with the ETag and continues with the separator, so a listing whose ETag
// matches the token's means the stored body is still current and the run may
// skip the GET.
func tokenHasETag(token, etag string) bool {
	if etag == "" {
		return false
	}
	rest, ok := strings.CutPrefix(token, etag)
	return ok && strings.HasPrefix(rest, sourceTokenSeparator)
}

// controlReadInterval is how often a quiet object's source body is re-read even
// though its listing ETag has not moved (§9.4.4). A server may change the
// content without changing the ETag — Yandex does (§6) — so the ETag shortens
// the read interval, it never abolishes the read.
const controlReadInterval = time.Hour

// controlReadDue reports whether the control pass must read the source body even
// though the listing ETag still matches the stored token. A record with no
// body_read_at has not had its body read since it was written — a state from an
// older build, or a copy claimed by adoption — so it is due at once: nothing
// proves the stored token describes the current body.
func controlReadDue(st *state.ObjectState, now time.Time) bool {
	if st == nil || st.BodyReadAt.IsZero() {
		return true
	}
	return now.Sub(st.BodyReadAt) >= controlReadInterval
}

// syncFrom parses rule.SyncFrom as a calendar date at UTC midnight, which is
// the form icskit.TouchesOnOrAfter expects: it takes the date components in UTC
// and forms the local midnight in the caller's zone. Parsing in the configured
// zone instead would shift the window by a day near midnight.
func syncFrom(rule store.Rule) (time.Time, error) {
	if rule.SyncFrom == "" {
		return time.Time{}, nil
	}
	from, err := time.Parse("2006-01-02", rule.SyncFrom)
	if err != nil {
		return time.Time{}, fmt.Errorf("rule %q: sync_from %q is not a date (want YYYY-MM-DD): %w", rule.ID, rule.SyncFrom, err)
	}
	return from, nil
}

// ruleFingerprint identifies the rule's filtering decisions. Task 10 uses it to
// notice that a rule now copies different fields and the old copies must be
// rewritten; storing it now keeps the state file ready for that comparison.
// Field order does not matter, because []string is a set here.
func ruleFingerprint(rule store.Rule) string {
	fields := slices.Clone(rule.Fields)
	slices.Sort(fields)

	digest := sha256.New()
	for _, field := range fields {
		digest.Write([]byte(field))
		digest.Write([]byte{0})
	}
	fmt.Fprintf(digest, "include_private=%t\x00sync_from=%s", rule.IncludePrivate, rule.SyncFrom)
	return hex.EncodeToString(digest.Sum(nil))
}
