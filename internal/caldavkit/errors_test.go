package caldavkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain removes the production backoff for the whole package: no test here
// may spend seconds waiting for a retry. Tests that care about the ladder
// install their own retrySleep through stubRetrySleep.
func TestMain(m *testing.M) {
	retrySleep = func(context.Context, time.Duration) error { return nil }
	os.Exit(m.Run())
}

// stubRetrySleep replaces the wait between attempts for one test and restores
// the previous hook afterwards.
func stubRetrySleep(t *testing.T, sleep func(context.Context, time.Duration) error) {
	t.Helper()
	previous := retrySleep
	retrySleep = sleep
	t.Cleanup(func() { retrySleep = previous })
}

// davForbidden serves an XML DAV error body with HTTP 403.
func davForbidden(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write DAV error body: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRetriesOn504ThenSucceeds(t *testing.T) {
	var (
		requests atomic.Int64
		pauses   []time.Duration
	)
	stubRetrySleep(t, func(_ context.Context, pause time.Duration) error {
		pauses = append(pauses, pause)
		return nil
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 2 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("ETag", `"settled"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	etag, err := c.PutObject(t.Context(), "/cal/x.ics", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), Cond{IfNoneMatch: true})
	if err != nil {
		t.Fatalf("PutObject after two 504s = %v, want success on the third attempt", err)
	}
	if etag != `"settled"` {
		t.Errorf("ETag = %q, want %q from the successful attempt", etag, `"settled"`)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("server saw %d requests, want 3 (initial attempt + 2 retries)", got)
	}
	if len(pauses) != 2 {
		t.Fatalf("client paused %d times, want 2 (only the two retries)", len(pauses))
	}
	if pauses[0] < time.Second || pauses[0] > time.Second+time.Second/5 {
		t.Errorf("first pause = %v, want ~1s with up to 20%% jitter", pauses[0])
	}
	if pauses[1] < 4*time.Second || pauses[1] > 4*time.Second+4*time.Second/5 {
		t.Errorf("second pause = %v, want ~4s with up to 20%% jitter", pauses[1])
	}
}

func TestRetriesOn429ThenSucceeds(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("ETag", `"ok"`)
		if _, err := io.WriteString(w, "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"); err != nil {
			t.Errorf("write object body: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	if _, _, err := c.GetObject(t.Context(), "/cal/x.ics"); err != nil {
		t.Fatalf("GetObject after two 429s = %v, want success on the third attempt", err)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("server saw %d requests, want 3 (initial attempt + 2 retries)", got)
	}
}

func TestGivesUpAfterThreeAttempts(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	_, _, err := c.GetObject(t.Context(), "/cal/x.ics")
	if err == nil {
		t.Fatal("GetObject on a permanently unavailable server = nil, want an error")
	}
	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusServiceUnavailable {
		t.Fatalf("error = %v (%T), want a *StatusError with code 503", err, err)
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("server saw %d requests, want exactly 3 attempts total", got)
	}
}

func TestDoesNotRetryNonRetryableStatus(t *testing.T) {
	for _, code := range []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusPreconditionFailed,
		http.StatusUnprocessableEntity,
	} {
		t.Run(fmt.Sprintf("HTTP_%d", code), func(t *testing.T) {
			var requests atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(code)
			}))
			t.Cleanup(srv.Close)
			c := clientFor(t, srv)

			if _, _, err := c.GetObject(t.Context(), "/cal/x.ics"); err == nil {
				t.Fatalf("GetObject on HTTP %d = nil, want an error", code)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("server saw %d requests for HTTP %d, want 1: only 5xx and 429 are retried", got, code)
			}
		})
	}
}

func TestNoUIDConflictParsesDAVError(t *testing.T) {
	const body = `<?xml version="1.0" encoding="utf-8"?>
<d:error xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <c:no-uid-conflict><d:href>/cal/x.ics</d:href></c:no-uid-conflict>
</d:error>`
	srv := davForbidden(t, body)
	c := clientFor(t, srv)

	_, err := c.PutObject(t.Context(), "/cal/x.ics", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), Cond{IfNoneMatch: true})
	if err == nil {
		t.Fatal("PutObject on 403 no-uid-conflict = nil, want an error")
	}
	var status *StatusError
	if !errors.As(err, &status) {
		t.Fatalf("error = %T (%v), want a *StatusError", err, err)
	}
	if status.Code != http.StatusForbidden {
		t.Errorf("StatusError.Code = %d, want %d", status.Code, http.StatusForbidden)
	}
	if status.Precondition != "no-uid-conflict" {
		t.Errorf("Precondition = %q, want %q", status.Precondition, "no-uid-conflict")
	}
	if status.DAVHref != "/cal/x.ics" {
		t.Errorf("DAVHref = %q, want %q", status.DAVHref, "/cal/x.ics")
	}
	if !strings.Contains(err.Error(), "no-uid-conflict") || !strings.Contains(err.Error(), "/cal/x.ics") {
		t.Errorf("error %q does not name the precondition and the conflicting resource", err)
	}
}

func TestParsesOtherDAVPreconditions(t *testing.T) {
	cases := []struct {
		name         string
		element      string
		precondition string
		href         string
	}{
		{
			name:         "unique-scheduling-object-resource",
			element:      `<c:unique-scheduling-object-resource/>`,
			precondition: "unique-scheduling-object-resource",
		},
		{
			name:         "allowed-organizer-scheduling-object-change",
			element:      `<c:allowed-organizer-scheduling-object-change><d:href>/cal/y.ics</d:href></c:allowed-organizer-scheduling-object-change>`,
			precondition: "allowed-organizer-scheduling-object-change",
			href:         "/cal/y.ics",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := davForbidden(t, `<d:error xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`+tc.element+`</d:error>`)
			c := clientFor(t, srv)

			_, err := c.PutObject(t.Context(), "/cal/x.ics", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), Cond{})
			var status *StatusError
			if !errors.As(err, &status) {
				t.Fatalf("error = %v (%T), want a *StatusError", err, err)
			}
			if status.Precondition != tc.precondition {
				t.Errorf("Precondition = %q, want %q", status.Precondition, tc.precondition)
			}
			if status.DAVHref != tc.href {
				t.Errorf("DAVHref = %q, want %q", status.DAVHref, tc.href)
			}
		})
	}
}

func TestIsRediscoveryClassifiesStatusErrors(t *testing.T) {
	cases := []struct {
		code int
		want bool
	}{
		{http.StatusUnauthorized, true},
		{http.StatusForbidden, true},
		{http.StatusNotFound, true},
		{http.StatusBadRequest, false},
		{http.StatusConflict, false},
		{http.StatusPreconditionFailed, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("HTTP_%d", tc.code), func(t *testing.T) {
			// Wrapped, exactly as callers get it from PutObject/ListObjects.
			err := fmt.Errorf("caldavkit: put object: %w", &StatusError{Code: tc.code})
			if got := IsRediscovery(err); got != tc.want {
				t.Errorf("IsRediscovery(HTTP %d) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
	if IsRediscovery(nil) {
		t.Error("IsRediscovery(nil) = true, want false")
	}
	if IsRediscovery(errors.New("boom")) {
		t.Error("IsRediscovery(plain error) = true, want false")
	}
}

func TestStatusErrorNeverLeaksCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	_, _, err := c.GetObject(t.Context(), "/cal/x.ics")
	if err == nil {
		t.Fatal("GetObject on 401 = nil, want an error")
	}
	message := err.Error()
	if strings.Contains(message, testPass) {
		t.Errorf("error leaks the password: %q", message)
	}
	if strings.Contains(message, testUser) {
		t.Errorf("error leaks the username: %q", message)
	}
}

func TestListObjectsErrorMarksIncomplete(t *testing.T) {
	t.Run("truncated body", func(t *testing.T) {
		// The server cuts the multistatus off after two complete responses: a
		// client that silently accepted this would mirror a listing that is
		// missing everything after the cut.
		const truncated = `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/cal/a.ics</d:href>
  <d:propstat>
   <d:prop><d:getetag>"a"</d:getetag></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
 <d:response>
  <d:href>/cal/b.ics</d:href>
  <d:propstat>
   <d:prop><d:getetag>"b"</d:getetag></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requireBasicAuth(t, r)
			writeMultiStatus(t, w, truncated)
		}))
		t.Cleanup(srv.Close)
		c := clientFor(t, srv)

		objects, err := c.ListObjects(t.Context(), "/cal/")
		if err == nil {
			t.Fatalf("ListObjects on a truncated 207 = %d objects, nil; want an error instead of a short listing: %+v", len(objects), objects)
		}
		if !IsIncomplete(err) {
			t.Errorf("IsIncomplete(%v) = false, want true", err)
		}
		if !strings.Contains(err.Error(), "incomplete listing") {
			t.Errorf("error %q does not say the listing is incomplete", err)
		}
		if objects != nil {
			t.Errorf("ListObjects returned %+v next to the error, want no partial result", objects)
		}
	})

	t.Run("failed response status", func(t *testing.T) {
		// A 207 is not automatically a complete answer: a per-resource failure
		// status means the server did not describe that resource. Treating it
		// as "no objects" is how a mirror deletes everything.
		const body = `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
 <d:response>
  <d:href>/cal/</d:href>
  <d:status>HTTP/1.1 403 Forbidden</d:status>
 </d:response>
</d:multistatus>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requireBasicAuth(t, r)
			writeMultiStatus(t, w, body)
		}))
		t.Cleanup(srv.Close)
		c := clientFor(t, srv)

		objects, err := c.ListObjects(t.Context(), "/cal/")
		if err == nil {
			t.Fatalf("ListObjects on a 207 with a failed response = %d objects, nil; want an incomplete-listing error", len(objects))
		}
		if !IsIncomplete(err) {
			t.Errorf("IsIncomplete(%v) = false, want true", err)
		}
	})
}

func TestListObjectsIncompleteOnHTMLBody(t *testing.T) {
	// A reverse proxy or a captive login page answers 207 with HTML. Without a
	// root-element check the XML decoder happily returns zero <response>
	// entries, which reads as "the calendar is empty".
	const body = `<!DOCTYPE html>
<html><body><p>proxy authentication required</p></body></html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		writeMultiStatus(t, w, body)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	objects, err := c.ListObjects(t.Context(), "/cal/")
	if err == nil {
		t.Fatalf("ListObjects on a 207 carrying an HTML proxy page = %d objects, nil; want an incomplete-listing error", len(objects))
	}
	if !IsIncomplete(err) {
		t.Errorf("IsIncomplete(%v) = false, want true", err)
	}
}

func TestListObjectsIncompleteOnWrongRoot(t *testing.T) {
	// A buggy server can answer with a bare <response> as the document root.
	// The response inside is valid XML and even looks like a listing entry, but
	// the body is not a multistatus and must not be read as one.
	const body = `<?xml version="1.0" encoding="utf-8"?>
<d:response xmlns:d="DAV:">
 <d:href>/cal/a.ics</d:href>
 <d:propstat>
  <d:prop><d:getetag>"a"</d:getetag></d:prop>
  <d:status>HTTP/1.1 200 OK</d:status>
 </d:propstat>
</d:response>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		writeMultiStatus(t, w, body)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	objects, err := c.ListObjects(t.Context(), "/cal/")
	if err == nil {
		t.Fatalf("ListObjects on a 207 whose root is <response> = %d objects, nil; want an incomplete-listing error", len(objects))
	}
	if !IsIncomplete(err) {
		t.Errorf("IsIncomplete(%v) = false, want true", err)
	}
}

func TestListObjectsAllowsEmptyMultistatus(t *testing.T) {
	// A genuine empty multistatus is a real answer: an empty calendar stays
	// distinguishable from a broken response, so it must not become an error.
	const body = `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"/>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		writeMultiStatus(t, w, body)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	objects, err := c.ListObjects(t.Context(), "/cal/")
	if err != nil {
		t.Fatalf("ListObjects on a real empty multistatus = %v, want an empty listing and no error", err)
	}
	if len(objects) != 0 {
		t.Errorf("ListObjects on an empty multistatus = %+v, want no objects", objects)
	}
}

func TestGetObjectRejectsOversizedObject(t *testing.T) {
	const body = "0123456789"
	previous := maxObjectBytes
	maxObjectBytes = 4
	t.Cleanup(func() { maxObjectBytes = previous })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		w.Header().Set("ETag", `"big"`)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write object body: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	data, etag, err := c.GetObject(t.Context(), "/cal/x.ics")
	if err == nil {
		t.Fatalf("GetObject of a %d byte object with a %d byte limit = nil, want an error", len(body), maxObjectBytes)
	}
	if data != nil || etag != "" {
		t.Errorf("GetObject returned data=%q etag=%q next to the error, want nothing", data, etag)
	}
	if !strings.Contains(err.Error(), "limit") {
		t.Errorf("error %q does not mention the size limit", err)
	}
}
