package icskit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emersion/go-ical"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata %s: %v", name, err)
	}
	return data
}

func testCalendar(t *testing.T, data []byte) *ical.Calendar {
	t.Helper()
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		t.Fatalf("decode ics: %v\n%s", err, data)
	}
	return cal
}

func walkComponents(comp *ical.Component, fn func(*ical.Component)) {
	fn(comp)
	for _, child := range comp.Children {
		walkComponents(child, fn)
	}
}

func componentsNamed(cal *ical.Calendar, name string) []*ical.Component {
	var out []*ical.Component
	walkComponents(cal.Component, func(comp *ical.Component) {
		if comp.Name == name {
			out = append(out, comp)
		}
	})
	return out
}

func eventsOf(cal *ical.Calendar) []*ical.Component {
	return componentsNamed(cal, ical.CompEvent)
}

func propValue(comp *ical.Component, name string) string {
	if prop := comp.Props.Get(name); prop != nil {
		return prop.Value
	}
	return ""
}

// containsRawProp reports whether data has a content line for the given property.
// Unlike strings.Contains it does not match the same word inside a value or UID.
func containsRawProp(data []byte, name string) bool {
	needle := strings.ToUpper(name)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.ToUpper(strings.TrimSuffix(line, "\r"))
		if i := strings.IndexAny(line, ";:"); i >= 0 && line[:i] == needle {
			return true
		}
	}
	return false
}

func TestFilterDropsAttendeesAndOrganizer(t *testing.T) {
	in := readTestdata(t, "event_with_attendees.ics")
	out, err := Filter(in, Fields{Title: true, Date: true, Recurrence: true})
	if err != nil {
		t.Fatal(err)
	}
	if HasSchedulingProps(out) {
		t.Fatalf("копия содержит ORGANIZER/ATTENDEE:\n%s", out)
	}
	body := strings.ToUpper(string(out))
	if !strings.Contains(body, "SUMMARY:") {
		t.Fatalf("title потерян:\n%s", out)
	}
	if !strings.Contains(body, "DTSTART") {
		t.Fatalf("DTSTART потерян:\n%s", out)
	}
	for _, banned := range []string{"ATTENDEE", "ORGANIZER"} {
		if containsRawProp(out, banned) {
			t.Fatalf("%s просочился в копию:\n%s", banned, out)
		}
	}
}

