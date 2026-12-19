// Package notify tells a human when a mirror changes state, and pings a
// deadman switch while it works.
//
// It is deliberately dumb: the caller records the run in status.RuleStatus and
// then hands both the result and the status row here, so this package never
// reads the store, never opens the mirror and never touches a calendar. It only
// decides whether what just happened is worth a message.
//
// # What is worth a message
//
// Only transitions, not states:
//
//   - ok → fail, once the fail streak reaches AfterFailures (three by default);
//   - fail → ok, on the first successful run after an announced failure;
//   - the third consecutive run held back by a deletion guard — the guard
//     working as designed, but three in a row usually means the source is
//     broken;
//   - a run that repaired copies somebody edited in the target calendar.
//
// A run that failed is never the run that announces a recovery, even when the
// status row it left behind is stale: see OnRun's failed argument.
//
// A run that changed nothing and failed no threshold says nothing, so a mirror
// that is down for a day sends one message, not two thousand.
//
// RuleStatus.Notified is how the caller's status file remembers what was
// already said: "fail" while a failure has been announced, "ok" after the
// recovery. It is written only once the service has accepted the message (a 2xx
// answer): a webhook that was down on the threshold run would otherwise lose the
// one message that matters and spend the rest of the outage silent, and the
// recovery would announce that things are fine again for an outage nobody heard
// about.
//
// # What never leaves the process
//
// The webhook and heartbeat URLs are credentials: an ntfy topic name, a Telegram
// bot token, a healthchecks.io UUID. A log line ends up in the web page and in
// pasted bug reports, so a failed delivery names the scheme and host only — the
// path and the query are never formatted into an error or a log message, and a
// transport error is unwrapped past its *url.Error for the same reason.
//
// # Secrets and content
//
// The payload is the small {"text": "..."} that ntfy and Telegram bots accept.
// The text names the rule, counts and the last success time. It carries no
// credentials, no hrefs and no event titles: a notification lands on a phone
// and on somebody else's push server, and the mirror's job is to be boring.
//
// A delivery failure is never a failure of the run: OnRun logs it and returns,
// because a mirror that stops mirroring because a webhook is down would be a
// worse mirror.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

const (
	// DefaultAfterFailures is how many failed runs in a row are tolerated before
	// a human is told. It matches notify.after_failures in the config file; a
	// Notifier's AfterFailures overrides it.
	DefaultAfterFailures = 3

	// SuppressedRunsAlarm is the number of consecutive runs whose deletions were
	// held back that counts as news. One or two is the guard doing its job.
	SuppressedRunsAlarm = 3

	// requestTimeout bounds one webhook or heartbeat call. A hung peer must not
	// hold a run's goroutine, but a slow free service gets a fair chance.
	requestTimeout = 10 * time.Second

	// notifiedFail and notifiedOK are the values RuleStatus.Notified carries. They
	// are strings in the status file, so an operator can read them with jq.
	notifiedFail = "fail"
	notifiedOK   = "ok"
)

// Notifier sends transition messages to one webhook and pings one heartbeat
// URL. Empty URLs disable the respective feature: a notifier with no webhook
// sends nothing, and one with no heartbeat URL pings nothing. Both are ordinary
// configurations, not errors.
//
// A Notifier is safe for concurrent use: OnRun may be called from the
// goroutine of every rule at once, and Ping from the scheduler. AfterFailures
// and Log are read-only once the notifier is handed out.
type Notifier struct {
	webhookURL   string
	heartbeatURL string

	// AfterFailures is the fail streak that turns silence into a message. Zero
	// or negative means DefaultAfterFailures.
	AfterFailures int

	// Log receives what a human would have seen: a webhook that could not be
	// delivered. A nil Log means slog.Default(), the process log.
	Log *slog.Logger

	client *http.Client
}

// New builds a Notifier for the configured endpoints. An empty string disables
// that endpoint: no webhook means no messages, no heartbeat URL means no pings.
func New(webhookURL, heartbeatURL string) *Notifier {
	return &Notifier{
		webhookURL:    strings.TrimSpace(webhookURL),
		heartbeatURL:  strings.TrimSpace(heartbeatURL),
		AfterFailures: DefaultAfterFailures,
		client:        &http.Client{Timeout: requestTimeout},
	}
}

