// Package caldavkit is the CalDAV HTTP layer of calmirror.
//
// It speaks HTTP itself instead of wrapping a CalDAV library, because a mirror
// needs exactly the details libraries hide: ETags are returned byte for byte as
// the server sent them (quotes included), every write can be made conditional,
// and discovery survives an origin move. iCloud answers from caldav.icloud.com
// and redirects to a shard host; net/http follows such a redirect but strips
// Authorization on the way, so the client replays the request against the new
// origin itself and remembers that origin.
package caldavkit

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// requestTimeout bounds a single CalDAV call. A server that stops answering
	// must not hold a sync run forever.
	requestTimeout = 30 * time.Second

	// maxRedirects bounds the manually followed redirect chain.
	maxRedirects = 10

	methodPropfind = "PROPFIND"

	// depthResource asks about one resource, depthChildren about a collection
	// and its direct members.
	depthResource = "0"
	depthChildren = "1"

	calendarMIMEType = "text/calendar; charset=utf-8"
)

// Retry policy for transient server failures.
//
// These are variables, not constants, so tests can shorten the wait instead of
// sleeping for seconds; a production caller never changes them.
var (
	// retryAttempts is the total budget for one request: the first try plus its
	// retries. Only 5xx and 429 are retried (see retryableStatus).
	retryAttempts = 3

	// retryBackoff is the pause before retry n (1-based). The plan's ladder is
	// 1s, 4s, 9s; a three-attempt request spends the first two rungs.
	retryBackoff = []time.Duration{time.Second, 4 * time.Second, 9 * time.Second}

	// retryJitter is the largest random extra wait, as a fraction of the base
	// pause, so a crowd of clients does not retry in lockstep.
	retryJitter = 0.2

	// retrySleep waits between attempts. Tests replace it with a no-op.
	retrySleep = sleepFor
)

// maxObjectBytes caps one calendar object read. A mirror copies events, not
// mailboxes: an object beyond a few megabytes is a server problem, and reading
// it unbounded would let one broken object exhaust the process. A variable so
// tests can shrink it.
var maxObjectBytes int64 = 4 << 20

// Config is a connection to one CalDAV account.
type Config struct {
	// Endpoint is the absolute http(s) URL the server answers discovery on,
	// normally its origin: "https://caldav.icloud.com".
	Endpoint string
	// Username and Password feed HTTP basic auth. CalDAV accounts use an
	// app-specific password, not the account password.
	Username string
	Password string
}

// Object is one calendar object inside a collection.
type Object struct {
	// Href is the resource path exactly as the server reported it.
	Href string
	// ETag is the entity tag exactly as the server sent it, quotes included:
	// `"abc"`, never `abc`.
	ETag string
	// ScheduleTag is the stored scheduling tag, empty when the server does not
	// report one (most objects are not invitations).
	ScheduleTag string
}

// Cond makes a write conditional. IfNoneMatch wins over IfMatch when both are
// set, because "create only if absent" is the stricter intent.
type Cond struct {
	IfNoneMatch bool
	IfMatch     string
}

// Client talks to one CalDAV account. It is safe for concurrent use.
type Client struct {
	cfg  Config
	http *http.Client

	mu   sync.RWMutex
	base *url.URL // scheme, host and endpoint path; survives shard moves
}