func TestFilterKeepsAllVEventsAndTimezone(t *testing.T) {
	allDates := Fields{Title: true, Date: true, Recurrence: true}

	t.Run("master and override together", func(t *testing.T) {
		out, err := Filter(readTestdata(t, "event_with_attendees.ics"), allDates)
		if err != nil {
			t.Fatal(err)
		}
		events := eventsOf(testCalendar(t, out))
		if len(events) != 2 {
			t.Fatalf("VEVENT components = %d, want 2 (master + override):\n%s", len(events), out)
		}
		if propValue(events[0], ical.PropRecurrenceID) != "" {
			t.Fatalf("first VEVENT must be the master:\n%s", out)
		}
		if propValue(events[1], ical.PropRecurrenceID) == "" {
			t.Fatalf("second VEVENT must keep RECURRENCE-ID:\n%s", out)
		}
	})

	t.Run("VTIMEZONE kept and TZID preserved", func(t *testing.T) {
		out, err := Filter(readTestdata(t, "event_with_timezone.ics"), allDates)
		if err != nil {
			t.Fatal(err)
		}
		cal := testCalendar(t, out)
		zones := componentsNamed(cal, ical.CompTimezone)
		if len(zones) != 1 {
			t.Fatalf("VTIMEZONE components = %d, want 1:\n%s", len(zones), out)
		}
		if got := propValue(zones[0], ical.PropTimezoneID); got != "Europe/Moscow" {
			t.Fatalf("TZID = %q, want Europe/Moscow", got)
		}
		events := eventsOf(cal)
		if len(events) != 1 {
			t.Fatalf("VEVENT components = %d, want 1", len(events))
		}
		dtstart := events[0].Props.Get(ical.PropDateTimeStart)
		if dtstart == nil || dtstart.Params.Get(ical.ParamTimezoneID) != "Europe/Moscow" {
			t.Fatalf("DTSTART lost its TZID:\n%s", out)
		}
		if events[0].Props.Get(ical.PropDateTimeEnd) == nil {
			t.Fatalf("DTEND потерян:\n%s", out)
		}
		if events[0].Props.Get(ical.PropRecurrenceRule) == nil {
			t.Fatalf("RRULE потерян:\n%s", out)
		}
		if events[0].Props.Get(ical.PropExceptionDates) == nil {
			t.Fatalf("EXDATE потерян:\n%s", out)
		}
	})

	t.Run("VTIMEZONE kept even with every flag off", func(t *testing.T) {
		out, err := Filter(readTestdata(t, "event_with_timezone.ics"), Fields{})
		if err != nil {
			t.Fatal(err)
		}
		cal := testCalendar(t, out)
		if got := len(componentsNamed(cal, ical.CompTimezone)); got != 1 {
			t.Fatalf("VTIMEZONE components = %d, want 1:\n%s", got, out)
		}
		events := eventsOf(cal)
		if len(events) != 1 {
			t.Fatalf("VEVENT components = %d, want 1", len(events))
		}
		if events[0].Props.Get(ical.PropDateTimeEnd) != nil {
			t.Fatalf("DTEND must be gated by Date:\n%s", out)
		}
		if events[0].Props.Get(ical.PropDateTimeStart) == nil {
			t.Fatalf("DTSTART must always be kept:\n%s", out)
		}
	})
}

func TestFilterDropsOverridesWhenRecurrenceDisabled(t *testing.T) {
	out, err := Filter(readTestdata(t, "event_with_attendees.ics"), Fields{Title: true, Date: true})
	if err != nil {
		t.Fatal(err)
	}
	events := eventsOf(testCalendar(t, out))
	if len(events) != 1 {
		t.Fatalf("VEVENT components = %d, want 1 (override dropped):\n%s", len(events), out)
	}
	if events[0].Props.Get(ical.PropRecurrenceID) != nil {
		t.Fatalf("master must not carry RECURRENCE-ID:\n%s", out)
	}
	if events[0].Props.Get(ical.PropRecurrenceRule) != nil {
		t.Fatalf("RRULE must be gated by Recurrence:\n%s", out)
	}
}

const icsWithMethodAndExtras = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
CALSCALE:GREGORIAN
METHOD:REQUEST
BEGIN:VEVENT
UID:method-event@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261103T090000Z
DTEND:20261103T093000Z
SUMMARY:Review
DESCRIPTION:notes
CLASS:PRIVATE
PRIORITY:5
TRANSP:OPAQUE
CATEGORIES:work
ATTACH:https://example.com/agenda.pdf
X-RANDOM:junk
END:VEVENT
END:VCALENDAR
`

func TestFilterDropsMethodAndUnknownProps(t *testing.T) {
	// CLASS is always stripped from the copy; privacy is an eligibility decision
	// made by the engine before Filter.
	fields := Fields{
		Title: true, Date: true, Recurrence: true, Description: true,
		Location: true, URL: true, Alarms: true, Attendees: true,
	}
	out, err := Filter([]byte(icsWithMethodAndExtras), fields)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ToUpper(string(out))
	for _, banned := range []string{"METHOD", "CATEGORIES", "TRANSP", "CLASS", "PRIORITY", "ATTACH", "X-RANDOM"} {
		if strings.Contains(body, banned+":") || strings.Contains(body, banned+";") {
			t.Errorf("%s must always be dropped:\n%s", banned, out)
		}
	}
	for _, kept := range []string{
		"VERSION:2.0", "PRODID:", "CALSCALE:GREGORIAN",
		"UID:method-event@example.com", "DTSTAMP:", "DTSTART:", "SUMMARY:Review",
	} {
		if !strings.Contains(body, strings.ToUpper(kept)) {
			t.Errorf("%s must be kept:\n%s", kept, out)
		}
	}
}

const icsWithOptionalFields = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
CALSCALE:GREGORIAN
BEGIN:VEVENT
UID:optional@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261104T120000Z
DTEND:20261104T130000Z
SUMMARY:Lunch
DESCRIPTION:Bring cake
LOCATION:Cafe
GEO:55.7558;37.6173
URL:https://example.com/lunch
SEQUENCE:2
CREATED:20261001T090000Z
LAST-MODIFIED:20261002T090000Z
STATUS:CONFIRMED
RRULE:FREQ=MONTHLY
ATTENDEE;CN=Ann:mailto:ann@example.com
ORGANIZER:mailto:boss@example.com
CONTACT:Jim
BEGIN:VALARM
ACTION:DISPLAY
TRIGGER:-PT15M
DESCRIPTION:Reminder
END:VALARM
END:VEVENT
END:VCALENDAR
`

