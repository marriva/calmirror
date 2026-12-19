package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

const (
	// connectionsPath is both the list page and the target of a successful
	// save: the operator lands back on the list, and a reload does not repeat
	// the POST.
	connectionsPath = "/connections"

	// discoverTimeout bounds one whole discovery, not one HTTP request:
	// Discover may need two or three round trips through Client.do.
	discoverTimeout = 60 * time.Second
)

// connectionForm is what an operator typed, minus the password. A password is
// never put back into a page: the field stays empty and its placeholder says
// that empty means "keep the stored one".
type connectionForm struct {
	ID       string
	Name     string
	URL      string
	Username string
}

// connectionInput is one submitted connection form, before it is validated.
type connectionInput struct {
	ID       string
	Name     string
	URL      string
	Username string
	// Password is submitted only by a create or by an explicit password change.
	// It is never stored in connectionForm and never logged.
	Password string
}

// connectionCard is one saved connection as the page renders it.
type connectionCard struct {
	ID              string
	Name            string
	URL             string
	Username        string
	HasPassword     bool
	Calendars       []store.Calendar
	CalendarSummary string
	UsedBy          []string
	UsedByText      string
	Form            connectionForm
	Editing         bool
}

// connectionsPage is what connections.html renders.
type connectionsPage struct {
	Version string
	Now     string
	CSRF    string
	Error   string
	Notice  string

	// AddForm keeps what was typed into the add form when a save failed, so a
	// rejected form does not have to be filled in again.
	AddForm connectionForm

	// EditID and EditForm do the same for the per-connection edit form. The
	// card with EditID is rendered open.
	EditID   string
	EditForm connectionForm

	Items []connectionCard
}

// registerConnectionRoutes adds the accounts screen to the mux. Every route is
// a method pattern, so anything else is answered by the mux with 405 before a
// handler runs; the POST routes sit behind the CSRF gate like every other
// unsafe request.
func (s *Server) registerConnectionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /connections", s.handleConnections)
	mux.HandleFunc("POST /connections", s.handleConnectionSave)
	mux.HandleFunc("POST /connections/{id}/test", s.handleConnectionTest)
	mux.HandleFunc("POST /connections/{id}/refresh", s.handleConnectionRefresh)
	mux.HandleFunc("POST /connections/{id}/delete", s.handleConnectionDelete)
}

// defaultClientFor builds the CalDAV client of a saved connection. The web layer
// is the only place that sees a password: the engine works on clients somebody
// else has already built.
func defaultClientFor(connection store.Connection) (*caldavkit.Client, error) {
	return caldavkit.New(caldavkit.Config{
		Endpoint: connection.URL,
		Username: connection.Username,
		Password: connection.Password,
	})
}

// handleConnections renders GET /connections: every saved connection with its
// cached calendars and the add form.
func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	s.renderConnections(w, r, http.StatusOK, connectionsPage{})
}

// handleConnectionSave serves POST /connections, which both creates a new
// connection (no id field) and updates an existing one (id field). Either way
// the submitted credentials are tried against the server first: nothing is
// written until discovery succeeds.
func (s *Server) handleConnectionSave(w http.ResponseWriter, r *http.Request) {
	input := connectionInput{
		ID:       strings.TrimSpace(r.PostFormValue("id")),
		Name:     strings.TrimSpace(r.PostFormValue("name")),
		URL:      strings.TrimSpace(r.PostFormValue("url")),
		Username: strings.TrimSpace(r.PostFormValue("username")),
		// Not trimmed: a password may legitimately begin or end with a space.
		Password: r.PostFormValue("password"),
	}

	accounts := s.store.Accounts()
	creating := input.ID == ""
	index := -1
	var existing store.Connection
	if !creating {
		var ok bool
		index, existing, ok = findConnection(accounts, input.ID)
		if !ok {
			s.renderConnections(w, r, http.StatusNotFound, connectionsPage{
				Error: "Account \"" + input.ID + "\" was not found: it may have been deleted. Reload the page.",
			})
			return
		}
	}

	host, problem := validateConnection(input)
	if problem == "" && creating && input.Password == "" {
		problem = "Enter the CalDAV password. Use an app-specific password for iCloud, Yandex, or similar providers."
	}
	if problem != "" {
		s.renderConnectionFormError(w, r, input, creating, problem)
		return
	}
	if input.Name == "" {
		// A connection without a name is still usable; the host is a better
		// label than an empty string in the rule editor.
		input.Name = host
	}

	password := input.Password
	if !creating && password == "" {
		password = existing.Password
	}
	connection := store.Connection{
		ID:       input.ID,
		Name:     input.Name,
		URL:      input.URL,
		Username: input.Username,
		Password: password,
	}
	if creating {
		id, err := newConnectionID(accounts.Connections)
		if err != nil {
			s.log.Error("calmirror: generating a connection id failed", "err", err)
			s.renderConnections(w, r, http.StatusInternalServerError, connectionsPage{
				Error: "Failed to generate account ID. See logs for details.",
			})
			return
		}
		connection.ID = id
	}

	calendars, err := s.discover(r.Context(), connection)
	if err != nil {
		text := discoveryErrorText(connection, err)
		s.log.Warn("calmirror: connection discovery failed", "connection", connection.ID, "err", err)
		s.renderConnectionFormError(w, r, input, creating, text)
		return
	}
	connection.Calendars = calendars

	if creating {
		accounts.Connections = append(accounts.Connections, connection)
	} else {
		accounts.Connections[index] = connection
	}
	if err := s.store.SaveAccounts(accounts); err != nil {
		s.renderSaveError(w, r, err, connection.ID)
		return
	}

	action := "create"
	if !creating {
		action = "update"
	}
	s.auditConnection(action, connection.ID, len(connection.Calendars))
	http.Redirect(w, r, connectionsPath, http.StatusSeeOther)
}