// New builds a client for cfg.
//
// One http.Client with one Transport serves the whole client: connections are
// kept alive between calls, so a Client is built once per connection and reused
// for every request, never built per request.
func New(cfg Config) (*Client, error) {
	base, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	cfg.Endpoint = base.String()

	return &Client{
		cfg:  cfg,
		base: base,
		http: &http.Client{
			Transport: newTransport(),
			Timeout:   requestTimeout,
			// Redirects are followed by Client.do so the request keeps its
			// method, body and credentials; net/http would rewrite a PROPFIND
			// into a GET and drop the Authorization header across hosts.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Origin returns the scheme and host the client currently talks to. It is the
// configured origin until the server redirects elsewhere (an iCloud shard).
func (c *Client) Origin() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.base.Scheme + "://" + c.base.Host
}

// ListObjects PROPFINDs one collection with Depth: 1 and returns its objects.
// The collection itself and nested collections are skipped. Objects come back
// in the order the server reported them.
func (c *Client) ListObjects(ctx context.Context, path string) ([]Object, error) {
	if path == "" {
		return nil, fmt.Errorf("caldavkit: list objects requires a collection path")
	}
	ms, err := c.propfind(ctx, path, depthChildren, "d:getetag", "d:resourcetype", "c:schedule-tag")
	if err != nil {
		return nil, fmt.Errorf("caldavkit: list objects %s: %w", path, err)
	}

	objects := make([]Object, 0, len(ms.Responses))
	for _, response := range ms.Responses {
		if response.Href == "" {
			continue
		}
		props := propsOf(response)
		if samePath(response.Href, path) {
			continue // the collection itself
		}
		if props.ResourceType != nil && props.ResourceType.Collection != nil {
			continue // a nested collection, not an object
		}
		if strings.HasSuffix(response.Href, "/") {
			continue // never a calendar object, whatever the server says
		}
		objects = append(objects, Object{
			Href:        response.Href,
			ETag:        props.GetETag,
			ScheduleTag: props.ScheduleTag,
		})
	}
	return objects, nil
}

// GetObject reads the raw bytes of one calendar object and its raw ETag.
func (c *Client) GetObject(ctx context.Context, href string) ([]byte, string, error) {
	if href == "" {
		return nil, "", fmt.Errorf("caldavkit: get object requires an href")
	}
	resp, err := c.do(ctx, newRequestSpec(http.MethodGet, href, nil))
	if err != nil {
		return nil, "", fmt.Errorf("caldavkit: get object %s: %w", href, err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return nil, "", fmt.Errorf("caldavkit: get object %s: %w", href, statusError(resp))
	}
	// Read one byte past the limit: that byte is what tells a body at the
	// limit apart from a body over it without buffering the whole thing.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxObjectBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("caldavkit: get object %s: read body: %w", href, err)
	}
	if int64(len(data)) > maxObjectBytes {
		return nil, "", fmt.Errorf("caldavkit: get object %s: object exceeds the %d byte limit", href, maxObjectBytes)
	}
	return data, resp.Header.Get("ETag"), nil
}

// PutObject writes body at href and returns the ETag of the stored object, raw,
// or "" when the server sent none. cond decides the conditional header: no
// header at all when cond is its zero value.
func (c *Client) PutObject(ctx context.Context, href string, body []byte, cond Cond) (string, error) {
	if href == "" {
		return "", fmt.Errorf("caldavkit: put object requires an href")
	}
	spec := newRequestSpec(http.MethodPut, href, body)
	spec.header.Set("Content-Type", calendarMIMEType)
	switch {
	case cond.IfNoneMatch:
		spec.header.Set("If-None-Match", "*")
	case cond.IfMatch != "":
		spec.header.Set("If-Match", cond.IfMatch)
	}

	resp, err := c.do(ctx, spec)
	if err != nil {
		return "", fmt.Errorf("caldavkit: put object %s: %w", href, err)
	}
	defer drain(resp)
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("caldavkit: put object %s: %w", href, statusError(resp))
	}
	return resp.Header.Get("ETag"), nil
}

// DeleteObject removes one calendar object. A 404 counts as success: the object
// a mirror wanted gone is gone.
func (c *Client) DeleteObject(ctx context.Context, href string) error {
	if href == "" {
		return fmt.Errorf("caldavkit: delete object requires an href")
	}
	resp, err := c.do(ctx, newRequestSpec(http.MethodDelete, href, nil))
	if err != nil {
		return fmt.Errorf("caldavkit: delete object %s: %w", href, err)
	}
	defer drain(resp)
	if resp.StatusCode == http.StatusNotFound || isSuccess(resp.StatusCode) {
		return nil
	}
	return fmt.Errorf("caldavkit: delete object %s: %w", href, statusError(resp))
}

// requestSpec is one HTTP call, replayable for redirects.
type requestSpec struct {
	method string
	href   string
	header http.Header
	body   []byte
}

func newRequestSpec(method, href string, body []byte) requestSpec {
	return requestSpec{method: method, href: href, header: make(http.Header), body: body}
}

// do performs spec, retrying transient server failures.
//
// Only the status class decides whether a request is repeated (see
// retryableStatus); a transport error is returned at once, because a dead DNS
// name or a refused connection is not something a second try fixes. Every
// request is replayable: the body is a byte slice and redirects are followed by
// doOnce, so a retry starts from the same spec.
func (c *Client) do(ctx context.Context, spec requestSpec) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := c.doOnce(ctx, spec)
		if err != nil {
			return nil, err
		}
		if attempt >= retryAttempts || !retryableStatus(resp.StatusCode) {
			return resp, nil
		}
		// The failed response must give its connection back before the next
		// attempt: drain and close it, never leak the body.
		drain(resp)
		if err := retrySleep(ctx, retryDelay(attempt)); err != nil {
			return nil, err
		}
	}
}

