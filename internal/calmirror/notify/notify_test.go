package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

// silence returns a logger that swallows everything, so a test asserts on the
// requests a notifier made instead of on log noise.
func silence() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// captured is one request a stub server received.
type captured struct {
	Method      string
	Path        string
	ContentType string
	Body        string
}

// stub is an httptest server that remembers what it was sent. Tests use it
// instead of a real webhook or heartbeat service: the contract with the network
// is the request itself.
type stub struct {
	Server   *httptest.Server
	mu       sync.Mutex
	requests []captured
}

func newStub(t *testing.T) *stub {
	t.Helper()
	s := &stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, captured{
			Method:      r.Method,
			Path:        r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			Body:        string(body),
		})
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Server.Close)
	return s
}

func (s *stub) hits() []captured {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]captured(nil), s.requests...)
}

// texts decodes the "text" field of every webhook the stub received, and fails
// the test for a payload that is not the small {"text": "..."} the services
// accept.
func (s *stub) texts(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, req := range s.hits() {
		var payload map[string]string
		if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
			t.Fatalf("webhook body %q is not JSON: %v", req.Body, err)
		}
		text, ok := payload["text"]
		if !ok {
			t.Fatalf("webhook body %q has no text field", req.Body)
		}
		if len(payload) != 1 {
			t.Fatalf("webhook body %q carries more than text: %v", req.Body, payload)
		}
		out = append(out, text)
	}
	return out
}

// TestNotifiesOnlyOnTransition is the core promise: three failing runs produce
// one message, not three, and the first success after them produces exactly one
// more — the recovery. A failure streak that never reaches the threshold is
// silent, and a success after a silent failure says nothing either.
func TestNotifiesOnlyOnTransition(t *testing.T) {
	hook, beat := newStub(t), newStub(t)

	n := New(hook.Server.URL+"/hook", beat.Server.URL+"/beat")
	n.Log = silence()

	ctx := context.Background()
	st := &status.RuleStatus{}

	// Two failures are below the default threshold of three: silence.
	for streak := 1; streak <= 2; streak++ {
		st.FailStreak = streak
		n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	}
	if got := len(hook.hits()); got != 0 {
		t.Fatalf("webhook sent %d times before the streak reached the threshold, want 0", got)
	}

	// The third failure is the transition: exactly one message, and the status
	// records that it was sent.
	st.FailStreak = 3
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("after the third failure webhook sent %d times, want 1", got)
	}
	if st.Notified != "fail" {
		t.Fatalf("Notified = %q after the failure message, want \"fail\"", st.Notified)
	}

	// A fourth failure repeats nothing.
	st.FailStreak = 4
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("after the fourth failure webhook sent %d times, want still 1", got)
	}

	// A failing run is never a recovery. Raising after_failures between runs puts
	// a still-failing streak below the threshold; only a zero streak means the
	// run succeeded.
	n.AfterFailures = 10
	st.FailStreak = 5
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("a failing run below a raised threshold sent %d messages in total, want still 1", got)
	}
	if st.Notified != "fail" {
		t.Fatalf("Notified = %q after a failing run, want it to stay \"fail\"", st.Notified)
	}

	// The first success after the failure is the recovery: one more message.
	st.FailStreak = 0
	n.OnRun(ctx, "work-to-family", engine.Result{}, false, st)
	if got := len(hook.hits()); got != 2 {
		t.Fatalf("after the recovery webhook sent %d times, want 2", got)
	}
	if st.Notified != "ok" {
		t.Fatalf("Notified = %q after the recovery message, want \"ok\"", st.Notified)
	}

	// Another success is not a transition.
	n.OnRun(ctx, "work-to-family", engine.Result{}, false, st)
	if got := len(hook.hits()); got != 2 {
		t.Fatalf("a second success sent %d messages in total, want still 2", got)
	}

	for _, req := range hook.hits() {
		if req.Method != http.MethodPost {
			t.Errorf("webhook method = %s, want POST", req.Method)
		}
		if req.Path != "/hook" {
			t.Errorf("webhook path = %s, want /hook", req.Path)
		}
		if ct := req.ContentType; !strings.HasPrefix(ct, "application/json") {
			t.Errorf("webhook Content-Type = %q, want application/json", ct)
		}
	}
	texts := hook.texts(t)
	// The message names the rule and the count, and never a secret or an event
	// title: an operator reads it on a phone.
	if !strings.Contains(texts[0], "work-to-family") {
		t.Errorf("failure message %q does not name the rule", texts[0])
	}
	if !strings.Contains(texts[0], "3") {
		t.Errorf("failure message %q does not mention how many runs failed", texts[0])
	}
	if !strings.Contains(texts[1], "work-to-family") {
		t.Errorf("recovery message %q does not name the rule", texts[1])
	}

	// OnRun is about telling a human; the deadman is the scheduler's business
	// after a successful run, so not one message above touched it.
	if got := len(beat.hits()); got != 0 {
		t.Errorf("OnRun pinged the heartbeat %d times, want 0", got)
	}
}

