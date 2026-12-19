package icskit

import (
	"fmt"
	"strings"
	"time"

	"github.com/emersion/go-ical"
)

const (
	// syncHorizonYears bounds the forward expansion of a recurrence. A series is
	// expanded at most this far past sync_from: far beyond any real calendar,
	// close enough to keep an endless RRULE cheap.
	syncHorizonYears = 10

	// defaultEventDuration is used when a VEVENT carries neither DTEND nor a
	// usable DURATION.
	defaultEventDuration = time.Hour
)

// TouchesOnOrAfter reports whether the object has an occurrence that ends on or
// after the calendar date from, expanding recurring series up to syncHorizonYears
// into the future. A series that started long before from but still has
// occurrences after it touches; a series that ended before from does not.
//
// from is a calendar date, normally rule.SyncFrom parsed at UTC midnight: its
// date components are taken in UTC and its midnight is formed in loc, so "on or
// after from" means the local midnight of that date in the caller's zone. loc is
// also the default zone for floating (TZID-less) times; a nil loc means UTC.
//
// The check is fail-open: unparseable input, an unknown TZID or an invalid
// recurrence reports true and a nil error. A false answer lets the engine delete
// an existing copy, so anything this function cannot understand must keep it.
func TouchesOnOrAfter(data []byte, from time.Time, loc *time.Location) (bool, error) {
	if from.IsZero() {
		return true, nil
	}
	if loc == nil {
		loc = time.UTC
	}

	cal, err := decodeCalendar(data)
	if err != nil {
		return true, nil
	}
	events := eventComponents(cal.Component)
	if len(events) == 0 {
		return true, nil
	}

	y, m, d := from.UTC().Date()
	windowStart := time.Date(y, m, d, 0, 0, 0, 0, loc)
	windowEnd := windowStart.AddDate(syncHorizonYears, 0, 0)

	for _, comp := range events {
		touches, err := componentTouches(comp, windowStart, windowEnd, loc)
		if err != nil {
			return true, nil
		}
		if touches {
			return true, nil
		}
	}
	return false, nil
}

// componentTouches reports whether one VEVENT has an occurrence in
// [windowStart, windowEnd]. Masters and overrides are expanded independently: an
// override is an occurrence of the series on its own, and a duplicate instant
// between master and override cannot change a yes/no answer.
func componentTouches(comp *ical.Component, windowStart, windowEnd time.Time, loc *time.Location) (bool, error) {
	if hasMultiValueDates(comp) {
		// go-ical cannot parse one EXDATE/RDATE carrying several comma-separated
		// values (Yandex writes EXDATE that way). Normalize a copy, never the
		// decoded source.
		comp = cloneComponentTree(comp)
		splitMultiValueDates(comp, ical.PropExceptionDates)
		splitMultiValueDates(comp, ical.PropRecurrenceDates)
	}

	set, err := comp.RecurrenceSet(loc)
	if err != nil {
		return false, err
	}
	if set == nil {
		// go-ical builds a set only from RRULE: a component with RDATE but without
		// RRULE is not expanded. Its occurrences cannot be reasoned about here, so
		// it is fail-open.
		if len(comp.Props.Values(ical.PropRecurrenceDates)) > 0 {
			return true, nil
		}
		return singleOccurrenceTouches(comp, windowStart, windowEnd, loc)
	}

	// An occurrence that starts before the window but overlaps it (a multi-day
	// event) touches too, so the search starts one occurrence length earlier.
	// After stops at the first match instead of materializing ten years of
	// occurrences, which is all a yes/no answer needs.
	lookFrom := windowStart
	if start, err := comp.Props.DateTime(ical.PropDateTimeStart, loc); err == nil && !start.IsZero() {
		if duration := eventEnd(comp, start, loc).Sub(start); duration > 0 {
			lookFrom = windowStart.Add(-duration)
		}
	}
	next := set.After(lookFrom, true)
	if next.IsZero() || next.After(windowEnd) {
		return false, nil
	}
	return true, nil
}

// singleOccurrenceTouches reports whether a non-recurring VEVENT overlaps
// [windowStart, windowEnd].
func singleOccurrenceTouches(comp *ical.Component, windowStart, windowEnd time.Time, loc *time.Location) (bool, error) {
	start, err := comp.Props.DateTime(ical.PropDateTimeStart, loc)
	if err != nil {
		return false, err
	}
	if start.IsZero() {
		return false, fmt.Errorf("sync window: VEVENT has no DTSTART")
	}
	end := eventEnd(comp, start, loc)
	if end.Before(windowStart) || start.After(windowEnd) {
		return false, nil
	}
	return true, nil
}

// eventEnd returns the end of a VEVENT: DTEND when it is present, parseable and
// after the start, else DTSTART plus a usable DURATION, else an hour. Falling
// back to a positive length only makes the window check more permissive, which
// is the safe direction.
func eventEnd(comp *ical.Component, start time.Time, loc *time.Location) time.Time {
	if prop := comp.Props.Get(ical.PropDateTimeEnd); prop != nil {
		if end, err := prop.DateTime(loc); err == nil && end.After(start) {
			return end
		}
	}
	if prop := comp.Props.Get(ical.PropDuration); prop != nil {
		if dur, err := prop.Duration(); err == nil && dur > 0 {
			return start.Add(dur)
		}
	}
	return start.Add(defaultEventDuration)
}

// hasMultiValueDates reports whether any EXDATE or RDATE of the component packs
// several values into one property.
func hasMultiValueDates(comp *ical.Component) bool {
	for _, name := range []string{ical.PropExceptionDates, ical.PropRecurrenceDates} {
		for _, prop := range comp.Props.Values(name) {
			if strings.Contains(prop.Value, ",") {
				return true
			}
		}
	}
	return false
}

// splitMultiValueDates rewrites comma-separated EXDATE or RDATE values into one
// property per value, keeping their parameters.
func splitMultiValueDates(comp *ical.Component, name string) {
	props := comp.Props.Values(name)
	if len(props) == 0 {
		return
	}
	comp.Props.Del(name)
	for _, prop := range props {
		for _, part := range strings.Split(prop.Value, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			cloned := cloneProp(prop)
			cloned.Value = part
			comp.Props.Add(cloned)
		}
	}
}
