package icskit

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Marker property names written into every mirrored copy. They are informational:
// adoption of existing copies relies on the deterministic object name, not on
// these properties (spec §9.5), so they are safe to replace on each write.
const (
	markerRuleID    = "X-CALMIRROR"
	markerSourceUID = "X-CALMIRROR-SOURCE-UID"

	// contentLineLimit is the RFC 5545 limit for one folded physical line.
	contentLineLimit = 75
)

// Stamp writes the calmirror markers right after BEGIN:VCALENDAR and removes any
// properties with the same names that came from the source, wherever they are:
// a source calendar is not trusted to carry our markers. Everything else is left
// byte-for-byte as it was, so the markers keep their place for humans reading the
// copy.
func Stamp(data []byte, ruleID, sourceUID string) ([]byte, error) {
	if err := checkMarkerValue("ruleID", ruleID); err != nil {
		return nil, err
	}
	if err := checkMarkerValue("sourceUID", sourceUID); err != nil {
		return nil, err
	}

	lines := splitPhysicalLines(data)
	out := make([]string, 0, len(lines)+2)
	stamped := false
	dropping := false
	for _, line := range lines {
		if isContinuationLine(line) {
			if !dropping {
				out = append(out, line)
			}
			continue
		}

		switch name := contentLineName(line); name {
		case markerRuleID, markerSourceUID:
			dropping = true
			continue
		default:
			dropping = false
			out = append(out, line)
			if !stamped && name == "BEGIN" && isCalendarBegin(line) {
				out = append(out, foldContentLine(markerRuleID+":"+ruleID)...)
				out = append(out, foldContentLine(markerSourceUID+":"+sourceUID)...)
				stamped = true
			}
		}
	}
	if !stamped {
		return nil, fmt.Errorf("stamp ics: no BEGIN:VCALENDAR found")
	}

	return []byte(strings.Join(out, "\r\n") + "\r\n"), nil
}

func checkMarkerValue(field, value string) error {
	if value == "" {
		return fmt.Errorf("stamp ics: %s must not be empty", field)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("stamp ics: %s must not contain control characters", field)
	}
	return nil
}

// splitPhysicalLines normalizes line endings and returns the physical lines of
// the calendar without their terminators. Anything after the final newline is
// kept with the line it belongs to; a trailing newline itself is not a line.
func splitPhysicalLines(data []byte) []string {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// isContinuationLine reports whether the line unfolds from the previous one.
func isContinuationLine(line string) bool {
	return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
}

// contentLineName returns the uppercased property name of a content line,
// ignoring parameters.
func contentLineName(line string) string {
	if i := strings.IndexAny(line, ";:"); i >= 0 {
		return strings.ToUpper(line[:i])
	}
	return strings.ToUpper(line)
}

func isCalendarBegin(line string) bool {
	i := strings.IndexByte(line, ':')
	if i < 0 {
		return false
	}
	return strings.EqualFold(line[i+1:], "VCALENDAR")
}

// foldContentLine splits a content line into RFC 5545 physical lines of at most
// 75 octets. Continuation lines begin with one space, which the reader strips
// together with the leading whitespace of the folded value; the fold point is
// therefore never placed right before whitespace of the value itself, or the
// reader would eat it.
func foldContentLine(line string) []string {
	if len(line) <= contentLineLimit {
		return []string{line}
	}

	var out []string
	rest := line
	for {
		prefix := ""
		limit := contentLineLimit
		if len(out) > 0 {
			prefix = " "
			limit--
		}

		n := 0
		for n < len(rest) {
			_, size := utf8.DecodeRuneInString(rest[n:])
			if n+size > limit {
				break
			}
			n += size
		}
		if n == 0 {
			_, size := utf8.DecodeRuneInString(rest)
			n = size
		}
		// Never fold right before whitespace: the next line would begin with it
		// and the reader would strip it as fold whitespace.
		for n < len(rest) && (rest[n] == ' ' || rest[n] == '\t') {
			n++
		}

		out = append(out, prefix+rest[:n])
		rest = rest[n:]
		if rest == "" {
			return out
		}
	}
}
