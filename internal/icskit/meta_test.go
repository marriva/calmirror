package icskit

import (
	"strings"
	"testing"
)

// testICS builds an iCalendar object from content lines with CRLF terminators,
// the way a CalDAV server sends it.
func testICS(lines ...string) []byte {
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

func TestSourceUIDSharedAcrossEvents(t *testing.T) {
	t.Run("master and override share the UID", func(t *testing.T) {
		uid, err := SourceUID(readTestdata(t, "event_with_attendees.ics"))
		if err != nil {
			t.Fatalf("SourceUID: %v", err)
		}
		if want := "attendees-master@example.com"; uid != want {
			t.Fatalf("UID = %q, want %q", uid, want)
		}
	})

	t.Run("components disagreeing on UID are an error", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:first@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"END:VEVENT",
			"BEGIN:VEVENT",
			"UID:second@example.com",
			"DTSTAMP:20261101T080500Z",
			"RECURRENCE-ID:20261109T090000Z",
			"DTSTART:20261109T110000Z",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		if uid, err := SourceUID(data); err == nil {
			t.Fatalf("ожидалась ошибка расхождения UID, получено %q", uid)
		}
	})

	t.Run("object without VEVENT is an error", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"END:VCALENDAR",
		)
		if _, err := SourceUID(data); err == nil {
			t.Fatal("ожидалась ошибка: в объекте нет VEVENT")
		}
	})

	t.Run("VEVENT without UID is an error", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		if _, err := SourceUID(data); err == nil {
			t.Fatal("ожидалась ошибка: у VEVENT нет UID")
		}
	})

	t.Run("unparseable body is an error", func(t *testing.T) {
		if _, err := SourceUID([]byte("not an ical object")); err == nil {
			t.Fatal("ожидалась ошибка разбора")
		}
	})
}

func TestIsCancelledOnlyByMasterStatus(t *testing.T) {
	t.Run("master STATUS:CANCELLED cancels the object", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"DTEND:20261102T100000Z",
			"STATUS:CANCELLED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if !cancelled {
			t.Fatal("мастер с STATUS:CANCELLED должен считаться отменой")
		}
	})

	t.Run("cancelled status is case-insensitive", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"status:cancelled",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if !cancelled {
			t.Fatal("STATUS в нижнем регистре должен считаться отменой")
		}
	})

	t.Run("cancelled override with active master is not a cancellation", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"DTEND:20261102T100000Z",
			"STATUS:CONFIRMED",
			"RRULE:FREQ=WEEKLY",
			"END:VEVENT",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080500Z",
			"RECURRENCE-ID:20261109T090000Z",
			"DTSTART:20261109T110000Z",
			"DTEND:20261109T120000Z",
			"STATUS:CANCELLED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if cancelled {
			t.Fatal("отменённый override при активном мастере — не отмена объекта")
		}
	})

	t.Run("cancelled master wins over an active override", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"STATUS:CANCELLED",
			"RRULE:FREQ=WEEKLY",
			"END:VEVENT",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080500Z",
			"RECURRENCE-ID:20261109T090000Z",
			"DTSTART:20261109T110000Z",
			"STATUS:CONFIRMED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if !cancelled {
			t.Fatal("отмена определяется по мастеру, даже если override активен")
		}
	})

	t.Run("STATUS:CANCELLED inside DESCRIPTION is not a cancellation", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"DTEND:20261102T100000Z",
			"STATUS:CONFIRMED",
			"DESCRIPTION:Статус в тексте: STATUS:CANCELLED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if cancelled {
			t.Fatal("подстрока STATUS:CANCELLED в DESCRIPTION не является отменой")
		}
	})

	t.Run("METHOD:CANCEL cancels the object", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"METHOD:CANCEL",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"STATUS:CONFIRMED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if !cancelled {
			t.Fatal("METHOD:CANCEL должен считаться отменой объекта")
		}
	})

	t.Run("METHOD:REQUEST is not a cancellation", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"METHOD:REQUEST",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"STATUS:CONFIRMED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if cancelled {
			t.Fatal("METHOD:REQUEST не является отменой")
		}
	})

	t.Run("override without master cannot cancel the object", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"RECURRENCE-ID:20261109T090000Z",
			"DTSTART:20261109T110000Z",
			"STATUS:CANCELLED",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		cancelled, err := IsCancelled(data)
		if err != nil {
			t.Fatalf("IsCancelled: %v", err)
		}
		if cancelled {
			t.Fatal("отмена без мастера не должна удалять объект")
		}
	})

	t.Run("unparseable body is an error", func(t *testing.T) {
		if _, err := IsCancelled([]byte("not an ical object")); err == nil {
			t.Fatal("ожидалась ошибка разбора")
		}
	})
}

