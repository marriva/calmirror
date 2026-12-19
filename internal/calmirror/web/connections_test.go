package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

// connectionsAccountsJSON is the fixture the accounts tests start from: one
// connection used by a rule, one unused connection, and the rule that makes
// deleting the first one forbidden.
const connectionsAccountsJSON = `{
  "version": 1,
  "connections": [
    {
      "id": "icloud",
      "name": "iCloud",
      "url": "https://caldav.icloud.com",
      "username": "me@example.com",
      "password": "existing-secret",
      "calendars": [
        {"path": "/cal/work/", "name": "Работа"},
        {"path": "/cal/family/", "name": "Семья"}
      ]
    },
    {
      "id": "spare",
      "name": "Запасной",
      "url": "https://caldav.example.com",
      "username": "spare@example.com",
      "password": "spare-secret",
      "calendars": [
        {"path": "/spare/", "name": "Запасной календарь"}
      ]
    }
  ],
  "rules": [
    {
      "id": "family",
      "name": "Семейный календарь",
      "enabled": true,
      "source": {"connection": "icloud", "calendar": "/cal/work/"},
      "target": {"connection": "icloud", "calendar": "/cal/family/"},
      "fields": ["title", "date"],
      "include_private": false,
      "sync_from": "2025-01-01",
      "interval": "10m"
    }
  ]
}`

// accountsDocument is accounts.json as the tests read it back. The package under
// test writes the real file; the test decodes it independently of the store's
// own (unexported) parser, so a save that drops or renames a key is visible.
type accountsDocument struct {
	Version     int                  `json:"version"`
	Connections []connectionDocument `json:"connections"`
	Rules       []ruleDocument       `json:"rules"`
}

type connectionDocument struct {
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	URL       string             `json:"url"`
	Username  string             `json:"username"`
	Password  string             `json:"password"`
	Calendars []calendarDocument `json:"calendars"`
}

type calendarDocument struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type ruleDocument struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func accountsBytes(t *testing.T, dir string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatalf("read accounts.json: %v", err)
	}
	return raw
}

func readAccounts(t *testing.T, dir string) ([]byte, accountsDocument) {
	t.Helper()
	raw := accountsBytes(t, dir)
	var doc accountsDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("accounts.json is not JSON: %v; body: %s", err, raw)
	}
	return raw, doc
}

func connectionByID(doc accountsDocument, id string) (connectionDocument, bool) {
	for _, connection := range doc.Connections {
		if connection.ID == id {
			return connection, true
		}
	}
	return connectionDocument{}, false
}

func connectionByURL(doc accountsDocument, rawURL string) (connectionDocument, bool) {
	for _, connection := range doc.Connections {
		if connection.URL == rawURL {
			return connection, true
		}
	}
	return connectionDocument{}, false
}

// replaceURL points the fixture's iCloud connection at a local fake server, so
// a refresh or a test never touches the real network.
func replaceURL(fixture, rawURL string) string {
	return strings.Replace(fixture, "https://caldav.icloud.com", rawURL, 1)
}

// postForm sends values as an HTML form and adds the CSRF token the page
// rendered, the way a browser submits it.
func postForm(t *testing.T, srv *Server, path string, values url.Values, cookie *http.Cookie, token string) *httptest.ResponseRecorder {
	t.Helper()
	values.Set(csrfFieldName, token)
	return post(t, srv, path, values.Encode(), "application/x-www-form-urlencoded", cookie, "")
}

// newFakeCalDAV serves the discovery chain caldavkit walks: a Depth: 0 PROPFIND
// on the origin reports the calendar home, a Depth: 1 PROPFIND on the home lists
// the given calendars. It requires the credentials it was built with, so a page
// that dropped or reused the wrong password fails here.
func newFakeCalDAV(t *testing.T, user, password string, calendars []store.Calendar) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			t.Errorf("fake CalDAV: unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		gotUser, gotPassword, ok := r.BasicAuth()
		if !ok || gotUser != user || gotPassword != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Header.Get("Depth") == "0":
			writeDAVMultiStatus(t, w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/</d:href>
  <d:propstat>
   <d:prop><c:calendar-home-set><d:href>/calendars/</d:href></c:calendar-home-set></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>
</d:multistatus>`)
		case r.URL.Path == "/calendars/":
			writeDAVMultiStatus(t, w, fakeCalendarList(calendars))
		default:
			t.Errorf("fake CalDAV: unexpected PROPFIND path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fakeCalendarList(calendars []store.Calendar) string {
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
 <d:response>
  <d:href>/calendars/</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>`)
	for _, calendar := range calendars {
		fmt.Fprintf(&body, `
 <d:response>
  <d:href>%s</d:href>
  <d:propstat>
   <d:prop><d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>%s</d:displayname></d:prop>
   <d:status>HTTP/1.1 200 OK</d:status>
  </d:propstat>
 </d:response>`, html.EscapeString(calendar.Path), html.EscapeString(calendar.Name))
	}
	body.WriteString("\n</d:multistatus>")
	return body.String()
}