// handleConnectionTest re-runs discovery for a saved connection and shows the
// result. It never saves: this is the "would this work?" button.
func (s *Server) handleConnectionTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	connection, ok := s.savedConnection(id)
	if !ok {
		s.renderConnections(w, r, http.StatusNotFound, connectionsPage{
			Error: "Account \"" + id + "\" was not found: it may have been deleted. Reload the page.",
		})
		return
	}

	calendars, err := s.discover(r.Context(), connection)
	if err != nil {
		text := discoveryErrorText(connection, err)
		s.log.Warn("calmirror: connection test failed", "connection", connection.ID, "err", err)
		s.renderConnections(w, r, http.StatusOK, connectionsPage{Error: "Check failed. " + text})
		return
	}
	s.renderConnections(w, r, http.StatusOK, connectionsPage{
		Notice: discoverySummary("Test", connection, calendars) + " Nothing was saved.",
	})
}

// handleConnectionRefresh re-runs discovery and replaces the cached calendar
// list on success. A failed refresh leaves the cached list exactly as it was:
// an unreachable server is no reason to lose the calendars a rule may name.
func (s *Server) handleConnectionRefresh(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	accounts := s.store.Accounts()
	index, connection, ok := findConnection(accounts, id)
	if !ok {
		s.renderConnections(w, r, http.StatusNotFound, connectionsPage{
			Error: "Account \"" + id + "\" was not found: it may have been deleted. Reload the page.",
		})
		return
	}

	calendars, err := s.discover(r.Context(), connection)
	if err != nil {
		text := discoveryErrorText(connection, err)
		s.log.Warn("calmirror: refreshing connection calendars failed", "connection", connection.ID, "err", err)
		s.renderConnections(w, r, http.StatusOK, connectionsPage{
			Error: "Calendars were not updated; kept the previous list. " + text,
		})
		return
	}

	connection.Calendars = calendars
	accounts.Connections[index] = connection
	if err := s.store.SaveAccounts(accounts); err != nil {
		s.renderSaveError(w, r, err, connection.ID)
		return
	}
	s.auditConnection("refresh", connection.ID, len(calendars))
	s.renderConnections(w, r, http.StatusOK, connectionsPage{Notice: discoverySummary("Refresh", connection, calendars)})
}

// handleConnectionDelete removes an unused connection. A connection a rule still
// names is refused: deleting it would leave the rule pointing at nothing, and
// the rule would stop with an error instead of mirroring.
func (s *Server) handleConnectionDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	accounts := s.store.Accounts()
	index, connection, ok := findConnection(accounts, id)
	if !ok {
		s.renderConnections(w, r, http.StatusNotFound, connectionsPage{
			Error: "Account \"" + id + "\" was not found: it may have been deleted. Reload the page.",
		})
		return
	}

	if usedBy := rulesUsing(accounts, id); len(usedBy) > 0 {
		s.log.Warn("calmirror: deleting a used connection refused", "connection", id, "rules", len(usedBy))
		s.renderConnections(w, r, http.StatusBadRequest, connectionsPage{
			Error: "Account \"" + connectionLabel(connection) + "\" is used by rules: " +
				strings.Join(usedBy, ", ") + ". Remove or reassign those rules before deleting it.",
		})
		return
	}

	accounts.Connections = slices.Delete(accounts.Connections, index, index+1)
	if err := s.store.SaveAccounts(accounts); err != nil {
		s.renderSaveError(w, r, err, id)
		return
	}
	s.auditConnection("delete", id, len(connection.Calendars))
	http.Redirect(w, r, connectionsPath, http.StatusSeeOther)
}