// TestFailedRunDoesNotPostRecovery covers the stale row: a run can fail before
// the engine writes status — ErrAlreadyRunning, a state-load error — so the row
// the notifier reads still says a failure was announced and the streak is zero.
// That is what a success after an announced failure looks like, so the caller's
// failure flag, not the row alone, must decide that this is not a recovery.
func TestFailedRunDoesNotPostRecovery(t *testing.T) {
	hook := newStub(t)
	n := New(hook.Server.URL+"/hook", "")
	n.Log = silence()

	st := &status.RuleStatus{FailStreak: 0, Notified: "fail"}
	n.OnRun(context.Background(), "work-to-family", engine.Result{}, true, st)

	if got := len(hook.hits()); got != 0 {
		t.Fatalf("a failed run with a stale row sent %d messages, want none", got)
	}
	if st.Notified != "fail" {
		t.Fatalf("Notified = %q after a failed run, want the marker left as \"fail\"", st.Notified)
	}
}

// TestNoPingWhenNoEnabledRules pins the deadman's gate: with nothing to mirror
// the process is healthy by definition, so the heartbeat is not pinged. The
// package does not read the store, so the caller passes the count it knows.
func TestNoPingWhenNoEnabledRules(t *testing.T) {
	beat := newStub(t)
	n := New("", beat.Server.URL+"/beat")
	n.Log = silence()

	ctx := context.Background()
	if err := n.PingAfterRun(ctx, 0); err != nil {
		t.Fatalf("PingAfterRun with no enabled rules returned %v, want nil", err)
	}
	if got := len(beat.hits()); got != 0 {
		t.Fatalf("heartbeat pinged %d times with no enabled rules, want 0", got)
	}

	// One enabled rule after a successful run: the ping happens.
	if err := n.PingAfterRun(ctx, 1); err != nil {
		t.Fatalf("PingAfterRun with one enabled rule returned %v, want nil", err)
	}
	hits := beat.hits()
	if len(hits) != 1 {
		t.Fatalf("heartbeat pinged %d times with one enabled rule, want 1", len(hits))
	}
	if hits[0].Method != http.MethodGet {
		t.Errorf("heartbeat method = %s, want GET", hits[0].Method)
	}
	if hits[0].Path != "/beat" {
		t.Errorf("heartbeat path = %s, want /beat", hits[0].Path)
	}

	// A notifier without a heartbeat URL is a no-op, not an error: the feature
	// is simply off.
	if err := New("", "").Ping(ctx); err != nil {
		t.Fatalf("Ping without a heartbeat URL returned %v, want nil", err)
	}
}

// TestSuppressedThreeTimesNotifies checks the third consecutive run that held
// deletions back. The first two are the guard working as designed; the third is
// the signal that the source may be broken, and it is sent once.
func TestSuppressedThreeTimesNotifies(t *testing.T) {
	hook := newStub(t)
	n := New(hook.Server.URL+"/hook", "")
	n.Log = silence()

	ctx := context.Background()
	st := &status.RuleStatus{}
	res := engine.Result{Suppressed: []status.Suppression{{Reason: "source-empty", Count: 7}}}

	for runs := 1; runs <= 3; runs++ {
		st.SuppressedRuns = runs
		n.OnRun(ctx, "work-to-family", res, false, st)
	}
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("three suppressed runs sent %d messages, want 1", got)
	}
	text := hook.texts(t)[0]
	if !strings.Contains(text, "work-to-family") {
		t.Errorf("suppression message %q does not name the rule", text)
	}
	if !strings.Contains(text, "7") {
		t.Errorf("suppression message %q does not count the objects held back", text)
	}

	// The fourth suppressed run is past the signal: no repeat.
	st.SuppressedRuns = 4
	n.OnRun(ctx, "work-to-family", res, false, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("a fourth suppressed run sent %d messages in total, want still 1", got)
	}
}