// doOnce performs spec once, following redirects itself.
//
// Replaying rather than letting net/http redirect keeps two CalDAV-relevant
// things intact: the method and body (net/http turns a redirected non-GET into a
// GET) and Authorization (net/http strips it when the host changes, which is
// exactly the iCloud shard move). Each hop also records the new origin.
func (c *Client) doOnce(ctx context.Context, spec requestSpec) (*http.Response, error) {
	target, err := c.resolve(spec.href)
	if err != nil {
		return nil, err
	}

	for hop := 0; ; hop++ {
		var body io.Reader
		if spec.body != nil {
			body = bytes.NewReader(spec.body)
		}
		req, err := http.NewRequestWithContext(ctx, spec.method, target.String(), body)
		if err != nil {
			return nil, err
		}
		for name, values := range spec.header {
			req.Header[name] = append([]string(nil), values...)
		}
		if c.cfg.Username != "" || c.cfg.Password != "" {
			req.SetBasicAuth(c.cfg.Username, c.cfg.Password)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if !isRedirect(resp.StatusCode) {
			return resp, nil
		}

		location, locErr := resp.Location()
		drain(resp)
		if locErr != nil {
			return nil, fmt.Errorf("redirect without a usable Location: %w", locErr)
		}
		if hop >= maxRedirects {
			return nil, fmt.Errorf("gave up after %d redirects", maxRedirects)
		}
		// Replaying the request means the credentials follow the redirect, so a
		// downgrade to plain HTTP would put the account password on the wire.
		if location.Scheme != "http" && location.Scheme != "https" {
			return nil, fmt.Errorf("redirect to unsupported scheme %q", location.Scheme)
		}
		if target.Scheme == "https" && location.Scheme == "http" {
			return nil, fmt.Errorf("refusing to follow a redirect from https to http: the credentials would travel in clear text")
		}
		c.setOrigin(location)
		target = location
	}
}

// retryableStatus reports whether a status is transient: any 5xx and 429 Too
// Many Requests. Other 4xx answers are final: a 403 or 412 is a decision, not a
// hiccup, and replaying it only repeats the same refusal.
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code <= 599)
}

// retryDelay returns the pause before the retry that follows attempt, with
// jitter added so parallel clients do not wake up together.
func retryDelay(attempt int) time.Duration {
	if attempt < 1 || len(retryBackoff) == 0 {
		return 0
	}
	index := attempt - 1
	if index >= len(retryBackoff) {
		index = len(retryBackoff) - 1
	}
	base := retryBackoff[index]
	if base <= 0 || retryJitter <= 0 {
		return base
	}
	return base + time.Duration(rand.Float64()*retryJitter*float64(base))
}

