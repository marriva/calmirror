// Package icskit prepares iCalendar objects for calmirror: it filters an event
// down to the fields a rule allows and stamps the copy with calmirror markers.
//
// The package is deliberately independent of the database and of the HTTP
// layer: it works on raw iCalendar bytes only.
package icskit

import (
	"bytes"
	"fmt"
	"time"

	"github.com/emersion/go-ical"
)

// Fields selects which optional event properties are copied into the mirror.
//
// Always copied regardless of the flags: UID, DTSTAMP, DTSTART, SEQUENCE,
// CREATED, LAST-MODIFIED, STATUS, every VTIMEZONE component of the source and
// the VCALENDAR root properties VERSION, PRODID and CALSCALE.
//
// Always dropped: CATEGORIES, TRANSP, CLASS, PRIORITY, ATTACH, METHOD and every
// property this package does not know.
type Fields struct {
	Title       bool
	Date        bool // DTEND and DURATION; DTSTART is always kept
	Recurrence  bool // RRULE, EXDATE, RDATE, RECURRENCE-ID and the override components
	Description bool
	Location    bool // LOCATION and GEO
	URL         bool
	Alarms      bool
	Attendees   bool // ATTENDEE, ORGANIZER, CONTACT (also inside VALARM)

	// Privacy (CLASS:PRIVATE) is an eligibility decision the engine makes, not a filter here.
}

// Filter returns a copy of the iCalendar object that keeps only the fields
// enabled in f. Every VEVENT of the object (master and overrides together) is
// kept, except that override components are dropped when Recurrence is false.
// VTIMEZONE components are always kept so that every TZID in the copy resolves.
func Filter(data []byte, f Fields) ([]byte, error) {
	cal, err := decodeCalendar(data)
	if err != nil {
		return nil, fmt.Errorf("filter ics: %w", err)
	}

	filtered := filterCalendar(cal.Component, f)
	if countEventComponents(filtered) == 0 {
		return nil, fmt.Errorf("filter ics: no VEVENT components left")
	}

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(&ical.Calendar{Component: filtered}); err != nil {
		return nil, fmt.Errorf("filter ics: encode: %w", err)
	}
	return buf.Bytes(), nil
}

// HasSchedulingProps reports whether the calendar carries scheduling properties
// (ATTENDEE or ORGANIZER) on any of its components. The calendar is parsed and
// its properties are inspected, so the same words inside SUMMARY or DESCRIPTION
// do not count. Input that cannot be parsed reports false.
func HasSchedulingProps(data []byte) bool {
	cal, err := decodeCalendar(data)
	if err != nil {
		return false
	}
	found := false
	var walk func(comp *ical.Component)
	walk = func(comp *ical.Component) {
		if found {
			return
		}
		if comp.Props.Get(ical.PropAttendee) != nil || comp.Props.Get(ical.PropOrganizer) != nil {
			found = true
			return
		}
		for _, child := range comp.Children {
			walk(child)
		}
	}
	walk(cal.Component)
	return found
}

// decodeCalendar parses an iCalendar object. go-ical panics on some malformed
// content lines (a parameter list that ends without a colon), so the panic is
// turned into an ordinary parse error: the daemon must not crash on a corrupt
// source object.
func decodeCalendar(data []byte) (cal *ical.Calendar, err error) {
	defer func() {
		if r := recover(); r != nil {
			cal, err = nil, fmt.Errorf("parse ics: malformed input: %v", r)
		}
	}()
	cal, err = ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("parse ics: %w", err)
	}
	return cal, nil
}

func countEventComponents(cal *ical.Component) int {
	n := 0
	for _, child := range cal.Children {
		if child.Name == ical.CompEvent {
			n++
		}
	}
	return n
}

func filterCalendar(in *ical.Component, f Fields) *ical.Component {
	out := ical.NewComponent(ical.CompCalendar)
	for _, name := range []string{ical.PropVersion, ical.PropProductID, ical.PropCalendarScale} {
		for _, prop := range in.Props[name] {
			out.Props.Add(cloneProp(prop))
		}
	}

	for _, child := range in.Children {
		switch child.Name {
		case ical.CompTimezone:
			out.Children = append(out.Children, cloneComponentTree(child))
		case ical.CompEvent:
			if !f.Recurrence && child.Props.Get(ical.PropRecurrenceID) != nil {
				continue
			}
			out.Children = append(out.Children, filterEvent(child, f))
		}
	}
	return out
}