func writeDAVMultiStatus(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write multistatus body: %v", err)
	}
}

// rejectingCalDAV answers every request with 401, the way a server does when the
// password is wrong.
func rejectingCalDAV(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectionsPageListsConnectionsWithoutPassword(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	rec := get(t, srv, "/connections")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /connections = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	for _, want := range []string{
		"iCloud", "icloud", "https://caldav.icloud.com", "me@example.com",
		"Работа", "/cal/work/", "Семья", "/cal/family/",
		"Test", "Refresh calendars", "Delete", "Add account",
		// The password is never rendered back, not even its value in a form.
		"Password",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("connections page does not contain %q", want)
		}
	}
	for _, secret := range []string{"existing-secret", "spare-secret"} {
		if strings.Contains(body, secret) {
			t.Errorf("connections page rendered the stored password %q", secret)
		}
	}
	if !csrfMetaPattern.MatchString(body) {
		t.Error("connections page rendered no csrf-token meta tag")
	}
	// A used connection cannot be deleted; the button carries the reason.
	if !strings.Contains(body, "Used by rules: Семейный календарь") {
		t.Error("connections page does not say which rule uses the iCloud connection")
	}
}

// TestAddConnectionTestsItBeforeSaving is the core promise of the screen: a
// connection is written only after discovery succeeded.
func TestAddConnectionTestsItBeforeSaving(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")
	before := accountsBytes(t, cfg.DataDir)

	rejecting := rejectingCalDAV(t)
	rec := postForm(t, srv, "/connections", url.Values{
		"name":     {"Новый"},
		"url":      {rejecting.URL},
		"username": {"me@example.com"},
		"password": {"wrong-secret"},
	}, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /connections with rejected discovery = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "rejected credentials") || !strings.Contains(body, "password") {
		t.Errorf("error page does not explain the rejected credentials: %s", body)
	}
	// The error names the host and never echoes the submitted password.
	if host := strings.TrimPrefix(rejecting.URL, "http://"); !strings.Contains(body, host) {
		t.Errorf("error page does not name the host %q", host)
	}
	if strings.Contains(body, "wrong-secret") {
		t.Error("error page rendered the submitted password")
	}

	after := accountsBytes(t, cfg.DataDir)
	if !bytes.Equal(before, after) {
		t.Errorf("a failed discovery changed accounts.json:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestAddConnectionDiscoversAndStoresCalendars(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/connections")

	fake := newFakeCalDAV(t, "me@example.com", "app-password", []store.Calendar{
		{Path: "/calendars/work/", Name: "Рабочий"},
		{Path: "/calendars/family/", Name: "Семейный"},
	})
	rec := postForm(t, srv, "/connections", url.Values{
		"name":     {"  Яндекс рабочий  "},
		"url":      {"  " + fake.URL + "  "},
		"username": {"  me@example.com  "},
		"password": {"app-password"},
	}, cookie, token)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /connections = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/connections" {
		t.Errorf("Location = %q, want /connections", got)
	}

	_, doc := readAccounts(t, cfg.DataDir)
	added, ok := connectionByURL(doc, fake.URL)
	if !ok {
		t.Fatalf("accounts.json has no connection for %s: %+v", fake.URL, doc.Connections)
	}
	if added.ID == "" {
		t.Error("the stored connection has no id")
	}
	if added.Name != "Яндекс рабочий" {
		t.Errorf("stored name = %q, want the trimmed %q", added.Name, "Яндекс рабочий")
	}
	if added.Username != "me@example.com" {
		t.Errorf("stored username = %q, want the trimmed %q", added.Username, "me@example.com")
	}
	if added.Password != "app-password" {
		t.Errorf("stored password = %q, want the submitted one", added.Password)
	}
	if len(added.Calendars) != 2 {
		t.Fatalf("stored %d calendars, want the 2 discovery found: %+v", len(added.Calendars), added.Calendars)
	}
	if added.Calendars[0].Path != "/calendars/work/" || added.Calendars[0].Name != "Рабочий" {
		t.Errorf("calendar[0] = %+v, want path /calendars/work/ named Рабочий", added.Calendars[0])
	}
	if added.Calendars[1].Path != "/calendars/family/" || added.Calendars[1].Name != "Семейный" {
		t.Errorf("calendar[1] = %+v, want path /calendars/family/ named Семейный", added.Calendars[1])
	}

	// One audit line: the action, the connection and how many calendars it
	// brought in. Never the password.
	audit := logs.String()
	for _, want := range []string{"action=create", "connection=" + added.ID, "objects=2"} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit log does not contain %q:\n%s", want, audit)
		}
	}
	if strings.Contains(audit, "app-password") {
		t.Errorf("audit log contains the connection password:\n%s", audit)
	}
}