func TestFilterFlagsGateOptionalFields(t *testing.T) {
	t.Run("all flags off keeps only required props", func(t *testing.T) {
		out, err := Filter([]byte(icsWithOptionalFields), Fields{})
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ToUpper(string(out))
		for _, banned := range []string{
			"SUMMARY", "DESCRIPTION", "LOCATION", "GEO", "URL",
			"ATTENDEE", "ORGANIZER", "CONTACT", "DTEND", "RRULE",
		} {
			if containsRawProp(out, banned) {
				t.Errorf("%s must be off by default:\n%s", banned, out)
			}
		}
		if strings.Contains(body, "BEGIN:VALARM") {
			t.Errorf("VALARM must be off by default:\n%s", out)
		}
		for _, kept := range []string{
			"UID:optional@example.com", "DTSTAMP:", "DTSTART:",
			"SEQUENCE:2", "CREATED:", "LAST-MODIFIED:", "STATUS:CONFIRMED",
		} {
			if !strings.Contains(body, strings.ToUpper(kept)) {
				t.Errorf("%s must always be kept:\n%s", kept, out)
			}
		}
	})

	t.Run("all flags on keeps every optional prop", func(t *testing.T) {
		fields := Fields{
			Title: true, Date: true, Recurrence: true, Description: true,
			Location: true, URL: true, Alarms: true, Attendees: true,
		}
		out, err := Filter([]byte(icsWithOptionalFields), fields)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ToUpper(string(out))
		for _, kept := range []string{
			"SUMMARY", "DESCRIPTION", "LOCATION", "GEO", "URL",
			"ATTENDEE", "ORGANIZER", "CONTACT", "DTEND", "RRULE",
		} {
			if !containsRawProp(out, kept) {
				t.Errorf("%s must be kept when its flag is on:\n%s", kept, out)
			}
		}
		for _, kept := range []string{
			"SUMMARY:LUNCH", "DESCRIPTION:BRING CAKE", "LOCATION:CAFE", "GEO:55.7558",
			"URL:HTTPS://EXAMPLE.COM/LUNCH", "CONTACT:JIM", "RRULE:FREQ=MONTHLY", "TRIGGER:-PT15M",
			"BEGIN:VALARM",
		} {
			if !strings.Contains(body, kept) {
				t.Errorf("%s must be kept when its flag is on:\n%s", kept, out)
			}
		}
	})

	t.Run("alarms on but attendees off", func(t *testing.T) {
		out, err := Filter([]byte(icsWithOptionalFields), Fields{Alarms: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(string(out)), "BEGIN:VALARM") {
			t.Fatalf("VALARM потерян:\n%s", out)
		}
		if containsRawProp(out, "ATTENDEE") || containsRawProp(out, "ORGANIZER") {
			t.Fatalf("attendees leaked into copy:\n%s", out)
		}
	})

	t.Run("duration gated by date", func(t *testing.T) {
		in := `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:duration@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261104T120000Z
DURATION:PT1H
SUMMARY:Focus
END:VEVENT
END:VCALENDAR
`
		out, err := Filter([]byte(in), Fields{Title: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "DURATION") {
			t.Fatalf("DURATION must be gated by Date:\n%s", out)
		}
		out, err = Filter([]byte(in), Fields{Title: true, Date: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), "DURATION:PT1H") {
			t.Fatalf("DURATION потерян:\n%s", out)
		}
	})
}

const icsWithAlarmAttendee = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:alarm-attendee@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261104T120000Z
SUMMARY:Email reminder
BEGIN:VALARM
ACTION:EMAIL
TRIGGER:-PT30M
ATTENDEE:mailto:ann@example.com
END:VALARM
END:VEVENT
END:VCALENDAR
`

func TestFilterStripsAlarmAttendeeWhenAttendeesOff(t *testing.T) {
	out, err := Filter([]byte(icsWithAlarmAttendee), Fields{Title: true, Alarms: true})
	if err != nil {
		t.Fatal(err)
	}
	if HasSchedulingProps(out) {
		t.Fatalf("VALARM leaked ATTENDEE:\n%s", out)
	}
	if containsRawProp(out, "ATTENDEE") {
		t.Fatalf("attendee leaked into copy:\n%s", out)
	}

	out, err = Filter([]byte(icsWithAlarmAttendee), Fields{Title: true, Alarms: true, Attendees: true})
	if err != nil {
		t.Fatal(err)
	}
	if !HasSchedulingProps(out) {
		t.Fatalf("VALARM ATTENDEE must be kept when Attendees is on:\n%s", out)
	}
}

func propsNamed(cal *ical.Calendar, name string) []ical.Prop {
	var out []ical.Prop
	walkComponents(cal.Component, func(comp *ical.Component) {
		out = append(out, comp.Props.Values(name)...)
	})
	return out
}

func TestAttendeesModeSetsScheduleAgentNone(t *testing.T) {
	t.Run("fixture", func(t *testing.T) {
		out, err := Filter(
			readTestdata(t, "event_with_attendees.ics"),
			Fields{Title: true, Date: true, Recurrence: true, Attendees: true},
		)
		if err != nil {
			t.Fatal(err)
		}
		cal := testCalendar(t, out)
		attendees := propsNamed(cal, ical.PropAttendee)
		if len(attendees) != 3 {
			t.Fatalf("ATTENDEE count = %d, want 3:\n%s", len(attendees), out)
		}
		organizers := propsNamed(cal, ical.PropOrganizer)
		if len(organizers) != 1 {
			t.Fatalf("ORGANIZER count = %d, want 1:\n%s", len(organizers), out)
		}
		for _, prop := range append(append([]ical.Prop{}, attendees...), organizers...) {
			if got := prop.Params.Values("SCHEDULE-AGENT"); len(got) != 1 || got[0] != "NONE" {
				t.Fatalf("%s SCHEDULE-AGENT = %v, want exactly [NONE]:\n%s", prop.Name, got, out)
			}
		}
	})

	t.Run("source value is replaced, not duplicated", func(t *testing.T) {
		in := `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:schedule-agent@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261104T120000Z
SUMMARY:Standup
ATTENDEE;SCHEDULE-AGENT=CLIENT;PARTSTAT=ACCEPTED:mailto:ann@example.com
ORGANIZER;SCHEDULE-AGENT=CLIENT:mailto:boss@example.com
CONTACT:Jim
END:VEVENT
END:VCALENDAR
`
		out, err := Filter([]byte(in), Fields{Title: true, Attendees: true})
		if err != nil {
			t.Fatal(err)
		}
		cal := testCalendar(t, out)
		for _, name := range []string{ical.PropAttendee, ical.PropOrganizer} {
			props := propsNamed(cal, name)
			if len(props) != 1 {
				t.Fatalf("%s count = %d, want 1:\n%s", name, len(props), out)
			}
			if got := props[0].Params.Values("SCHEDULE-AGENT"); len(got) != 1 || got[0] != "NONE" {
				t.Fatalf("%s SCHEDULE-AGENT = %v, want exactly [NONE]:\n%s", name, got, out)
			}
		}
		contacts := propsNamed(cal, ical.PropContact)
		if len(contacts) != 1 {
			t.Fatalf("CONTACT count = %d, want 1:\n%s", len(contacts), out)
		}
		if got := contacts[0].Params.Values("SCHEDULE-AGENT"); len(got) != 0 {
			t.Fatalf("CONTACT must not get SCHEDULE-AGENT, got %v:\n%s", got, out)
		}
	})
}

const icsWithAlarmExtras = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:alarm-extras@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261104T120000Z
SUMMARY:Email reminder
BEGIN:VALARM
ACTION:EMAIL
TRIGGER:-PT30M
DURATION:PT5M
REPEAT:2
DESCRIPTION:Reminder body
SUMMARY:Reminder
ATTACH:https://example.com/invite.ics
X-RANDOM:junk
ATTENDEE:mailto:ann@example.com
END:VALARM
END:VEVENT
END:VCALENDAR
`

func TestFilterDropsUnknownAlarmProps(t *testing.T) {
	out, err := Filter([]byte(icsWithAlarmExtras), Fields{Title: true, Alarms: true})
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ToUpper(string(out))
	if !strings.Contains(body, "BEGIN:VALARM") {
		t.Fatalf("VALARM потерян:\n%s", out)
	}
	for _, kept := range []string{
		"ACTION:EMAIL", "TRIGGER:-PT30M", "DURATION:PT5M", "REPEAT:2",
		"DESCRIPTION:REMINDER BODY", "SUMMARY:REMINDER",
	} {
		if !strings.Contains(body, kept) {
			t.Errorf("%s must survive inside VALARM:\n%s", kept, out)
		}
	}
	for _, banned := range []string{"ATTACH", "X-RANDOM", "ATTENDEE"} {
		if containsRawProp(out, banned) {
			t.Errorf("%s must be dropped from VALARM:\n%s", banned, out)
		}
	}

	// The SCHEDULE-AGENT pin still applies to an attendee kept inside a VALARM.
	out, err = Filter([]byte(icsWithAlarmExtras), Fields{Title: true, Alarms: true, Attendees: true})
	if err != nil {
		t.Fatal(err)
	}
	alarms := componentsNamed(testCalendar(t, out), ical.CompAlarm)
	if len(alarms) != 1 {
		t.Fatalf("VALARM count = %d, want 1:\n%s", len(alarms), out)
	}
	attendees := propsNamed(testCalendar(t, out), ical.PropAttendee)
	if len(attendees) != 1 {
		t.Fatalf("VALARM ATTENDEE count = %d, want 1:\n%s", len(attendees), out)
	}
	if got := attendees[0].Params.Values("SCHEDULE-AGENT"); len(got) != 1 || got[0] != "NONE" {
		t.Fatalf("VALARM ATTENDEE SCHEDULE-AGENT = %v, want exactly [NONE]:\n%s", got, out)
	}
}

func TestFilterRejectsMalformedInput(t *testing.T) {
	if _, err := Filter([]byte("not an icalendar"), Fields{}); err == nil {
		t.Fatal("expected error for non-iCalendar input")
	}
	// go-ical panics (index out of range) on a content line whose parameter list
	// ends without a colon; Filter must turn that into an error, not a crash.
	panicInput := `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:broken-param@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261102T090000Z
X-BROKEN;P=a
END:VEVENT
END:VCALENDAR
`
	if _, err := Filter([]byte(panicInput), Fields{}); err == nil {
		t.Fatal("expected error for malformed content line")
	}
}

func TestFilterRejectsObjectWithoutEvents(t *testing.T) {
	cases := map[string]string{
		"VTODO only": `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VTODO
UID:todo@example.com
DTSTAMP:20261101T080000Z
SUMMARY:Buy milk
END:VTODO
END:VCALENDAR
`,
		"VFREEBUSY only": `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VFREEBUSY
UID:fb@example.com
DTSTAMP:20261101T080000Z
END:VFREEBUSY
END:VCALENDAR
`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Filter([]byte(in), Fields{Title: true, Date: true, Recurrence: true}); err == nil {
				t.Fatal("expected error for an object without VEVENT")
			}
		})
	}
}