// discover builds a throwaway client for the submitted connection and walks the
// discovery chain. The client is never cached: a connection edit may change the
// credentials, and a cached client would keep using the old ones.
func (s *Server) discover(ctx context.Context, connection store.Connection) ([]store.Calendar, error) {
	client, err := s.clientFor(connection)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()

	_, found, err := client.Discover(ctx)
	if err != nil {
		return nil, err
	}
	calendars := make([]store.Calendar, 0, len(found))
	for _, calendar := range found {
		calendars = append(calendars, store.Calendar{Path: calendar.Path, Name: calendar.Name})
	}
	return calendars, nil
}

// savedConnection returns the stored connection with the given id.
func (s *Server) savedConnection(id string) (store.Connection, bool) {
	_, connection, ok := findConnection(s.store.Accounts(), id)
	return connection, ok
}

// findConnection returns the index and the value of one connection.
func findConnection(accounts store.Accounts, id string) (int, store.Connection, bool) {
	for i, connection := range accounts.Connections {
		if connection.ID == id {
			return i, connection, true
		}
	}
	return -1, store.Connection{}, false
}

// rulesUsing lists the rules that name connectionID in either endpoint, labelled
// the way the rule editor labels them.
func rulesUsing(accounts store.Accounts, connectionID string) []string {
	var labels []string
	for _, rule := range accounts.Rules {
		if rule.Source.Connection != connectionID && rule.Target.Connection != connectionID {
			continue
		}
		label := rule.Name
		if label == "" {
			label = rule.ID
		}
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	return labels
}

// connectionLabel is the name a person recognises, falling back to the id.
func connectionLabel(connection store.Connection) string {
	if connection.Name != "" {
		return connection.Name
	}
	return connection.ID
}

// validateConnection checks what can be checked without the network and returns
// the host the error messages may name. The URL is the one field whose shape
// decides whether a client can be built at all.
func validateConnection(input connectionInput) (string, string) {
	if input.URL == "" {
		return "", "Enter a CalDAV server URL, e.g. https://caldav.example.com."
	}
	parsed, err := url.Parse(input.URL)
	if err != nil {
		return "", "Invalid CalDAV URL. Provide a full URL like https://caldav.example.com."
	}
	if parsed.Scheme == "" {
		return "", "CalDAV URL must start with http:// or https://."
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", "CalDAV URL must use http or https."
	}
	if parsed.Host == "" {
		return "", "CalDAV URL is missing a hostname, e.g. https://caldav.example.com."
	}
	if parsed.User != nil {
		return "", "Do not embed username or password in the URL; use the dedicated fields."
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "CalDAV URL must not include a query string (?) or fragment (#)."
	}
	return parsed.Host, ""
}

// newConnectionID generates a short, URL-friendly id that a rule can carry.
func newConnectionID(existing []store.Connection) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		raw := make([]byte, 4)
		if _, err := rand.Read(raw); err != nil {
			return "", fmt.Errorf("generate connection id: %w", err)
		}
		id := "c-" + hex.EncodeToString(raw)
		taken := slices.ContainsFunc(existing, func(connection store.Connection) bool {
			return connection.ID == id
		})
		if !taken {
			return id, nil
		}
	}
	return "", errors.New("generate connection id: no unique value after 8 tries")
}

