package icskit

import (
	"testing"
	"time"
)

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

// eventICS builds a one-VEVENT calendar object. Extra lines are inserted after
// the fixed UID/DTSTAMP pair.
func eventICS(extra ...string) []byte {
	lines := []string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//calmirror//test//EN",
		"BEGIN:VEVENT",
		"UID:series@example.com",
		"DTSTAMP:20250101T000000Z",
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return testICS(lines...)
}

func TestTouchesOnOrAfterKeepsOngoingSeries(t *testing.T) {
	loc := mustLoadLocation(t, "Europe/Moscow")
	from := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)

	t.Run("ongoing series started before from touches", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20250101T100000Z",
			"DTEND:20250101T110000Z",
			"RRULE:FREQ=WEEKLY",
			"SUMMARY:Standup",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("серия без UNTIL, начавшаяся 2025-01-01, продолжается после 2026-11-13")
		}
	})

	t.Run("series ended before from does not touch", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20250101T100000Z",
			"DTEND:20250101T110000Z",
			"RRULE:FREQ=WEEKLY;UNTIL=20250601T100000Z",
			"SUMMARY:Standup",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if touches {
			t.Fatal("серия, закончившаяся 2025-06-01, не касается окна с 2026-11-13")
		}
	})

	t.Run("counted series that ended before from does not touch", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20250101T100000Z",
			"DTEND:20250101T110000Z",
			"RRULE:FREQ=WEEKLY;COUNT=4",
			"SUMMARY:Standup",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if touches {
			t.Fatal("серия из четырёх вхождений января 2025 не касается окна с 2026-11-13")
		}
	})

	t.Run("override moved into the window keeps the series", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20250101T000000Z",
			"DTSTART:20250101T100000Z",
			"DTEND:20250101T110000Z",
			"RRULE:FREQ=WEEKLY;COUNT=2",
			"SUMMARY:Standup",
			"END:VEVENT",
			"BEGIN:VEVENT",
			"UID:series@example.com",
			"DTSTAMP:20250101T000000Z",
			"RECURRENCE-ID:20250108T100000Z",
			"DTSTART:20261201T100000Z",
			"DTEND:20261201T110000Z",
			"SUMMARY:Standup moved",
			"END:VEVENT",
			"END:VCALENDAR",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("override, перенесённый на 2026-12-01, должен касаться окна")
		}
	})

	t.Run("recurring occurrence crossing the boundary touches", func(t *testing.T) {
		// The November occurrence starts 2026-11-12T12:00Z, before the window
		// opens at 21:00Z, but runs 48 hours and so overlaps it.
		data := eventICS(
			"DTSTART:20261112T120000Z",
			"DURATION:PT48H",
			"RRULE:FREQ=MONTHLY",
			"SUMMARY:Long offsite",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("вхождение, начавшееся до окна и длящееся 48 часов, должно касаться окна")
		}
	})

	t.Run("all occurrences excluded by EXDATE do not touch", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20261101T100000Z",
			"DTEND:20261101T110000Z",
			"RRULE:FREQ=DAILY;COUNT=3",
			"EXDATE:20261101T100000Z,20261102T100000Z,20261103T100000Z",
			"SUMMARY:Standup",
		)
		fromDay := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		touches, err := TouchesOnOrAfter(data, fromDay, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if touches {
			t.Fatal("все вхождения исключены EXDATE (multi-value, стиль Яндекса)")
		}
	})

	t.Run("unknown TZID fails open", func(t *testing.T) {
		data := eventICS(
			"DTSTART;TZID=Unknown/Zone:20261101T100000",
			"DTEND;TZID=Unknown/Zone:20261101T110000",
			"SUMMARY:Bad zone",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter не должен возвращать ошибку: %v", err)
		}
		if !touches {
			t.Fatal("неизвестный TZID — fail-open, ожидалось true")
		}
	})

	t.Run("unparseable body fails open", func(t *testing.T) {
		touches, err := TouchesOnOrAfter([]byte("not an ical object"), from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter не должен возвращать ошибку: %v", err)
		}
		if !touches {
			t.Fatal("ошибка разбора — fail-open, ожидалось true")
		}
	})

	t.Run("object without VEVENT fails open", func(t *testing.T) {
		data := testICS(
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//calmirror//test//EN",
			"END:VCALENDAR",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("объект без VEVENT — fail-open, ожидалось true")
		}
	})

	t.Run("zero from copies everything", func(t *testing.T) {
		data := eventICS(
			"DTSTART:19950101T100000Z",
			"SUMMARY:Ancient",
		)
		touches, err := TouchesOnOrAfter(data, time.Time{}, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("нулевая граница означает «копировать всё»")
		}
	})

	t.Run("single event before from does not touch", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20261001T100000Z",
			"DTEND:20261001T110000Z",
			"SUMMARY:Past",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if touches {
			t.Fatal("разовое событие 2026-10-01 не касается окна с 2026-11-13")
		}
	})

	t.Run("single event after from touches", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20270101T100000Z",
			"DTEND:20270101T110000Z",
			"SUMMARY:Future",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("разовое событие 2027-01-01 касается окна с 2026-11-13")
		}
	})

	t.Run("series beyond the ten-year horizon does not touch", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20410101T100000Z",
			"DTEND:20410101T110000Z",
			"RRULE:FREQ=WEEKLY",
			"SUMMARY:Far future",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if touches {
			t.Fatal("горизонт разворота — 10 лет, серия 2041 года вне окна")
		}
	})

	t.Run("RDATE without RRULE fails open", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20250101T100000Z",
			"DTEND:20250101T110000Z",
			"RDATE:20261201T100000Z",
			"SUMMARY:Rdate only",
		)
		touches, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("RDATE без RRULE не разворачивается go-ical — fail-open, ожидалось true")
		}
	})

	t.Run("from is a calendar date in the caller location", func(t *testing.T) {
		// 22:00Z on 2026-11-12 is 01:00 MSK on 2026-11-13: it is inside the
		// window when the caller's zone is Moscow and outside it in UTC.
		data := eventICS(
			"DTSTART:20261112T220000Z",
			"DTEND:20261112T223000Z",
			"SUMMARY:Boundary",
		)
		msk, err := TouchesOnOrAfter(data, from, loc)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter (MSK): %v", err)
		}
		utc, err := TouchesOnOrAfter(data, from, time.UTC)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter (UTC): %v", err)
		}
		if !msk {
			t.Fatal("в зоне Europe/Moscow событие 2026-11-12T22:00Z попадает в окно (01:00 13 ноября)")
		}
		if utc {
			t.Fatal("в UTC событие 2026-11-12T22:00Z заканчивается до 2026-11-13")
		}
	})

	t.Run("nil location falls back to UTC", func(t *testing.T) {
		data := eventICS(
			"DTSTART:20270101T100000Z",
			"DTEND:20270101T110000Z",
			"SUMMARY:Future",
		)
		touches, err := TouchesOnOrAfter(data, from, nil)
		if err != nil {
			t.Fatalf("TouchesOnOrAfter: %v", err)
		}
		if !touches {
			t.Fatal("nil location не должен ломать разворот окна")
		}
	})
}