func TestStampAddsMarkersAfterFilter(t *testing.T) {
	filtered, err := Filter(readTestdata(t, "event_with_attendees.ics"), Fields{Title: true, Date: true, Recurrence: true})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := Stamp(filtered, "r-family", "attendees-master@example.com")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(stamped), "\r\n"), "\r\n")
	if len(lines) < 3 {
		t.Fatalf("stamped output has too few lines:\n%s", stamped)
	}
	if lines[0] != "BEGIN:VCALENDAR" {
		t.Fatalf("first line = %q, want BEGIN:VCALENDAR", lines[0])
	}
	if lines[1] != "X-CALMIRROR:r-family" {
		t.Fatalf("line after BEGIN:VCALENDAR = %q, want X-CALMIRROR:r-family", lines[1])
	}
	if lines[2] != "X-CALMIRROR-SOURCE-UID:attendees-master@example.com" {
		t.Fatalf("third line = %q, want X-CALMIRROR-SOURCE-UID", lines[2])
	}
	body := string(stamped)
	if got := strings.Count(body, "X-CALMIRROR:"); got != 1 {
		t.Fatalf("X-CALMIRROR count = %d, want 1:\n%s", got, stamped)
	}
	if got := strings.Count(body, "X-CALMIRROR-SOURCE-UID:"); got != 1 {
		t.Fatalf("X-CALMIRROR-SOURCE-UID count = %d, want 1:\n%s", got, stamped)
	}
	if !strings.HasSuffix(body, "\r\n") {
		t.Fatalf("stamped calendar must end with CRLF:\n%q", body)
	}
	if events := eventsOf(testCalendar(t, stamped)); len(events) != 2 {
		t.Fatalf("stamping changed VEVENT count to %d", len(events))
	}
	again, err := Stamp(stamped, "r-family", "attendees-master@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, stamped) {
		t.Fatalf("Stamp is not idempotent:\nfirst:\n%s\nsecond:\n%s", stamped, again)
	}
}