// discoveryErrorText turns a discovery failure into a sentence an operator can
// act on. The host is named; credentials never are.
func discoveryErrorText(connection store.Connection, err error) string {
	host := hostOf(connection.URL)
	where := "server " + host
	if host == "" {
		where = "server"
	}

	var status *caldavkit.StatusError
	if errors.As(err, &status) {
		switch status.Code {
		case http.StatusUnauthorized:
			return where + " rejected credentials: wrong username or password. Use an app-specific password for iCloud, Yandex, or similar providers."
		case http.StatusForbidden:
			return where + " denied access (HTTP 403). Check that this account has access to calendars."
		case http.StatusNotFound:
			return where + " returned 404: CalDAV endpoint not found. Check the URL."
		default:
			return where + " returned \"" + status.Error() + "\"."
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return where + " timed out. Check the URL and network."
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return "Failed to reach " + where + ": " + urlErr.Err.Error() + "."
	}
	return "Failed to fetch calendars from " + where + ": " + err.Error() + "."
}

// hostOf returns the host a message may name, or "" when the URL has no usable
// host. It never returns user info: that would put credentials into a page.
func hostOf(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}

// discoverySummary says what a check or a refresh found, in the words the rest
// of the page uses.
func discoverySummary(prefix string, connection store.Connection, calendars []store.Calendar) string {
	name := connectionLabel(connection)
	if len(calendars) == 0 {
		return prefix + " account \"" + name + "\": server responded, but no calendars were found."
	}
	names := make([]string, 0, len(calendars))
	for _, calendar := range calendars {
		label := calendar.Name
		if label == "" {
			label = calendar.Path
		}
		names = append(names, label)
	}
	return fmt.Sprintf("%s account %q: found %d %s — %s.",
		prefix, name, len(calendars), plural(len(calendars), "calendar", "calendars"), strings.Join(names, ", "))
}

// auditConnection writes the one line every mutating POST leaves behind:
// the action, the connection, and how many calendar entries it wrote or removed.
func (s *Server) auditConnection(action, connectionID string, objects int) {
	s.log.Info("calmirror: connection changed", "action", action, "connection", connectionID, "objects", objects)
}

// renderConnections renders the page into a buffer first, so a template error is
// a clean 500 instead of half a page under another status.
func (s *Server) renderConnections(w http.ResponseWriter, r *http.Request, status int, page connectionsPage) {
	page.Version = s.version
	page.Now = s.formatTime(s.now())
	page.CSRF = s.csrfToken(w, r)
	page.Items = s.connectionCards()
	if page.EditID != "" {
		for i := range page.Items {
			if page.Items[i].ID == page.EditID {
				page.Items[i].Form = page.EditForm
				page.Items[i].Editing = true
			}
		}
	}

	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, "connections.html", page); err != nil {
		s.log.Error("render connections page", "err", err)
		http.Error(w, "Failed to render page. See logs for details.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// renderConnectionFormError re-renders the page with the submitted values (never
// the password) and a message. A create failure fills the add form; an update
// failure opens that connection's edit form.
func (s *Server) renderConnectionFormError(w http.ResponseWriter, r *http.Request, input connectionInput, creating bool, message string) {
	form := connectionForm{ID: input.ID, Name: input.Name, URL: input.URL, Username: input.Username}
	page := connectionsPage{Error: message}
	if creating {
		page.AddForm = form
	} else {
		page.EditID = input.ID
		page.EditForm = form
	}
	s.renderConnections(w, r, http.StatusBadRequest, page)
}

// renderSaveError reports a failed SaveAccounts. A stale revision is a conflict
// with a hand edit, not a server fault: it gets 409 and a message that says the
// save was refused on purpose.
func (s *Server) renderSaveError(w http.ResponseWriter, r *http.Request, err error, connectionID string) {
	var stale *store.StaleRevisionError
	if errors.As(err, &stale) {
		s.log.Warn("calmirror: accounts.json changed on disk, connection save refused", "connection", connectionID)
		s.renderConnections(w, r, http.StatusConflict, connectionsPage{
			Error: "accounts.json changed on disk while this page was open: save cancelled to avoid overwriting other edits. Reload and try again.",
		})
		return
	}
	s.log.Error("calmirror: saving accounts.json failed", "connection", connectionID, "err", err)
	s.renderConnections(w, r, http.StatusInternalServerError, connectionsPage{
		Error: "Failed to save accounts.json. See logs for details.",
	})
}

// connectionCards turns the stored accounts into rows for the template.
func (s *Server) connectionCards() []connectionCard {
	accounts := s.store.Accounts()
	cards := make([]connectionCard, 0, len(accounts.Connections))
	for _, connection := range accounts.Connections {
		usedBy := rulesUsing(accounts, connection.ID)
		card := connectionCard{
			ID:          connection.ID,
			Name:        connectionLabel(connection),
			URL:         connection.URL,
			Username:    connection.Username,
			HasPassword: connection.Password != "",
			Calendars:   connection.Calendars,
			UsedBy:      usedBy,
			UsedByText:  strings.Join(usedBy, ", "),
			Form: connectionForm{
				ID:       connection.ID,
				Name:     connection.Name,
				URL:      connection.URL,
				Username: connection.Username,
			},
		}
		if len(connection.Calendars) == 0 {
			card.CalendarSummary = "calendars not fetched yet"
		} else {
			card.CalendarSummary = fmt.Sprintf("%d %s",
				len(connection.Calendars), plural(len(connection.Calendars), "calendar", "calendars"))
		}
		cards = append(cards, card)
	}
	return cards
}