func TestAddConnectionRejectsURLWithoutScheme(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")
	before := accountsBytes(t, cfg.DataDir)

	rec := postForm(t, srv, "/connections", url.Values{
		"name":     {"Без схемы"},
		"url":      {"caldav.yandex.ru"},
		"username": {"me@example.com"},
		"password": {"secret"},
	}, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /connections without a URL scheme = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "http://") {
		t.Errorf("error page does not ask for the http:// or https:// scheme: %s", body)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a rejected URL changed accounts.json")
	}
}

func TestAddConnectionStaleRevisionDoesNotOverwrite(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")

	// Somebody edits accounts.json by hand after the page was rendered. The
	// store's revision is now stale, so the form's save must be refused.
	external := strings.Replace(connectionsAccountsJSON, `"name": "Запасной"`, `"name": "Запасной (правка на диске)"`, 1)
	if external == connectionsAccountsJSON {
		t.Fatal("fixture edit did not apply")
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "accounts.json"), []byte(external), 0o600); err != nil {
		t.Fatalf("edit accounts.json behind the server's back: %v", err)
	}

	fake := newFakeCalDAV(t, "me@example.com", "app-password", nil)
	rec := postForm(t, srv, "/connections", url.Values{
		"name":     {"Новый"},
		"url":      {fake.URL},
		"username": {"me@example.com"},
		"password": {"app-password"},
	}, cookie, token)

	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /connections with a stale revision = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "changed on disk") {
		t.Errorf("conflict page has no conflict message: %s", body)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(after, []byte(external)) {
		t.Errorf("a stale save overwrote the file:\nwant: %s\ngot:  %s", external, after)
	}
}

// TestEmptyPasswordKeepsExisting covers both halves of the rule: an update
// leaves the stored password alone, and the page never renders it.
func TestEmptyPasswordKeepsExisting(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")

	fake := newFakeCalDAV(t, "me@example.com", "existing-secret", []store.Calendar{
		{Path: "/cal/work/", Name: "Работа"},
		{Path: "/cal/family/", Name: "Семья"},
	})
	rec := postForm(t, srv, "/connections", url.Values{
		"id":       {"icloud"},
		"name":     {"iCloud обновлённый"},
		"url":      {fake.URL},
		"username": {"me@example.com"},
		"password": {""},
	}, cookie, token)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /connections with an empty password = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	_, doc := readAccounts(t, cfg.DataDir)
	updated, ok := connectionByID(doc, "icloud")
	if !ok {
		t.Fatal("the icloud connection disappeared from accounts.json")
	}
	if updated.Password != "existing-secret" {
		t.Errorf("stored password = %q, want the existing %q", updated.Password, "existing-secret")
	}
	if updated.Name != "iCloud обновлённый" {
		t.Errorf("stored name = %q, want the submitted one", updated.Name)
	}
	if updated.URL != fake.URL {
		t.Errorf("stored url = %q, want %q", updated.URL, fake.URL)
	}

	page := get(t, srv, "/connections").Body.String()
	if strings.Contains(page, "existing-secret") {
		t.Error("the connections page rendered the stored password")
	}
}

func TestConnectionTestShowsResultWithoutSaving(t *testing.T) {
	cfg := testConfig(t)
	fake := newFakeCalDAV(t, "me@example.com", "existing-secret", []store.Calendar{
		{Path: "/cal/new-work/", Name: "Новая работа"},
	})
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")
	before := accountsBytes(t, cfg.DataDir)

	rec := postForm(t, srv, "/connections/icloud/test", url.Values{}, cookie, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /connections/icloud/test = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Test", "found 1", "Новая работа", "Nothing was saved"} {
		if !strings.Contains(body, want) {
			t.Errorf("test result does not contain %q: %s", want, body)
		}
	}

	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("the test action changed accounts.json")
	}
}