func TestStampReplacesSourceMarkers(t *testing.T) {
	in := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//icskit//test//EN\r\n" +
		"x-calmirror:old-rule\r\n" +
		"X-CALMIRROR;X-NOTE=1:old-rule-with-param\r\n" +
		"X-CALMIRROR-SOURCE-UID:old-\r\n" +
		" uid-tail@example.com\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:evt@example.com\r\n" +
		"DTSTAMP:20261101T080000Z\r\n" +
		"DTSTART:20261102T090000Z\r\n" +
		"X-CALMIRROR:spoof-in-event\r\n" +
		"SUMMARY:Vendor sync\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	stamped, err := Stamp([]byte(in), "r-new", "new-uid@example.com")
	if err != nil {
		t.Fatal(err)
	}
	body := string(stamped)
	for _, gone := range []string{"old-rule", "old-rule-with-param", "old-", "uid-tail@example.com", "spoof-in-event"} {
		if strings.Contains(body, gone) {
			t.Errorf("source marker %q survived:\n%s", gone, stamped)
		}
	}
	if got := strings.Count(body, "X-CALMIRROR:"); got != 1 {
		t.Fatalf("X-CALMIRROR count = %d, want 1:\n%s", got, stamped)
	}
	if got := strings.Count(body, "X-CALMIRROR-SOURCE-UID:"); got != 1 {
		t.Fatalf("X-CALMIRROR-SOURCE-UID count = %d, want 1:\n%s", got, stamped)
	}
	if !strings.Contains(body, "X-CALMIRROR:r-new\r\n") {
		t.Fatalf("new rule marker lost:\n%s", stamped)
	}
	if !strings.Contains(body, "X-CALMIRROR-SOURCE-UID:new-uid@example.com\r\n") {
		t.Fatalf("new source-uid marker lost:\n%s", stamped)
	}
	testCalendar(t, stamped)
}

