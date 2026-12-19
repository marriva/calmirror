package icskit

import (
	"fmt"
	"sort"
	"strings"

	"github.com/emersion/go-ical"
)

// Separators used to build SourceToken. They are not part of the text property
// values the token is built from, so the token stays unambiguous.
const (
	tokenSeparator            = "\x1e" // between the token's own fields
	fingerprintFieldSeparator = "\x1f" // between the fields of one VEVENT tuple
)

// SourceUID returns the UID shared by every VEVENT component of the object.
//
// The identity of a mirrored object is its source UID, so components that
// disagree on the UID are an error rather than a guess: an object without a
// usable, unambiguous UID cannot be keyed and must be reported as an object
// error instead of being mirrored.
func SourceUID(data []byte) (string, error) {
	cal, err := decodeCalendar(data)
	if err != nil {
		return "", fmt.Errorf("source uid: %w", err)
	}
	return objectUID(cal.Component)
}

// IsCancelled reports whether the source object was cancelled.
//
// Only two signals count: METHOD:CANCEL on the calendar object, or STATUS:
// CANCELLED on a VEVENT without RECURRENCE-ID. A cancelled override belongs to
// a series whose master is still active, so it is not a cancellation of the
// object and is copied as is. Everything is read from parsed properties: the
// same words inside DESCRIPTION or SUMMARY mean nothing.
func IsCancelled(data []byte) (bool, error) {
	cal, err := decodeCalendar(data)
	if err != nil {
		return false, fmt.Errorf("is cancelled: %w", err)
	}

	if method := cal.Component.Props.Get(ical.PropMethod); method != nil {
		if strings.EqualFold(strings.TrimSpace(method.Value), "CANCEL") {
			return true, nil
		}
	}

	events := eventComponents(cal.Component)
	if len(events) == 0 {
		return false, fmt.Errorf("is cancelled: no VEVENT components")
	}
	for _, comp := range events {
		if comp.Props.Get(ical.PropRecurrenceID) != nil {
			continue // an override is part of the series, not the master
		}
		if status := comp.Props.Get(ical.PropStatus); status != nil {
			if strings.EqualFold(strings.TrimSpace(status.Value), string(ical.EventCancelled)) {
				return true, nil
			}
		}
	}
	return false, nil
}

// SourceToken returns the token stored in state and compared on every run:
//
//	etag + "\x1e" + uid + "\x1e" + fingerprint
//
// The fingerprint covers every VEVENT of the object — RECURRENCE-ID, DTSTART,
// SUMMARY and the RRULE/EXDATE/RDATE values — so a source that changes content
// without changing its ETag (Yandex does this) still changes the token. Moving
// a single occurrence of a series rewrites that occurrence's tuple.
func SourceToken(etag string, data []byte) (string, error) {
	cal, err := decodeCalendar(data)
	if err != nil {
		return "", fmt.Errorf("source token: %w", err)
	}
	uid, err := objectUID(cal.Component)
	if err != nil {
		return "", fmt.Errorf("source token: %w", err)
	}
	return etag + tokenSeparator + uid + tokenSeparator + eventFingerprint(cal.Component), nil
}

// objectUID returns the UID shared by every VEVENT of the calendar component.
func objectUID(cal *ical.Component) (string, error) {
	events := eventComponents(cal)
	if len(events) == 0 {
		return "", fmt.Errorf("source uid: no VEVENT components")
	}
	uid, err := eventUID(events[0])
	if err != nil {
		return "", err
	}
	for _, comp := range events[1:] {
		other, err := eventUID(comp)
		if err != nil {
			return "", err
		}
		if other != uid {
			return "", fmt.Errorf("source uid: VEVENT components disagree on UID: %q and %q", uid, other)
		}
	}
	return uid, nil
}

// eventUID returns the trimmed UID of one VEVENT, or an error when it has none.
func eventUID(comp *ical.Component) (string, error) {
	uid, err := comp.Props.Text(ical.PropUID)
	if err != nil {
		return "", fmt.Errorf("source uid: %w", err)
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return "", fmt.Errorf("source uid: VEVENT has no UID")
	}
	return uid, nil
}

// eventFingerprint encodes every VEVENT of the object as one sorted tuple set.
// Sorting makes the token independent of component, property and value order,
// so a server reshuffling the same object does not force a rewrite.
func eventFingerprint(cal *ical.Component) string {
	propOrder := [...]string{
		ical.PropRecurrenceID,
		ical.PropDateTimeStart,
		ical.PropSummary,
		ical.PropRecurrenceRule,
		ical.PropExceptionDates,
		ical.PropRecurrenceDates,
	}
	var tuples []string
	for _, comp := range eventComponents(cal) {
		var fields []string
		for _, name := range propOrder {
			for _, prop := range comp.Props.Values(name) {
				for _, value := range fingerprintValues(name, prop.Value) {
					fields = append(fields, name+":"+value)
				}
			}
		}
		sort.Strings(fields)
		tuples = append(tuples, strings.Join(fields, fingerprintFieldSeparator))
	}
	sort.Strings(tuples)
	return strings.Join(tuples, tokenSeparator)
}

// fingerprintValues normalizes one property value. EXDATE and RDATE legally
// carry a comma-separated value list, so it is split into single values; RRULE is
// left whole because its parts (BYDAY and friends) use commas themselves.
func fingerprintValues(name, value string) []string {
	value = strings.TrimSpace(value)
	if name != ical.PropExceptionDates && name != ical.PropRecurrenceDates {
		return []string{value}
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// eventComponents returns the VEVENT children of a calendar component in source
// order. Components nested deeper are not events.
func eventComponents(cal *ical.Component) []*ical.Component {
	var out []*ical.Component
	for _, child := range cal.Children {
		if child.Name == ical.CompEvent {
			out = append(out, child)
		}
	}
	return out
}