// TestRepairedFiresOncePerRun covers the event notification: a copy edited
// outside the mirror has been restored. It fires for the run that repaired
// something, not for runs that did not, and a later repair is worth saying
// again.
func TestRepairedFiresOncePerRun(t *testing.T) {
	hook := newStub(t)
	n := New(hook.Server.URL+"/hook", "")
	n.Log = silence()

	ctx := context.Background()
	st := &status.RuleStatus{}

	n.OnRun(ctx, "work-to-family", engine.Result{Counters: status.Counters{Repaired: 2}}, false, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("a run that repaired two copies sent %d messages, want 1", got)
	}
	if text := hook.texts(t)[0]; !strings.Contains(text, "2") {
		t.Errorf("repair message %q does not count the repaired copies", text)
	}

	// A quiet run says nothing.
	n.OnRun(ctx, "work-to-family", engine.Result{}, false, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("a run without repairs sent %d messages in total, want still 1", got)
	}

	// A later repair is a new event.
	n.OnRun(ctx, "work-to-family", engine.Result{Counters: status.Counters{Repaired: 1}}, false, st)
	if got := len(hook.hits()); got != 2 {
		t.Fatalf("a later repair sent %d messages in total, want 2", got)
	}
}

// TestAfterFailuresIsConfigurable guards the threshold against being baked in:
// the config carries notify.after_failures and an operator may lower it.
func TestAfterFailuresIsConfigurable(t *testing.T) {
	hook := newStub(t)
	n := New(hook.Server.URL+"/hook", "")
	n.Log = silence()
	n.AfterFailures = 2

	ctx := context.Background()
	st := &status.RuleStatus{FailStreak: 1}
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if got := len(hook.hits()); got != 0 {
		t.Fatalf("one failure with after_failures=2 sent %d messages, want 0", got)
	}
	st.FailStreak = 2
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if got := len(hook.hits()); got != 1 {
		t.Fatalf("two failures with after_failures=2 sent %d messages, want 1", got)
	}
}

// TestFailedWebhookDoesNotFailTheRun is the promise that notifications are
// best-effort: a webhook that answers 500 or is not there at all never becomes
// an error of the run, never a panic, and never marks the transition as told.
func TestFailedWebhookDoesNotFailTheRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	n := New(srv.URL, "")
	n.Log = silence()
	st := &status.RuleStatus{FailStreak: 3}
	n.OnRun(context.Background(), "work-to-family", engine.Result{}, true, st) // must not panic

	// Nothing was delivered, so nothing was announced: Notified stays untouched.
	if st.Notified != "" {
		t.Fatalf("Notified = %q after the webhook failed, want it left empty", st.Notified)
	}

	// And a later success is not a recovery, because no failure was ever
	// announced: the operator must not be told that an outage nobody heard about
	// is over.
	st.FailStreak = 0
	n.OnRun(context.Background(), "work-to-family", engine.Result{}, false, st)
	if st.Notified != "" {
		t.Fatalf("Notified = %q after an unannounced failure and a success, want it left empty", st.Notified)
	}

	// A heartbeat that is unreachable is reported to the caller, which decides
	// whether that is worth logging.
	if err := New("", srv.URL).Ping(context.Background()); err == nil {
		t.Fatal("Ping against a 500 heartbeat returned nil, want an error")
	}
}

// TestFailedDeliveryIsRetriedNextRun covers the lost-alert case: the webhook is
// down exactly on the threshold run. The failure message must not be swallowed —
// the next failing run repeats it, and only an accepted delivery marks it as
// told.
func TestFailedDeliveryIsRetriedNextRun(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			http.Error(w, "down for maintenance", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	n := New(srv.URL+"/hook", "")
	n.Log = silence()
	ctx := context.Background()
	st := &status.RuleStatus{FailStreak: 3}

	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	if st.Notified != "" {
		t.Fatalf("Notified = %q after a rejected delivery, want it left empty", st.Notified)
	}

	// The next failing run retries the same transition and this time it lands.
	st.FailStreak = 4
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)

	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 2 {
		t.Fatalf("webhook was called %d times, want the failure to be retried once (2)", got)
	}
	if st.Notified != "fail" {
		t.Fatalf("Notified = %q after the retry was accepted, want \"fail\"", st.Notified)
	}

	// Once it landed, the following failure is silent again.
	st.FailStreak = 5
	n.OnRun(ctx, "work-to-family", engine.Result{}, true, st)
	mu.Lock()
	got = attempts
	mu.Unlock()
	if got != 2 {
		t.Fatalf("webhook was called %d times after the message landed, want still 2", got)
	}

	// A recovery that cannot be delivered is retried by the next success, so the
	// marker does not announce an end nobody heard either.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	webhook := closed.URL
	t.Cleanup(closed.Close)
	failing := New(webhook, "")
	failing.Log = silence()
	recovered := &status.RuleStatus{FailStreak: 0, Notified: "fail"}
	failing.OnRun(ctx, "work-to-family", engine.Result{}, false, recovered)
	if recovered.Notified != "fail" {
		t.Fatalf("Notified = %q after an undelivered recovery, want it to stay \"fail\"", recovered.Notified)
	}
}

