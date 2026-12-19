package caldavkit

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// maxErrorBodyBytes bounds how much of an error response is read to recover a
// DAV precondition. A precondition body is a handful of elements; anything
// bigger is an error page, not a DAV answer.
const maxErrorBodyBytes = 64 << 10

// StatusError is a non-2xx CalDAV answer.
//
// Code is the HTTP status. Precondition and DAVHref are filled from a DAV:error
// body when the server sent one (RFC 4918 §16, RFC 4791 preconditions): a 403
// no-uid-conflict names the resource whose UID collides in DAVHref, a scheduling
// precondition names no href at all.
//
// Error() deliberately reports only the status and what the server itself said.
// It never carries the request URL, headers or body, so a password or token
// cannot reach a log line through it.
type StatusError struct {
	Code         int
	DAVHref      string
	Precondition string
}

func (e *StatusError) Error() string {
	if e == nil {
		return "HTTP status error"
	}
	message := "HTTP " + strconv.Itoa(e.Code)
	if text := http.StatusText(e.Code); text != "" {
		message += " " + text
	}
	switch {
	case e.Precondition != "" && e.DAVHref != "":
		message += ": " + e.Precondition + " at " + e.DAVHref
	case e.Precondition != "":
		message += ": " + e.Precondition
	case e.DAVHref != "":
		message += ": " + e.DAVHref
	}
	return message
}

// IsRediscovery reports whether err means the client's cached view of the
// server may be stale: the credentials were rejected (401), access was refused
// (403) or the collection is gone (404). The caller should run Discover again
// and retry once.
//
// A 403 that carries a DAV precondition is usually an object-level refusal
// (no-uid-conflict and friends), not a moved shard: inspect StatusError's
// Precondition when the difference matters.
func IsRediscovery(err error) bool {
	var status *StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	default:
		return false
	}
}

// IncompleteListingError reports a 207 Multi-Status answer that could not be
// read in full: the XML broke mid-way or the server reported a per-resource
// failure status.
//
// The caller must treat the listing as unknown, never as a shorter one: an
// incomplete target listing looks exactly like "all copies disappeared".
type IncompleteListingError struct {
	// Href is the collection the PROPFIND asked about.
	Href string
	// Count is how many <response> entries were read before the listing broke.
	Count int
	// Err is the underlying parse or status problem, nil when absent.
	Err error
}

func (e *IncompleteListingError) Error() string {
	if e == nil {
		return "incomplete listing"
	}
	message := fmt.Sprintf("incomplete listing of %s (read %d responses)", e.Href, e.Count)
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

// Unwrap exposes the parse or status error, so errors.Is/As reach it.
func (e *IncompleteListingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsIncomplete reports whether err is an incomplete listing (see
// IncompleteListingError). The engine uses it to end a run without writing,
// instead of treating the listing as empty.
func IsIncomplete(err error) bool {
	var incomplete *IncompleteListingError
	return errors.As(err, &incomplete)
}

// statusError turns a non-2xx response into a *StatusError, filling the DAV
// precondition when the body carries one. The body is read only for the codes
// that can carry a DAV:error; it is bounded and never echoed.
func statusError(resp *http.Response) *StatusError {
	status := &StatusError{Code: resp.StatusCode}
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusConflict:
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if err == nil {
			status.Precondition, status.DAVHref = parseDAVError(body)
		}
	}
	return status
}

// parseDAVError extracts the precondition and its href from a DAV:error body:
//
//	<d:error xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
//	  <c:no-uid-conflict><d:href>/cal/x.ics</d:href></c:no-uid-conflict>
//	</d:error>
//
// The precondition token is the local name of the first element inside <error>;
// the namespace prefix differs between servers and names no part of the token.
// The first href anywhere inside the error element is the conflicting resource.
// A body that is not XML yields empty values: an HTML error page is no
// precondition.
func parseDAVError(body []byte) (precondition, href string) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	errorDepth := -1
	for {
		token, err := decoder.Token()
		if err != nil {
			return precondition, href
		}
		switch element := token.(type) {
		case xml.StartElement:
			depth++
			if errorDepth < 0 {
				if element.Name.Local == "error" {
					errorDepth = depth
				}
				continue
			}
			if element.Name.Local == "href" {
				if href == "" {
					var value string
					if err := decoder.DecodeElement(&value, &element); err == nil {
						href = strings.TrimSpace(value)
					}
					// DecodeElement consumed the matching end element.
					depth--
				}
				continue
			}
			if precondition == "" {
				precondition = element.Name.Local
			}
		case xml.EndElement:
			if depth == errorDepth {
				return precondition, href
			}
			depth--
		}
	}
}