// sleepFor waits d or until ctx is done, whichever comes first.
func sleepFor(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// propfind sends a PROPFIND for props and parses the multistatus answer.
func (c *Client) propfind(ctx context.Context, href, depth string, props ...string) (*davMultistatus, error) {
	spec := newRequestSpec(methodPropfind, href, []byte(propfindXML(props...)))
	spec.header.Set("Content-Type", "application/xml; charset=utf-8")
	spec.header.Set("Depth", depth)

	resp, err := c.do(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, statusError(resp)
	}

	var ms davMultistatus
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil {
		// A 207 that breaks mid-way is not a shorter listing: report it as
		// incomplete so the caller cannot mistake the parsed prefix for all of
		// the server's answer.
		return nil, &IncompleteListingError{Href: href, Count: len(ms.Responses), Err: fmt.Errorf("parse multistatus: %w", err)}
	}
	for i, response := range ms.Responses {
		if reason := incompleteResponse(response); reason != "" {
			return nil, &IncompleteListingError{Href: href, Count: i, Err: errors.New(reason)}
		}
	}
	return &ms, nil
}

// resolve turns an href into an absolute URL: an absolute href is used as it
// is, a path is resolved against the current (possibly moved) origin.
func (c *Client) resolve(href string) (*url.URL, error) {
	if href == "" {
		return nil, fmt.Errorf("empty href")
	}
	ref, err := url.Parse(href)
	if err != nil {
		return nil, fmt.Errorf("invalid href: %w", err)
	}
	if ref.IsAbs() {
		if ref.Scheme != "http" && ref.Scheme != "https" {
			return nil, fmt.Errorf("unsupported href scheme %q", ref.Scheme)
		}
		return ref, nil
	}
	c.mu.RLock()
	base := *c.base
	c.mu.RUnlock()
	return base.ResolveReference(ref), nil
}

// setOrigin records where the server wants us to talk from now on. The endpoint
// path is kept: every href the client sends afterwards is an absolute path.
func (c *Client) setOrigin(location *url.URL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.base.Scheme = location.Scheme
	c.base.Host = location.Host
}

// parseEndpoint validates and normalizes the configured endpoint.
//
// Error messages stay generic on purpose: a malformed endpoint is echoed by
// url.Parse, and an endpoint may carry a password in its user info.
func parseEndpoint(endpoint string) (*url.URL, error) {
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" {
		return nil, fmt.Errorf("caldavkit: endpoint is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("caldavkit: endpoint is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("caldavkit: endpoint must be an absolute http or https URL")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("caldavkit: endpoint has no host")
	}
	if u.User != nil {
		return nil, fmt.Errorf("caldavkit: endpoint must not carry user info; use Config.Username and Config.Password")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("caldavkit: endpoint must not carry a query or fragment")
	}
	// A collection URL ends in "/": without it a relative href would resolve
	// against the parent instead of the endpoint.
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
		u.RawPath = ""
	}
	return u, nil
}

// newTransport mirrors http.DefaultTransport but owns its connection pool, so
// one Client keeps its connections and never mutates the package default.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// propfindXML builds the request body asking for the given prefixed properties.
func propfindXML(props ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString("\n")
	b.WriteString(`<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`)
	b.WriteString("<d:prop>")
	for _, prop := range props {
		b.WriteString("<")
		b.WriteString(prop)
		b.WriteString("/>")
	}
	b.WriteString("</d:prop></d:propfind>")
	return b.String()
}

// davMultistatus is a parsed 207 Multi-Status answer.
type davMultistatus struct {
	// XMLName pins the document root. Without it encoding/xml ignores the root
	// element name, so an HTML proxy page or a bare <response> root decodes to
	// zero Responses without an error — indistinguishable from an empty
	// calendar, and an empty target listing must never be assumed.
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href     string        `xml:"href"`
	Status   string        `xml:"status"`
	Propstat []davPropstat `xml:"propstat"`
}