// OnRun decides what, if anything, one finished run is worth announcing, sends
// it, and records what was announced in st.Notified. It never returns an error:
// a notification is a courtesy of the mirror, not a step of it, so a webhook
// that is down logs and is forgotten.
//
// st is the row the caller is about to save: OnRun reads FailStreak and
// SuppressedRuns from it and writes Notified. It is not safe to share one
// *RuleStatus between two concurrent runs of the same rule, which the engine
// already prevents with its per-rule lock.
//
// failed says whether the run that just finished failed. It is not inferred
// from st: a run can fail before the engine writes status — ErrAlreadyRunning, a
// state-load error — so the row still describes the previous run, and the
// recovery arm would read a stale zero streak as good news. A failed run never
// announces a recovery; it announces nothing beyond a failure that reached the
// threshold.
//
// At most one message is sent per run, in this order of importance: a failure
// becoming known, a recovery, the third suppressed run, a repair. A run that
// failed and also repaired something is one message: the failure is the news.
//
// Notified is written only when the message was delivered. A run that could not
// deliver leaves the marker as it was, so the next run repeats the failure
// instead of losing it, and a recovery that could not be delivered is retried by
// the next success.
//
// With no webhook URL configured OnRun does nothing at all, st.Notified
// included: turning notifications on later should still announce the first
// failure that reaches the threshold, not start in the middle of an outage.
func (n *Notifier) OnRun(ctx context.Context, ruleID string, res engine.Result, failed bool, st *status.RuleStatus) {
	if n.webhookURL == "" || st == nil {
		return
	}

	text, notified := n.decide(ruleID, res, failed, st)
	if text == "" {
		return
	}
	if err := n.post(ctx, text); err != nil {
		// The message is not lost: Notified is left as it was, so the next run of
		// this rule describes the same transition again.
		n.logger().Warn("calmirror: notification could not be delivered",
			"rule", ruleID, "err", err)
		return
	}
	if notified != "" {
		st.Notified = notified
	}
}

// Ping pings the heartbeat URL, the deadman switch: the absence of a ping for
// longer than heartbeat_grace is the alarm. It is called after a successful run,
// and its error is for the caller's log, not for the run. The error names the
// endpoint by scheme and host only; the heartbeat URL is a credential.
func (n *Notifier) Ping(ctx context.Context) error {
	if n.heartbeatURL == "" {
		return nil
	}
	where := endpoint(n.heartbeatURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.heartbeatURL, nil)
	if err != nil {
		// net/http quotes the URL in this error, and the URL is the secret.
		return fmt.Errorf("calmirror: heartbeat: %s: unusable URL", where)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("calmirror: heartbeat: %s: %s", where, transportReason(err))
	}
	defer resp.Body.Close()
	// Drain the small body so the connection can be reused; the content of a
	// healthcheck response is never interesting.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("calmirror: heartbeat: %s: %s", where, resp.Status)
	}
	return nil
}

// PingAfterRun pings the heartbeat for a run that succeeded, with the number of
// enabled rules the caller knows about.
//
// The gate lives here so that the rule — no enabled rules, no ping, and an
// empty mirror is not an outage — is one place instead of one per caller. This
// package does not read the store, so the caller counts: a caller that prefers
// its own check may call Ping directly.
func (n *Notifier) PingAfterRun(ctx context.Context, enabledRules int) error {
	if enabledRules <= 0 {
		return nil
	}
	return n.Ping(ctx)
}

// decide picks the one message this run deserves, and the Notified value that
// goes with it. An empty text means silence.
func (n *Notifier) decide(ruleID string, res engine.Result, failed bool, st *status.RuleStatus) (text, notified string) {
	switch {
	case st.FailStreak >= n.afterFailures():
		// Already announced: a long outage is one message, not one per run.
		if st.Notified == notifiedFail {
			return "", ""
		}
		return failureText(ruleID, st), notifiedFail
	case !failed && st.Notified == notifiedFail && st.FailStreak == 0:
		// The first success after an announced failure. All three halves matter:
		// this run succeeded, the marker says a failure was announced, and a zero
		// streak says the run that wrote the row succeeded. Without the last check,
		// raising after_failures mid-outage would make a still-failing run announce
		// that the mirror is back; without the first, a run that failed before it
		// could write status would read the previous run's zero streak as good news.
		return recoveryText(ruleID), notifiedOK
	case st.SuppressedRuns == SuppressedRunsAlarm:
		return suppressedText(ruleID, res), ""
	case res.Counters.Repaired > 0:
		return repairedText(ruleID, res.Counters.Repaired), ""
	default:
		return "", ""
	}
}