// TestRefreshKeepsCacheOnFailure pins the difference between a refresh and a
// test: a failed refresh leaves the calendars already stored in place.
func TestRefreshKeepsCacheOnFailure(t *testing.T) {
	cfg := testConfig(t)
	rejecting := rejectingCalDAV(t)
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, rejecting.URL), status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")
	before := accountsBytes(t, cfg.DataDir)

	rec := postForm(t, srv, "/connections/icloud/refresh", url.Values{}, cookie, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /connections/icloud/refresh = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "were not updated") {
		t.Errorf("refresh failure does not say the calendars were kept: %s", body)
	}
	// The cached list is still on the page: the store was not touched.
	for _, want := range []string{"Работа", "/cal/work/", "Семья", "/cal/family/"} {
		if !strings.Contains(body, want) {
			t.Errorf("cached calendar %q disappeared from the page after a failed refresh", want)
		}
	}

	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Errorf("a failed refresh changed accounts.json:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestRefreshReplacesCachedCalendars(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	fake := newFakeCalDAV(t, "me@example.com", "existing-secret", []store.Calendar{
		{Path: "/cal/new-work/", Name: "Новая работа"},
	})
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/connections")

	rec := postForm(t, srv, "/connections/icloud/refresh", url.Values{}, cookie, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /connections/icloud/refresh = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "/cal/new-work/") {
		t.Errorf("page does not show the refreshed calendars: %s", body)
	}

	_, doc := readAccounts(t, cfg.DataDir)
	connection, ok := connectionByID(doc, "icloud")
	if !ok {
		t.Fatal("the icloud connection disappeared")
	}
	if len(connection.Calendars) != 1 || connection.Calendars[0].Path != "/cal/new-work/" || connection.Calendars[0].Name != "Новая работа" {
		t.Errorf("cached calendars = %+v, want exactly the discovered /cal/new-work/", connection.Calendars)
	}
	for _, want := range []string{"calmirror", "action=refresh", "connection=icloud", "objects=1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("audit log does not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestDeleteUsedConnectionForbidden(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/connections")
	before := accountsBytes(t, cfg.DataDir)

	rec := postForm(t, srv, "/connections/icloud/delete", url.Values{}, cookie, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /connections/icloud/delete while used = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "is used by rules") {
		t.Errorf("refusal does not say the connection is in use: %s", body)
	}
	if !strings.Contains(body, "Семейный календарь") {
		t.Errorf("refusal does not name the rule that uses the connection: %s", body)
	}

	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a refused delete changed accounts.json")
	}
}

func TestDeleteUnusedConnection(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/connections")

	rec := postForm(t, srv, "/connections/spare/delete", url.Values{}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /connections/spare/delete = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	_, doc := readAccounts(t, cfg.DataDir)
	if _, ok := connectionByID(doc, "spare"); ok {
		t.Error("the unused connection is still in accounts.json")
	}
	if _, ok := connectionByID(doc, "icloud"); !ok {
		t.Error("deleting one connection removed the other one too")
	}
	for _, want := range []string{"action=delete", "connection=spare", "objects=1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("audit log does not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestConnectionsRequireAuthWhenExposed(t *testing.T) {
	cfg := testConfig(t)
	cfg.Listen = "0.0.0.0:8088"
	cfg.Auth.User = "admin"
	cfg.Auth.PasswordFile = filepath.Join(cfg.DataDir, "ui.pass")
	if err := os.WriteFile(cfg.Auth.PasswordFile, []byte("correct horse\n"), 0o600); err != nil {
		t.Fatalf("write password file: %v", err)
	}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})

	for _, path := range []string{"/connections"} {
		if rec := get(t, srv, path); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without credentials = %d, want 401", path, rec.Code)
		}
		if rec := getWithAuth(t, srv, path, "admin", "correct horse"); rec.Code != http.StatusOK {
			t.Errorf("GET %s with credentials = %d, want 200", path, rec.Code)
		}
	}
	// A POST carries credentials and the CSRF token through the same gates; it
	// is refused before any state can change.
	if rec := post(t, srv, "/connections/icloud/delete", "", "", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /connections/icloud/delete without credentials = %d, want 401", rec.Code)
	}
}

func TestEveryPageCarriesTheTopNavigation(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())
	for _, path := range []string{"/", "/connections", "/rules"} {
		rec := get(t, srv, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `href="/connections"`) || !strings.Contains(body, "Accounts") {
			t.Fatalf("%s: missing Accounts link in navigation", path)
		}
	}
}