// incompleteResponse reports why a <response> from a 207 cannot be trusted, or
// "" when it is complete.
//
// A response without an href names no resource; one with no status and no
// properties describes nothing; and a whole-resource failure status (the
// server's own "HTTP/1.1 403 Forbidden" line, next to the href) says the server
// could not tell us about that resource. A non-2xx <propstat> is different: it
// is a normal "this property is absent" answer, not a broken listing.
func incompleteResponse(response davResponse) string {
	href := strings.TrimSpace(response.Href)
	if href == "" {
		return "a response carries no href"
	}
	status := strings.TrimSpace(response.Status)
	switch {
	case status != "":
		if !statusIsOK(status) {
			return fmt.Sprintf("response for %s reports %s", href, status)
		}
	case len(response.Propstat) == 0:
		return fmt.Sprintf("response for %s carries neither a status nor properties", href)
	}
	return ""
}

type davPropstat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

type davProp struct {
	ResourceType         *davResourceType `xml:"resourcetype"`
	GetETag              string           `xml:"getetag"`
	ScheduleTag          string           `xml:"schedule-tag"`
	DisplayName          string           `xml:"displayname"`
	CurrentUserPrincipal *davHref         `xml:"current-user-principal"`
	CalendarHomeSet      *davHref         `xml:"calendar-home-set"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
	Calendar   *struct{} `xml:"calendar"`
}

type davHref struct {
	Href string `xml:"href"`
}

// propsOf merges the properties that arrived with a successful status.
//
// Servers split properties over several <propstat> elements (Yandex sends the
// etag and the calendar data apart) and report a missing property as a 404
// propstat. A property behind a 404 is absent, not empty, and must not mask a
// value from another propstat.
func propsOf(response davResponse) davProp {
	var props davProp
	for _, propstat := range response.Propstat {
		if !statusIsOK(propstat.Status) {
			continue
		}
		mergeProps(&props, propstat.Prop)
	}
	return props
}

// mergeProps copies the properties present in src into dst. Zero values count
// as absent: every property caldavkit reads is a non-empty string or a pointer
// the decoder allocates only when the element is there.
func mergeProps(dst *davProp, src davProp) {
	if src.ResourceType != nil {
		dst.ResourceType = src.ResourceType
	}
	if src.GetETag != "" {
		dst.GetETag = src.GetETag
	}
	if src.ScheduleTag != "" {
		dst.ScheduleTag = src.ScheduleTag
	}
	if src.DisplayName != "" {
		dst.DisplayName = src.DisplayName
	}
	if src.CurrentUserPrincipal != nil {
		dst.CurrentUserPrincipal = src.CurrentUserPrincipal
	}
	if src.CalendarHomeSet != nil {
		dst.CalendarHomeSet = src.CalendarHomeSet
	}
}

// statusIsOK reports whether a DAV status line ("HTTP/1.1 200 OK") is 2xx.
func statusIsOK(status string) bool {
	for _, field := range strings.Fields(status) {
		var code int
		if _, err := fmt.Sscanf(field, "%d", &code); err == nil {
			return code >= 200 && code < 300
		}
	}
	return false
}

// isSuccess reports whether an HTTP status code is 2xx.
func isSuccess(code int) bool {
	return code >= 200 && code < 300
}

// isRedirect reports whether the client should replay the request at Location.
// 303 is not followed: it changes the semantics to GET, which is never what a
// CalDAV request wants.
func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// drain reads a bounded amount of a response body and closes it, so the
// connection can return to the idle pool instead of being torn down.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// pathOf returns the decoded path of an href, which may be a path or an
// absolute URL.
func pathOf(href string) string {
	u, err := url.Parse(href)
	if err != nil {
		return href
	}
	decoded, err := url.PathUnescape(u.Path)
	if err != nil {
		return u.Path
	}
	return decoded
}

// samePath reports whether two hrefs name the same resource, ignoring the
// trailing slash and the difference between a path and an absolute URL.
func samePath(a, b string) bool {
	return strings.TrimSuffix(pathOf(a), "/") == strings.TrimSuffix(pathOf(b), "/")
}
