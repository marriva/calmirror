package timezone

import (
	"strings"
	"time"
)

const MaxLen = 64

// Parse validates an IANA timezone name and returns the location.
func Parse(name string) (*time.Location, bool) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > MaxLen {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	return loc, true
}