// tokenTestICS builds a weekly series with one moved occurrence. The master is
// fixed; only the override start/summary and any extra master lines vary.
func tokenTestICS(overrideStart, overrideSummary string, masterExtra ...string) []byte {
	master := []string{
		"BEGIN:VEVENT",
		"UID:series@example.com",
		"DTSTAMP:20261101T080000Z",
		"DTSTART:20261102T090000Z",
		"DTEND:20261102T100000Z",
		"SUMMARY:Planning",
		"RRULE:FREQ=WEEKLY",
	}
	master = append(master, masterExtra...)
	master = append(master,
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:series@example.com",
		"DTSTAMP:20261101T080500Z",
		"RECURRENCE-ID:20261109T090000Z",
		"DTSTART:"+overrideStart,
		"DTEND:20261109T120000Z",
		"SUMMARY:"+overrideSummary,
		"END:VEVENT",
	)
	lines := append([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//calmirror//test//EN",
	}, master...)
	lines = append(lines, "END:VCALENDAR")
	return testICS(lines...)
}

// tokenOf is a test helper that fails the test instead of returning the error.
func tokenOf(t *testing.T, etag string, data []byte) string {
	t.Helper()
	token, err := SourceToken(etag, data)
	if err != nil {
		t.Fatalf("SourceToken: %v", err)
	}
	if token == "" {
		t.Fatal("SourceToken вернул пустой токен")
	}
	return token
}

func TestSourceTokenChangesOnOccurrenceMove(t *testing.T) {
	const etag = `"etag-1"`

	t.Run("token is etag, UID and fingerprint joined by unit separator", func(t *testing.T) {
		token := tokenOf(t, etag, tokenTestICS("20261109T110000Z", "Planning moved"))
		prefix := etag + "\x1e" + "series@example.com" + "\x1e"
		if !strings.HasPrefix(token, prefix) {
			t.Fatalf("токен = %q, want префикс %q", token, prefix)
		}
		if len(token) == len(prefix) {
			t.Fatal("в токене нет fingerprint")
		}
	})

	t.Run("same object gives the same token", func(t *testing.T) {
		data := tokenTestICS("20261109T110000Z", "Planning moved")
		if first, second := tokenOf(t, etag, data), tokenOf(t, etag, data); first != second {
			t.Fatalf("токен не детерминирован:\n%q\n%q", first, second)
		}
	})

	t.Run("moved occurrence changes the token with the same ETag", func(t *testing.T) {
		before := tokenOf(t, etag, tokenTestICS("20261109T110000Z", "Planning moved"))
		after := tokenOf(t, etag, tokenTestICS("20261109T130000Z", "Planning moved"))
		if before == after {
			t.Fatal("сдвиг override по DTSTART не изменил токен при том же ETag")
		}
	})

	t.Run("changed override summary changes the token", func(t *testing.T) {
		before := tokenOf(t, etag, tokenTestICS("20261109T110000Z", "Planning moved"))
		after := tokenOf(t, etag, tokenTestICS("20261109T110000Z", "Planning moved again"))
		if before == after {
			t.Fatal("смена SUMMARY у override не изменила токен")
		}
	})

	t.Run("ETag change alone changes the token", func(t *testing.T) {
		data := tokenTestICS("20261109T110000Z", "Planning moved")
		if first, second := tokenOf(t, `"etag-1"`, data), tokenOf(t, `"etag-2"`, data); first == second {
			t.Fatal("смена ETag не изменила токен")
		}
	})

	t.Run("added EXDATE changes the token", func(t *testing.T) {
		base := tokenTestICS("20261109T110000Z", "Planning moved")
		withExdate := tokenTestICS("20261109T110000Z", "Planning moved", "EXDATE:20261116T090000Z")
		if first, second := tokenOf(t, etag, base), tokenOf(t, etag, withExdate); first == second {
			t.Fatal("добавление EXDATE не изменило токен")
		}
	})

	t.Run("component order does not change the token", func(t *testing.T) {
		base := tokenTestICS("20261109T110000Z", "Planning moved")
		// The same two VEVENTs with the override first: the fingerprint is sorted,
		// so the source order must not matter.
		reordered := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080500Z",
			"RECURRENCE-ID:20261109T090000Z",
			"DTSTART:20261109T110000Z",
			"DTEND:20261109T120000Z",
			"SUMMARY:Planning moved",
			"END:VEVENT",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20261101T080000Z",
			"DTSTART:20261102T090000Z",
			"DTEND:20261102T100000Z",
			"SUMMARY:Planning",
			"RRULE:FREQ=WEEKLY",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		if first, second := tokenOf(t, etag, base), tokenOf(t, etag, reordered); first != second {
			t.Fatal("порядок VEVENT изменил токен")
		}
	})

	t.Run("object without VEVENT is an error", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"END:VCALENDAR",
		)
		if _, err := SourceToken(etag, data); err == nil {
			t.Fatal("ожидалась ошибка: в объекте нет VEVENT")
		}
	})
}