// TestFailureLogHidesWebhookSecret is about the live web page: the webhook URL
// is a credential (an ntfy topic, a bot token), and every error this package
// logs is shown there. Log and error text may name the host, never the path or
// the query.
func TestFailureLogHidesWebhookSecret(t *testing.T) {
	const secret = "sekrit-topic-a1b2c3"
	const secretPath = "/hook/"

	// The host alone is safe to name; the test derives it from the stub instead
	// of hardcoding a port.
	host := func(raw string) string { return strings.TrimPrefix(raw, "http://") }

	// 1. The service answers 500: the error names scheme and host only.
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	t.Cleanup(rejecting.Close)
	rejectingURL := rejecting.URL + secretPath + secret

	var rejectedLog strings.Builder
	n := New(rejectingURL, "")
	n.Log = slog.New(slog.NewTextHandler(&rejectedLog, nil))
	cfg := &status.RuleStatus{FailStreak: 3}
	n.OnRun(context.Background(), "work-to-family", engine.Result{}, true, cfg)

	logged := rejectedLog.String()
	if !strings.Contains(logged, host(rejecting.URL)) {
		t.Errorf("log %q does not name the host, so an operator cannot tell where the webhook goes", logged)
	}
	if strings.Contains(logged, secret) {
		t.Errorf("log %q leaks the webhook token", logged)
	}
	if strings.Contains(logged, secretPath) {
		t.Errorf("log %q leaks the webhook path", logged)
	}

	// 2. The service is unreachable: net/http wraps the full URL in its error,
	// and that wrapper must be stripped before the message is logged.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL + secretPath + secret
	dead.Close()

	var deadLog strings.Builder
	unreachable := New(deadURL, "")
	unreachable.Log = slog.New(slog.NewTextHandler(&deadLog, nil))
	unreachable.OnRun(context.Background(), "work-to-family", engine.Result{}, true, &status.RuleStatus{FailStreak: 3})

	logged = deadLog.String()
	if !strings.Contains(logged, host(dead.URL)) {
		t.Errorf("log %q does not name the host of the unreachable webhook", logged)
	}
	if strings.Contains(logged, secret) {
		t.Errorf("log %q leaks the webhook token", logged)
	}
	if strings.Contains(logged, secretPath) {
		t.Errorf("log %q leaks the webhook path", logged)
	}

	// 3. Ping returns its error to the caller, which may log it or render it in
	// the admin page: the heartbeat URL is a secret too.
	err := New("", deadURL).Ping(context.Background())
	if err == nil {
		t.Fatal("Ping against an unreachable heartbeat returned nil, want an error")
	}
	if !strings.Contains(err.Error(), host(dead.URL)) {
		t.Errorf("Ping error %q does not name the host", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), secretPath) {
		t.Errorf("Ping error %q leaks the heartbeat URL", err)
	}
}

// TestWebhookDisabledSendsNothing covers the empty-URL configuration: a mirror
// that has no phone number to tell anything still runs.
func TestWebhookDisabledSendsNothing(t *testing.T) {
	beat := newStub(t)
	n := New("", beat.Server.URL)
	n.Log = silence()

	st := &status.RuleStatus{FailStreak: 9, SuppressedRuns: 3}
	n.OnRun(context.Background(), "work-to-family", engine.Result{
		Counters:   status.Counters{Repaired: 1},
		Suppressed: []status.Suppression{{Reason: "source-empty", Count: 1}},
	}, true, st)

	if got := len(beat.hits()); got != 0 {
		t.Fatalf("a notifier without a webhook made %d requests, want 0", got)
	}
	if st.Notified != "" {
		t.Fatalf("Notified = %q with notifications off, want it untouched", st.Notified)
	}
}
