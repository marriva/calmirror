package caldavkit

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	testUser = "user@example.com"
	testPass = "app-specific-password"
)

// clientFor builds a client against srv; tests never touch the real network.
func clientFor(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(Config{Endpoint: srv.URL, Username: testUser, Password: testPass})
	if err != nil {
		t.Fatalf("New(%q): %v", srv.URL, err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

// requireBasicAuth fails the test when the request arrived without the
// credentials the client was configured with.
func requireBasicAuth(t *testing.T, r *http.Request) {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != testUser || pass != testPass {
		t.Errorf("%s %s lost the basic auth credentials (present=%v, user=%q)", r.Method, r.URL.Path, ok, user)
	}
}

func writeMultiStatus(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write multistatus body: %v", err)
	}
}

// newFakeCalDAV serves one calendar collection: the collection itself, a nested
// collection (both must be skipped) and one object whose properties are split
// over two <propstat> elements, the way Yandex returns them.
func newFakeCalDAV(t *testing.T) *httptest.Server {
	t.Helper()
	const body = `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/cal/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
 <d:response>
  <d:href>/cal/nested/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/><c:calendar/></d:resourcetype></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
 <d:response>
  <d:href>/cal/event.ics</d:href>
  <d:propstat>
   <d:prop><d:getetag>"abc"</d:getetag><d:resourcetype/></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
  <d:propstat>
   <d:prop><c:schedule-tag>123</c:schedule-tag></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
</d:multistatus>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		if r.Method != methodPropfind {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/cal/" {
			t.Errorf("unexpected PROPFIND path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if depth := r.Header.Get("Depth"); depth != "1" {
			t.Errorf("PROPFIND Depth = %q, want 1", depth)
		}
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read PROPFIND body: %v", err)
		}
		for _, want := range []string{"getetag", "resourcetype", "schedule-tag"} {
			if !strings.Contains(string(requestBody), want) {
				t.Errorf("PROPFIND body does not ask for %s: %s", want, requestBody)
			}
		}
		writeMultiStatus(t, w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListObjectsReturnsRawETagAndScheduleTag(t *testing.T) {
	srv := newFakeCalDAV(t)
	c := clientFor(t, srv)

	objects, err := c.ListObjects(t.Context(), "/cal/")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(objects) != 1 {
		t.Fatalf("ListObjects returned %d objects, want 1 — the collection and the nested collection must be skipped: %+v", len(objects), objects)
	}
	got := objects[0]
	if got.Href != "/cal/event.ics" {
		t.Errorf("Href = %q, want %q (the server's href, unchanged)", got.Href, "/cal/event.ics")
	}
	if got.ETag != `"abc"` {
		t.Errorf("ETag = %q, want the raw %q; the quotes are part of the ETag and must not be trimmed", got.ETag, `"abc"`)
	}
	if got.ScheduleTag != "123" {
		t.Errorf("ScheduleTag = %q, want %q", got.ScheduleTag, "123")
	}
}

func TestListObjectsFailsOnNonMultiStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	if objects, err := c.ListObjects(t.Context(), "/cal/"); err == nil {
		t.Fatalf("ListObjects on HTTP 500 = %+v, nil; want an error instead of an empty listing", objects)
	}
}

func TestDiscoverFollowsShardRedirect(t *testing.T) {
	var shardRequests atomic.Int64
	shard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shardRequests.Add(1)
		requireBasicAuth(t, r) // the whole point of the test
		if r.Method != methodPropfind {
			t.Errorf("unexpected method %s on the shard", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/":
			writeMultiStatus(t, w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
 <d:response>
  <d:href>/</d:href>
  <d:propstat>
   <d:prop><d:current-user-principal><d:href>/123456/principal/</d:href></d:current-user-principal></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
</d:multistatus>`)
		case "/123456/principal/":
			writeMultiStatus(t, w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/123456/principal/</d:href>
  <d:propstat>
   <d:prop><c:calendar-home-set><d:href>/123456/calendars/</d:href></c:calendar-home-set></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
</d:multistatus>`)
		case "/123456/calendars/":
			writeMultiStatus(t, w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/123456/calendars/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
 <d:response>
  <d:href>/123456/calendars/work/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>Рабочий</d:displayname></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
 <d:response>
  <d:href>/123456/calendars/unnamed/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/><c:calendar/></d:resourcetype></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
</d:multistatus>`)
		default:
			t.Errorf("unexpected PROPFIND path %q on the shard", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(shard.Close)

	var frontRequests atomic.Int64
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		frontRequests.Add(1)
		http.Redirect(w, r, shard.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	t.Cleanup(front.Close)

	c := clientFor(t, front)

	home, calendars, err := c.Discover(t.Context())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if home != "/123456/calendars/" {
		t.Errorf("home = %q, want %q", home, "/123456/calendars/")
	}
	if len(calendars) != 2 {
		t.Fatalf("Discover returned %d calendars, want 2: %+v", len(calendars), calendars)
	}
	if calendars[0].Path != "/123456/calendars/work/" || calendars[0].Name != "Рабочий" {
		t.Errorf("calendar[0] = %+v, want path /123456/calendars/work/ named Рабочий", calendars[0])
	}
	if calendars[1].Name != "/123456/calendars/unnamed/" {
		t.Errorf("calendar[1].Name = %q, want the path %q when the server reports no display name", calendars[1].Name, "/123456/calendars/unnamed/")
	}
	if got, want := c.Origin(), shard.URL; got != want {
		t.Errorf("Origin() = %q, want the shard origin %q", got, want)
	}
	// The shard origin is remembered: later calls must not go through the front
	// host (and its redirect) again.
	if _, err := c.ListObjects(t.Context(), home); err != nil {
		t.Fatalf("ListObjects after discovery: %v", err)
	}
	if got := frontRequests.Load(); got != 1 {
		t.Errorf("front host saw %d requests, want 1: after discovery the client must talk to %s directly", got, shard.URL)
	}
	if got := shardRequests.Load(); got != 4 {
		t.Errorf("shard saw %d requests, want 4 (root, principal, home, listing)", got)
	}
}

func TestPutObjectSendsConditionalHeaders(t *testing.T) {
	const body = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n"

	type put struct {
		ifNoneMatch string
		ifMatch     string
		contentType string
	}
	var (
		mu   sync.Mutex
		puts []put
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		if r.Method != http.MethodPut {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/cal/x.ics" {
			t.Errorf("PUT path = %q, want /cal/x.ics", r.URL.Path)
		}
		sent, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read PUT body: %v", err)
		}
		if string(sent) != body {
			t.Errorf("PUT body = %q, want %q", sent, body)
		}
		mu.Lock()
		puts = append(puts, put{
			ifNoneMatch: r.Header.Get("If-None-Match"),
			ifMatch:     r.Header.Get("If-Match"),
			contentType: r.Header.Get("Content-Type"),
		})
		index := len(puts)
		mu.Unlock()

		if index == 1 {
			w.Header().Set("ETag", `"created"`)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set("ETag", `"updated"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	calls := []struct {
		name        string
		cond        Cond
		wantIfNone  string
		wantIfMatch string
		wantETag    string
	}{
		{"create", Cond{IfNoneMatch: true}, "*", "", `"created"`},
		{"update", Cond{IfMatch: `"abc"`}, "", `"abc"`, `"updated"`},
		{"unconditional", Cond{}, "", "", `"updated"`},
	}
	for _, call := range calls {
		etag, err := c.PutObject(t.Context(), "/cal/x.ics", []byte(body), call.cond)
		if err != nil {
			t.Fatalf("%s: PutObject: %v", call.name, err)
		}
		if etag != call.wantETag {
			t.Errorf("%s: PutObject ETag = %q, want the raw %q", call.name, etag, call.wantETag)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(puts) != len(calls) {
		t.Fatalf("server saw %d PUTs, want %d", len(puts), len(calls))
	}
	for i, call := range calls {
		got := puts[i]
		if got.ifNoneMatch != call.wantIfNone {
			t.Errorf("%s: If-None-Match = %q, want %q", call.name, got.ifNoneMatch, call.wantIfNone)
		}
		if got.ifMatch != call.wantIfMatch {
			t.Errorf("%s: If-Match = %q, want %q", call.name, got.ifMatch, call.wantIfMatch)
		}
		if !strings.HasPrefix(got.contentType, "text/calendar") {
			t.Errorf("%s: Content-Type = %q, want text/calendar", call.name, got.contentType)
		}
	}
}

func TestGetObjectReturnsBodyAndRawETag(t *testing.T) {
	const body = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("ETag", `"abc"`)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write object body: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	data, etag, err := c.GetObject(t.Context(), "/cal/event.ics")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if string(data) != body {
		t.Errorf("body = %q, want %q", data, body)
	}
	if etag != `"abc"` {
		t.Errorf("ETag = %q, want the raw %q", etag, `"abc"`)
	}
}

func TestDeleteObjectTreatsNotFoundAsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/cal/gone.ics":
			w.WriteHeader(http.StatusNotFound)
		case "/cal/present.ics":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	c := clientFor(t, srv)

	if err := c.DeleteObject(t.Context(), "/cal/gone.ics"); err != nil {
		t.Errorf("DeleteObject on 404 = %v, want nil: a copy that is already gone is deleted", err)
	}
	if err := c.DeleteObject(t.Context(), "/cal/present.ics"); err != nil {
		t.Errorf("DeleteObject on 204 = %v, want nil", err)
	}
	if err := c.DeleteObject(t.Context(), "/cal/boom.ics"); err == nil {
		t.Error("DeleteObject on 500 = nil, want an error")
	}
}

func TestClientReusesOneKeepAliveConnection(t *testing.T) {
	var accepted atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBasicAuth(t, r)
		w.Header().Set("ETag", `"e1"`)
		if _, err := io.WriteString(w, "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"); err != nil {
			t.Errorf("write object: %v", err)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	c := clientFor(t, srv)
	for i := 0; i < 3; i++ {
		if _, _, err := c.GetObject(t.Context(), "/cal/a.ics"); err != nil {
			t.Fatalf("GetObject %d: %v", i, err)
		}
	}
	if got := accepted.Load(); got != 1 {
		t.Errorf("server accepted %d connections for 3 sequential requests, want 1: the client must share one keep-alive transport", got)
	}
}

func TestDiscoverDoesNotFollowRedirectDownToPlainHTTP(t *testing.T) {
	var plainRequests atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainRequests.Add(1)
		w.WriteHeader(http.StatusMultiStatus)
	}))
	t.Cleanup(plain.Close)

	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusMovedPermanently)
	}))
	t.Cleanup(secure.Close)

	c, err := New(Config{Endpoint: secure.URL, Username: testUser, Password: testPass})
	if err != nil {
		t.Fatalf("New(%q): %v", secure.URL, err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	transport, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport is %T, want *http.Transport", c.http.Transport)
	}
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // the test server is self-signed

	if _, _, err := c.Discover(t.Context()); err == nil {
		t.Fatal("Discover followed an https -> http redirect, want an error")
	}
	if got := plainRequests.Load(); got != 0 {
		t.Errorf("plain HTTP server saw %d requests, want 0: the credentials must not travel in clear text", got)
	}
}

func TestNewRejectsInvalidEndpointWithoutLeakingPassword(t *testing.T) {
	const password = "super-secret-app-password"
	endpoints := []string{
		"",
		"   ",
		"caldav.icloud.com",
		"ftp://caldav.example.com/",
		"https://",
		"http://[::1",
		"https://user:" + password + "@caldav.example.com/",
		"https://caldav.example.com/dav?token=" + password,
	}
	for i, endpoint := range endpoints {
		t.Run(fmt.Sprintf("endpoint_%d", i), func(t *testing.T) {
			c, err := New(Config{Endpoint: endpoint, Username: "user", Password: password})
			if err == nil {
				t.Fatalf("New accepted invalid endpoint %d (client %+v)", i, c)
			}
			if strings.Contains(err.Error(), password) {
				t.Errorf("error leaks the password: %v", err)
			}
		})
	}
}