func TestStampFoldsLongMarkerValues(t *testing.T) {
	uid := strings.Repeat("a", 90) + "@example.com"
	filtered, err := Filter(readTestdata(t, "event_with_timezone.ics"), Fields{Title: true, Date: true, Recurrence: true})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := Stamp(filtered, "r-long-value", uid)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(stamped), "\r\n"), "\r\n") {
		if len(line) > 75 {
			t.Fatalf("line longer than 75 octets (%d): %q", len(line), line)
		}
	}
	cal := testCalendar(t, stamped)
	prop := cal.Props.Get("X-CALMIRROR-SOURCE-UID")
	if prop == nil {
		t.Fatalf("folded marker missing:\n%s", stamped)
	}
	if prop.Value != uid {
		t.Fatalf("folded marker value = %q, want %q", prop.Value, uid)
	}
}

func TestStampRejectsInvalidValues(t *testing.T) {
	valid := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//icskit//test//EN\r\nBEGIN:VEVENT\r\nUID:x@example.com\r\nDTSTAMP:20261101T080000Z\r\nDTSTART:20261102T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	cases := []struct {
		name      string
		data      []byte
		ruleID    string
		sourceUID string
	}{
		{"empty rule id", valid, "", "x@example.com"},
		{"newline in rule id", valid, "r\n1", "x@example.com"},
		{"newline in source uid", valid, "r-1", "x\r\n@example.com"},
		{"not a calendar", []byte("hello"), "r-1", "x@example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Stamp(tc.data, tc.ruleID, tc.sourceUID); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

const icsWithAttendeeLookingText = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//icskit//test//EN
BEGIN:VEVENT
UID:text@example.com
DTSTAMP:20261101T080000Z
DTSTART:20261102T090000Z
SUMMARY:ATTENDEE list for ORGANIZER
DESCRIPTION:ATTENDEE;CN=Ann:mailto:ann@example.com and ORGANIZER:mailto:boss@example.com
END:VEVENT
END:VCALENDAR
`

func TestHasSchedulingProps(t *testing.T) {
	t.Run("true for real attendee props", func(t *testing.T) {
		if !HasSchedulingProps(readTestdata(t, "event_with_attendees.ics")) {
			t.Fatal("fixture with ATTENDEE/ORGANIZER not detected")
		}
	})
	t.Run("false after filter", func(t *testing.T) {
		out, err := Filter(readTestdata(t, "event_with_attendees.ics"), Fields{Title: true, Date: true, Recurrence: true})
		if err != nil {
			t.Fatal(err)
		}
		if HasSchedulingProps(out) {
			t.Fatalf("filtered copy still reports scheduling props:\n%s", out)
		}
	})
	t.Run("no substring search", func(t *testing.T) {
		if HasSchedulingProps([]byte(icsWithAttendeeLookingText)) {
			t.Fatal("ATTENDEE/ORGANIZER inside SUMMARY/DESCRIPTION must not count")
		}
	})
	t.Run("malformed input is false", func(t *testing.T) {
		if HasSchedulingProps([]byte("not an icalendar")) {
			t.Fatal("malformed input must report false")
		}
	})
}