// afterFailures is the effective threshold, with the package default standing
// in for an unset field.
func (n *Notifier) afterFailures() int {
	if n.AfterFailures <= 0 {
		return DefaultAfterFailures
	}
	return n.AfterFailures
}

// post delivers one text as {"text": "..."} to the webhook. Its errors name the
// endpoint by scheme and host only: the webhook URL is a credential and is never
// formatted, not even when the request could not be built.
func (n *Notifier) post(ctx context.Context, text string) error {
	where := endpoint(n.webhookURL)
	body, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return fmt.Errorf("calmirror: notification to %s: %w", where, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader(body))
	if err != nil {
		// net/http quotes the URL in this error, and the URL is the secret.
		return fmt.Errorf("calmirror: notification to %s: unusable URL", where)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("calmirror: notification to %s: %s", where, transportReason(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("calmirror: notification to %s: %s", where, resp.Status)
	}
	return nil
}

// endpoint is a URL as it may appear in a log line: scheme and host, nothing
// else. The path and query of a webhook URL are the credential — an ntfy topic,
// a Telegram bot token, a healthchecks.io UUID — and log lines end up in the web
// page and in pasted bug reports.
func endpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return "(unparsable URL)"
	}
	return u.Scheme + "://" + u.Host
}

// transportReason is the cause of a failed HTTP call without the URL net/http
// wraps it in. A *url.Error carries the full request URL — path and query
// included — so its message must never reach a log.
func transportReason(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err.Error()
	}
	// Some other error: report its type rather than trust its text. The URL is
	// the one string this function exists to keep out of the log.
	return fmt.Sprintf("request failed (%T)", err)
}

// logger is the notifier's log, defaulting to the process log.
func (n *Notifier) logger() *slog.Logger {
	if n.Log != nil {
		return n.Log
	}
	return slog.Default()
}

// failureText is the message of a run that has failed too many times in a row.
// It says what is wrong, for how long, and what to look at — no href, no title,
// nothing that would need a screen to understand.
func failureText(ruleID string, st *status.RuleStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "calmirror: rule %q failed %d %s in a row.",
		ruleID, st.FailStreak, runsWord(st.FailStreak))
	if !st.LastSuccessAt.IsZero() {
		fmt.Fprintf(&b, " Last success: %s.", st.LastSuccessAt.Format("2006-01-02 15:04"))
	}
	b.WriteString(" Source or target appears unreachable; check the logs.")
	return b.String()
}

// recoveryText is the message of the first successful run after an announced
// failure. It is short: the good news needs no explanation.
func recoveryText(ruleID string) string {
	return fmt.Sprintf("calmirror: rule %q is working again — mirror recovered.", ruleID)
}

// suppressedText is the message of the third run in a row whose deletions a
// guard held back. The count is what the guard was protecting: untouched copies
// are the reason not to panic.
func suppressedText(ruleID string, res engine.Result) string {
	held := 0
	for _, s := range res.Suppressed {
		held += s.Count
	}
	return fmt.Sprintf("calmirror: rule %q held back deletions for 3 runs in a row (%d %s). "+
		"The source appears to return an empty or incomplete list — existing copies stay untouched until it recovers.",
		ruleID, held, objectWord(held))
}

// repairedText is the message of a run that put a copy back after somebody
// edited it in the target calendar.
func repairedText(ruleID string, repaired int) string {
	return fmt.Sprintf("calmirror: rule %q restored %d %s to match the source — "+
		"they were edited in the target calendar.", ruleID, repaired, copyWord(repaired))
}

// runsWord, objectWord and copyWord pick the English singular/plural noun form.
func runsWord(n int) string   { return plural(n, "run", "runs") }
func objectWord(n int) string { return plural(n, "object", "objects") }
func copyWord(n int) string   { return plural(n, "copy", "copies") }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