func filterEvent(in *ical.Component, f Fields) *ical.Component {
	out := ical.NewComponent(in.Name)
	for name, props := range in.Props {
		if !keepEventProp(name, f) {
			continue
		}
		for _, prop := range props {
			cloned := cloneProp(prop)
			if f.Attendees {
				pinScheduleAgent(cloned)
			}
			out.Props.Add(cloned)
		}
	}
	for _, child := range in.Children {
		if child.Name == ical.CompAlarm && f.Alarms {
			out.Children = append(out.Children, cloneAlarm(child, f))
		}
	}
	ensureDateTimeStamp(out)
	return out
}

// keepEventProp reports whether a VEVENT property survives the filter. Every
// property without an explicit case is dropped, which covers CATEGORIES,
// TRANSP, CLASS, PRIORITY, ATTACH and unknown properties.
func keepEventProp(name string, f Fields) bool {
	switch name {
	case ical.PropUID, ical.PropDateTimeStamp, ical.PropDateTimeStart,
		ical.PropSequence, ical.PropCreated, ical.PropLastModified, ical.PropStatus:
		return true
	case ical.PropSummary:
		return f.Title
	case ical.PropDateTimeEnd, ical.PropDuration:
		return f.Date
	case ical.PropRecurrenceRule, ical.PropExceptionDates, ical.PropRecurrenceDates, ical.PropRecurrenceID:
		return f.Recurrence
	case ical.PropDescription:
		return f.Description
	case ical.PropLocation, ical.PropGeo:
		return f.Location
	case ical.PropAttendee, ical.PropOrganizer, ical.PropContact:
		return f.Attendees
	case ical.PropURL:
		return f.URL
	default:
		return false
	}
}

// cloneAlarm copies a VALARM through a default-deny allow-list. The always-drop
// list applies inside VALARM too: ATTACH (legal for AUDIO/EMAIL alarms) and
// unknown properties do not survive, and ATTENDEE/ORGANIZER follow the Attendees
// field. Nested components are not valid inside VALARM and are dropped.
func cloneAlarm(in *ical.Component, f Fields) *ical.Component {
	out := ical.NewComponent(in.Name)
	for name, props := range in.Props {
		if !keepAlarmProp(name, f) {
			continue
		}
		for _, prop := range props {
			cloned := cloneProp(prop)
			if f.Attendees {
				pinScheduleAgent(cloned)
			}
			out.Props.Add(cloned)
		}
	}
	return out
}

// keepAlarmProp reports whether a VALARM property is allowed into the copy.
func keepAlarmProp(name string, f Fields) bool {
	switch name {
	case ical.PropAction, ical.PropTrigger, ical.PropDuration, ical.PropRepeat,
		ical.PropDescription, ical.PropSummary:
		return true
	case ical.PropAttendee, ical.PropOrganizer:
		return f.Attendees
	default:
		return false
	}
}

// pinScheduleAgent pins a copied ATTENDEE or ORGANIZER to SCHEDULE-AGENT=NONE so
// the CalDAV server never schedules or sends invitations on the mirror's behalf.
// Params.Set replaces a source value, so the parameter is never duplicated.
func pinScheduleAgent(prop *ical.Prop) {
	switch prop.Name {
	case ical.PropAttendee, ical.PropOrganizer:
		prop.Params.Set("SCHEDULE-AGENT", "NONE")
	}
}

// ensureDateTimeStamp keeps the encoder happy: every VEVENT needs a DTSTAMP, and
// the copy is only made when the source object is about to be written anyway.
func ensureDateTimeStamp(comp *ical.Component) {
	if len(comp.Props[ical.PropDateTimeStamp]) == 0 {
		comp.Props.SetDateTime(ical.PropDateTimeStamp, time.Now().UTC())
	}
}

func cloneComponentTree(in *ical.Component) *ical.Component {
	out := ical.NewComponent(in.Name)
	for _, props := range in.Props {
		for _, prop := range props {
			out.Props.Add(cloneProp(prop))
		}
	}
	for _, child := range in.Children {
		out.Children = append(out.Children, cloneComponentTree(child))
	}
	return out
}

func cloneProp(in ical.Prop) *ical.Prop {
	return &ical.Prop{
		Name:   in.Name,
		Params: cloneParams(in.Params),
		Value:  in.Value,
	}
}

func cloneParams(in ical.Params) ical.Params {
	if len(in) == 0 {
		return ical.Params{}
	}
	out := make(ical.Params, len(in))
	for name, values := range in {
		out[name] = append([]string(nil), values...)
	}
	return out
}
