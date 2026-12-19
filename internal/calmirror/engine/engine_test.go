package engine

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

const (
	testRuleID             = "r-work-to-family"
	testSourceConn         = "c-yandex"
	testTargetConn         = "c-icloud"
	testSourceCal          = "/calendars/me@yandex.ru/events-1234/"
	testTargetCal          = "/123456789/calendars/work/"
	testSourceHref         = testSourceCal + "abc.ics"
	testSourceUID          = "abc@yandex"
	stateFileName          = "state.json"
	statusFileName         = "status.json"
	defaultSyncFrom        = "2026-01-01"
	mirrorNamespaceLiteral = "fbf444ad-6b2e-599d-bed9-5c9a52d7613f"
)

var testNow = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

// eventICS builds the smallest calendar object a mirror can copy: one VEVENT
// with the required properties. extra lines are inserted at the end of the
// VEVENT, which is where CLASS and friends live.
func eventICS(uid, summary, dtstart string, extra ...string) []byte {
	lines := []string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//calmirror//engine test//EN",
		"BEGIN:VEVENT",
		"UID:" + uid,
		"DTSTAMP:20260101T000000Z",
		"DTSTART:" + dtstart,
		"SUMMARY:" + summary,
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// expectedHref is the deterministic target path for a source uid, computed here
// from the specification rather than from the engine's helper.
func expectedHref(sourceUID string) string {
	sum := sha1.Sum([]byte(sourceUID))
	return testTargetCal + "cm-" + hex.EncodeToString(sum[:])[:20] + ".ics"
}

// expectedUID is the deterministic target UID for a source uid. The namespace is
// spelled out here on purpose: it is part of the identity contract, and changing
// it would duplicate every existing copy.
func expectedUID(sourceUID string) string {
	namespace := uuid.MustParse(mirrorNamespaceLiteral)
	return uuid.NewSHA1(namespace, []byte(sourceUID)).String() + "@calmirror"
}

// fakeObject is one object of an in-memory collection.
type fakeObject struct {
	href        string
	body        []byte
	etag        string
	scheduleTag string
}

// fakeCollection implements CollectionClient in memory. It also enforces the
// conditional-write contract: a PUT that carries no condition is counted as a
// violation instead of being performed silently.
type fakeCollection struct {
	mu      sync.Mutex
	objects map[string]*fakeObject
	order   []string

	listErr   error
	getErr    error
	deleteErr error
	// putErr, when set, makes every PUT fail.
	putErr error

	puts              int
	deletes           int
	gets              int
	lists             int
	unconditionalPuts int
	lastCond          caldavkit.Cond
	putNoETag         bool
	nextETag          int
	// ops records every successful PUT and DELETE in order, so a test can pin
	// the order a migration writes and deletes in.
	ops []string

	// listStarted is closed on the first listing; listBlock, when set, holds it
	// until the test closes that channel.
	listStarted chan struct{}
	startedOnce sync.Once
	listBlock   <-chan struct{}

	// getStarted is closed on the first object read; getBlock, when set, holds it
	// until the test closes that channel or the context is done, which is how a
	// test cancels a run while it is already inside the object loop.
	// getBlockHref narrows the block to one object, so a test can let the run
	// write the object it wants and stop it at the next read without racing the
	// engine's own progress.
	getStarted   chan struct{}
	getOnce      sync.Once
	getBlock     <-chan struct{}
	getBlockHref string

	// putDone, when non-nil, receives one value after each successful PUT, so a
	// test can interrupt a run exactly after an object was written.
	putDone chan struct{}

	// afterList, when non-nil, runs once after the next listing has been
	// captured and before it is returned. A test uses it to change the
	// collection in the window between the listing and the conditional write
	// that uses its ETag, which is how a 412 on If-Match (or If-None-Match)
	// happens in the real world.
	afterList func()

	// origin, when set, makes the fake behave like a client that has discovered
	// the server's current origin: an iCloud account answered from a shard host.
	// Empty means the fake cannot report an origin.
	origin string
}

// Origin reports the origin the fake pretends to talk to, or "" when the test
// did not set one. caldavkit.Client implements the same method after discovery.
func (c *fakeCollection) Origin() string { return c.origin }

func newFakeCollection() *fakeCollection {
	return &fakeCollection{objects: map[string]*fakeObject{}}
}

// seed adds an object without counting as a call.
func (c *fakeCollection) seed(href, etag string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.objects[href]; !exists {
		c.order = append(c.order, href)
	}
	c.objects[href] = &fakeObject{href: href, body: bytes.Clone(body), etag: etag}
}

func (c *fakeCollection) ListObjects(ctx context.Context, path string) ([]caldavkit.Object, error) {
	c.mu.Lock()
	c.lists++
	started := c.listStarted
	block := c.listBlock
	err := c.listErr
	c.mu.Unlock()

	if started != nil {
		c.startedOnce.Do(func() { close(started) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	objects := make([]caldavkit.Object, 0, len(c.order))
	for _, href := range c.order {
		object, ok := c.objects[href]
		if !ok {
			continue
		}
		objects = append(objects, caldavkit.Object{
			Href:        object.href,
			ETag:        object.etag,
			ScheduleTag: object.scheduleTag,
		})
	}
	hook := c.afterList
	c.afterList = nil
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return objects, nil
}

func (c *fakeCollection) GetObject(ctx context.Context, href string) ([]byte, string, error) {
	c.mu.Lock()
	started := c.getStarted
	block := c.getBlock
	blockHref := c.getBlockHref
	getErr := c.getErr
	c.mu.Unlock()
	if blockHref != "" && canonicalHref(href) != canonicalHref(blockHref) {
		block = nil
	}

	if started != nil {
		c.getOnce.Do(func() { close(started) })
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets++
	if getErr != nil {
		return nil, "", getErr
	}
	object, ok := c.objects[href]
	if !ok {
		return nil, "", fmt.Errorf("404 %s", href)
	}
	return bytes.Clone(object.body), object.etag, nil
}

func (c *fakeCollection) PutObject(ctx context.Context, href string, body []byte, cond caldavkit.Cond) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.puts++
	c.lastCond = cond
	if cond == (caldavkit.Cond{}) {
		c.unconditionalPuts++
	}
	if c.putErr != nil {
		return "", c.putErr
	}

	existing, exists := c.objects[href]
	switch {
	case cond.IfNoneMatch && exists:
		return "", &caldavkit.StatusError{Code: 412}
	case cond.IfMatch != "" && (!exists || existing.etag != cond.IfMatch):
		return "", &caldavkit.StatusError{Code: 412}
	}

	c.nextETag++
	etag := fmt.Sprintf("\"t%d\"", c.nextETag)
	if !exists {
		c.order = append(c.order, href)
	}
	c.objects[href] = &fakeObject{href: href, body: bytes.Clone(body), etag: etag}
	c.ops = append(c.ops, "put "+href)
	if c.putDone != nil {
		// Buffered and non-blocking: the signal is for the test, never a gate on
		// the run itself.
		select {
		case c.putDone <- struct{}{}:
		default:
		}
	}
	if c.putNoETag {
		return "", nil
	}
	return etag, nil
}

func (c *fakeCollection) DeleteObject(ctx context.Context, href string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletes++
	if c.deleteErr != nil {
		return c.deleteErr
	}
	delete(c.objects, href)
	c.ops = append(c.ops, "delete "+href)
	return nil
}

// operationLog returns the writes this collection performed, in order.
func (c *fakeCollection) operationLog() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.ops)
}

// object returns a copy of one object, safe to read after the run.
func (c *fakeCollection) object(href string) (fakeObject, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	object, ok := c.objects[href]
	if !ok {
		return fakeObject{}, false
	}
	return fakeObject{
		href:        object.href,
		body:        bytes.Clone(object.body),
		etag:        object.etag,
		scheduleTag: object.scheduleTag,
	}, true
}

func (c *fakeCollection) hrefs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.objects))
	for href := range c.objects {
		out = append(out, href)
	}
	slices.Sort(out)
	return out
}

func (c *fakeCollection) resetCalls() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.puts, c.deletes, c.gets, c.lists = 0, 0, 0, 0
	c.unconditionalPuts = 0
	c.lastCond = caldavkit.Cond{}
	c.ops = nil
}

func (c *fakeCollection) listCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists
}

func (c *fakeCollection) getCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets
}

// setGetBlock installs a block for the reads that have not started yet. A call
// that is already under way captured its setting before it signalled the test,
// so it is not held back.
func (c *fakeCollection) setGetBlock(block <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getBlock = block
}

// harness wires a Runner to two in-memory collections and a real accounts
// store in a temporary directory.
type harness struct {
	t      *testing.T
	dir    string
	store  *store.Store
	src    *fakeCollection
	tgt    *fakeCollection
	runner *Runner
	now    time.Time
}

func newHarness(t *testing.T, mutate ...func(*store.Rule)) *harness {
	t.Helper()
	dir := t.TempDir()
	accounts, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open accounts store: %v", err)
	}
	t.Cleanup(func() { _ = accounts.Close() })

	src := newFakeCollection()
	tgt := newFakeCollection()

	rule := store.Rule{
		ID:             testRuleID,
		Name:           "Рабочий → семейный",
		Enabled:        true,
		Source:         store.Endpoint{Connection: testSourceConn, Calendar: testSourceCal},
		Target:         store.Endpoint{Connection: testTargetConn, Calendar: testTargetCal},
		Fields:         []string{"title", "date", "recurrence"},
		IncludePrivate: false,
		SyncFrom:       defaultSyncFrom,
		Interval:       "10m",
	}
	for _, m := range mutate {
		m(&rule)
	}

	if err := accounts.SaveAccounts(store.Accounts{
		Connections: []store.Connection{
			{ID: testSourceConn, Name: "Яндекс рабочий", URL: "https://caldav.yandex.ru", Username: "me@yandex.ru", Password: "secret"},
			{ID: testTargetConn, Name: "iCloud", URL: "https://caldav.icloud.com", Username: "me@icloud.com", Password: "secret"},
		},
		Rules: []store.Rule{rule},
	}); err != nil {
		t.Fatalf("save accounts: %v", err)
	}

	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatalf("load Europe/Moscow: %v", err)
	}

	h := &harness{t: t, dir: dir, store: accounts, src: src, tgt: tgt, now: testNow}
	h.runner = New(Deps{
		Store: accounts,
		ClientFor: func(conn store.Connection) (CollectionClient, error) {
			switch conn.ID {
			case testSourceConn:
				return src, nil
			case testTargetConn:
				return tgt, nil
			default:
				return nil, fmt.Errorf("unexpected connection %q", conn.ID)
			}
		},
		Now:      func() time.Time { return h.now },
		Log:      slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		DataDir:  dir,
		Location: location,
	})
	return h
}

// updateRule rewrites the single test rule through the store, which is how the
// engine sees a rule change between runs.
func (h *harness) updateRule(t *testing.T, mutate func(*store.Rule)) {
	t.Helper()
	accounts := h.store.Accounts()
	for i := range accounts.Rules {
		if accounts.Rules[i].ID == testRuleID {
			mutate(&accounts.Rules[i])
			if err := h.store.SaveAccounts(accounts); err != nil {
				t.Fatalf("save accounts: %v", err)
			}
			return
		}
	}
	t.Fatalf("rule %q not found in accounts", testRuleID)
}

// run executes one non-dry run and fails the test on a run-level error.
func (h *harness) run() Result {
	h.t.Helper()
	result, err := h.runner.Run(context.Background(), testRuleID, false)
	if err != nil {
		h.t.Fatalf("Run = error %v, want nil", err)
	}
	return result
}

func (h *harness) loadState() state.State {
	h.t.Helper()
	loaded, err := state.Load(h.dir)
	if err != nil {
		h.t.Fatalf("load state: %v", err)
	}
	return loaded
}

func (h *harness) loadStatus() status.Status {
	h.t.Helper()
	loaded, err := status.Load(h.dir)
	if err != nil {
		h.t.Fatalf("load status: %v", err)
	}
	return loaded
}

func (h *harness) readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

func TestCreatesDeterministicHref(t *testing.T) {
	h := newHarness(t)
	sourceBody := eventICS(testSourceUID, "Meeting", "20260201T090000Z")
	h.src.seed(testSourceHref, `"s1"`, sourceBody)

	result := h.run()
	if result.Counters.Created != 1 || result.Counters.Updated != 0 || result.Counters.Skipped != 0 {
		t.Fatalf("counters = %+v, want created 1", result.Counters)
	}

	wantHref := expectedHref(testSourceUID)
	object, ok := h.tgt.object(wantHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), wantHref)
	}

	wantUID := expectedUID(testSourceUID)
	body := string(object.body)
	if !strings.Contains(body, "UID:"+wantUID) {
		t.Errorf("copy has no UID %q:\n%s", wantUID, body)
	}
	// Anchored at a line start: the required marker below is
	// "X-CALMIRROR-SOURCE-UID:<source uid>", which itself contains the bare
	// "UID:<source uid>" spelling, so an unanchored check can never be true
	// alongside the marker assertion.
	if strings.Contains(body, "\nUID:"+testSourceUID) {
		t.Errorf("copy still carries the source UID %q:\n%s", testSourceUID, body)
	}
	if !strings.Contains(body, "X-CALMIRROR:"+testRuleID) {
		t.Errorf("copy has no X-CALMIRROR marker:\n%s", body)
	}
	if !strings.Contains(body, "X-CALMIRROR-SOURCE-UID:"+testSourceUID) {
		t.Errorf("copy has no source-uid marker:\n%s", body)
	}

	if h.tgt.unconditionalPuts != 0 {
		t.Errorf("PUTs without a condition = %d, want 0", h.tgt.unconditionalPuts)
	}
	if !h.tgt.lastCond.IfNoneMatch {
		t.Errorf("create PUT condition = %+v, want If-None-Match", h.tgt.lastCond)
	}

	loaded := h.loadState()
	ruleState := loaded.Rules[testRuleID]
	if ruleState == nil {
		t.Fatalf("state has no entry for %q", testRuleID)
	}
	record := ruleState.Objects[testSourceUID]
	if record == nil {
		t.Fatalf("state has no object for %q: %+v", testSourceUID, ruleState.Objects)
	}
	if record.SourceHref != testSourceHref {
		t.Errorf("SourceHref = %q, want %q", record.SourceHref, testSourceHref)
	}
	if record.TargetHref != wantHref {
		t.Errorf("TargetHref = %q, want %q", record.TargetHref, wantHref)
	}
	if record.TargetUID != wantUID {
		t.Errorf("TargetUID = %q, want %q", record.TargetUID, wantUID)
	}
	if wantToken, err := icskit.SourceToken(`"s1"`, sourceBody); err != nil {
		t.Fatalf("SourceToken: %v", err)
	} else if record.SourceToken != wantToken {
		t.Errorf("SourceToken = %q, want %q", record.SourceToken, wantToken)
	}
	if record.TargetETag != object.etag {
		t.Errorf("TargetETag = %q, want the stored etag %q", record.TargetETag, object.etag)
	}
	if record.PendingETag != object.etag {
		t.Errorf("PendingETag = %q, want the stored etag %q", record.PendingETag, object.etag)
	}
	if !record.UpdatedAt.Equal(h.now) {
		t.Errorf("UpdatedAt = %v, want %v", record.UpdatedAt, h.now)
	}

	loadedStatus := h.loadStatus()
	ruleStatus := loadedStatus.Rules[testRuleID]
	if ruleStatus == nil {
		t.Fatalf("status has no entry for %q", testRuleID)
	}
	if !ruleStatus.LastSuccessAt.Equal(h.now) {
		t.Errorf("LastSuccessAt = %v, want %v", ruleStatus.LastSuccessAt, h.now)
	}
	if ruleStatus.FailStreak != 0 {
		t.Errorf("FailStreak = %d, want 0", ruleStatus.FailStreak)
	}
	if ruleStatus.SourceSize != 1 {
		t.Errorf("SourceSize = %d, want 1", ruleStatus.SourceSize)
	}
	if ruleStatus.Counters.Created != 1 {
		t.Errorf("status counters = %+v, want created 1", ruleStatus.Counters)
	}
	if loaded.RunID == "" || loadedStatus.RunID != loaded.RunID {
		t.Errorf("run ids differ: state %q, status %q", loaded.RunID, loadedStatus.RunID)
	}
}

func TestSecondRunIsNoop(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	wantHref := expectedHref(testSourceUID)
	before, ok := h.tgt.object(wantHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), wantHref)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if result.Counters != (status.Counters{Skipped: 1}) {
		t.Errorf("counters = %+v, want only skipped 1", result.Counters)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("second run wrote to the target: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.tgt.lists != 1 {
		t.Errorf("target listings = %d, want 1", h.tgt.lists)
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs = %d, want 0: the listing etag did not change", h.src.getCount())
	}
	after, _ := h.tgt.object(wantHref)
	if !bytes.Equal(before.body, after.body) {
		t.Errorf("target body changed on a no-op run")
	}
}

func TestTargetListingFailureWritesNothing(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	listErr := errors.New("target collection is unavailable")
	h.tgt.listErr = listErr

	result, err := h.runner.Run(context.Background(), testRuleID, false)
	if !errors.Is(err, listErr) {
		t.Fatalf("Run = error %v, want %v", err, listErr)
	}
	if result.Counters != (status.Counters{}) || result.Partial || len(result.Suppressed) != 0 {
		t.Errorf("Result = %+v, want the zero Result", result)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("failed target listing still wrote: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs = %d, want 0: the run must end at the failed target listing", h.src.getCount())
	}

	if _, err := os.Stat(filepath.Join(h.dir, stateFileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("state.json exists after a failed listing (err = %v), want no state write", err)
	}

	loaded := h.loadStatus()
	ruleStatus := loaded.Rules[testRuleID]
	if ruleStatus == nil {
		t.Fatalf("status has no entry for %q: %+v", testRuleID, loaded.Rules)
	}
	if ruleStatus.FailStreak != 1 {
		t.Errorf("FailStreak = %d, want 1", ruleStatus.FailStreak)
	}
	if !ruleStatus.LastSuccessAt.IsZero() {
		t.Errorf("LastSuccessAt = %v, want zero", ruleStatus.LastSuccessAt)
	}
	if len(ruleStatus.Errors) != 1 || !strings.Contains(ruleStatus.Errors[0].Text, listErr.Error()) {
		t.Errorf("status errors = %+v, want one entry naming the listing failure", ruleStatus.Errors)
	}
}

func TestDryRunWritesNothingAndKeepsCounters(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "First", "20260201T090000Z"))
	h.run()

	stateBefore := h.readFile(t, stateFileName)
	statusBefore := h.readFile(t, statusFileName)
	firstRun := h.now

	targetHref := expectedHref(testSourceUID)
	targetBefore, _ := h.tgt.object(targetHref)

	// One existing object changes and one new object appears: a real run would
	// update one copy and create another.
	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Second", "20260201T090000Z"))
	h.src.seed(testSourceCal+"def.ics", `"s3"`, eventICS("def@yandex", "New", "20260202T090000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result, err := h.runner.Run(context.Background(), testRuleID, true)
	if err != nil {
		t.Fatalf("dry run = error %v, want nil", err)
	}
	if result.Counters.Created != 1 || result.Counters.Updated != 1 || result.Counters.Skipped != 0 {
		t.Errorf("dry-run counters = %+v, want created 1, updated 1", result.Counters)
	}
	if len(result.Errors) != 0 {
		t.Errorf("dry-run errors = %+v, want none", result.Errors)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("dry run wrote to the target: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if !bytes.Equal(stateBefore, h.readFile(t, stateFileName)) {
		t.Errorf("dry run rewrote state.json")
	}
	if !bytes.Equal(statusBefore, h.readFile(t, statusFileName)) {
		t.Errorf("dry run rewrote status.json")
	}

	loadedStatus := h.loadStatus()
	ruleStatus := loadedStatus.Rules[testRuleID]
	if !ruleStatus.LastSuccessAt.Equal(firstRun) {
		t.Errorf("LastSuccessAt = %v, want the first run's %v", ruleStatus.LastSuccessAt, firstRun)
	}
	if ruleStatus.Counters.Created != 1 || ruleStatus.Counters.Updated != 0 {
		t.Errorf("persisted counters = %+v, want the first run's", ruleStatus.Counters)
	}

	targetAfter, _ := h.tgt.object(targetHref)
	if !bytes.Equal(targetBefore.body, targetAfter.body) {
		t.Errorf("dry run changed the existing copy")
	}
	if _, ok := h.tgt.object(expectedHref("def@yandex")); ok {
		t.Errorf("dry run created a copy in the target")
	}
}

func TestUpdatesCopyWithIfMatch(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "First", "20260201T090000Z"))
	h.run()

	targetHref := expectedHref(testSourceUID)
	created, ok := h.tgt.object(targetHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), targetHref)
	}

	updatedSource := eventICS(testSourceUID, "Second", "20260201T090000Z")
	h.src.seed(testSourceHref, `"s2"`, updatedSource)
	h.tgt.resetCalls()
	h.src.resetCalls()

	result := h.run()
	if result.Counters.Updated != 1 || result.Counters.Created != 0 || result.Counters.Skipped != 0 {
		t.Fatalf("counters = %+v, want updated 1", result.Counters)
	}
	if h.tgt.puts != 1 {
		t.Errorf("PUTs = %d, want 1", h.tgt.puts)
	}
	if h.tgt.lastCond.IfMatch != created.etag {
		t.Errorf("PUT condition = %+v, want If-Match %q from the listing", h.tgt.lastCond, created.etag)
	}
	if h.tgt.lastCond.IfNoneMatch {
		t.Errorf("update PUT was conditional on absence: %+v", h.tgt.lastCond)
	}

	object, _ := h.tgt.object(targetHref)
	if !strings.Contains(string(object.body), "SUMMARY:Second") {
		t.Errorf("copy was not updated:\n%s", object.body)
	}

	loaded := h.loadState()
	record := loaded.Rules[testRuleID].Objects[testSourceUID]
	if record == nil {
		t.Fatalf("state lost the object record")
	}
	if wantToken, err := icskit.SourceToken(`"s2"`, updatedSource); err != nil {
		t.Fatalf("SourceToken: %v", err)
	} else if record.SourceToken != wantToken {
		t.Errorf("SourceToken = %q, want %q", record.SourceToken, wantToken)
	}
	if record.TargetETag != object.etag {
		t.Errorf("TargetETag = %q, want %q", record.TargetETag, object.etag)
	}
}

func TestPutWithoutETagLearnsSettledETag(t *testing.T) {
	h := newHarness(t)
	h.tgt.putNoETag = true
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))

	h.run()

	targetHref := expectedHref(testSourceUID)
	object, ok := h.tgt.object(targetHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), targetHref)
	}
	if h.tgt.getCount() != 1 {
		t.Errorf("target GETs = %d, want 1: the PUT returned no etag", h.tgt.getCount())
	}
	if object.etag == "" {
		t.Fatalf("fake target stored an object without an etag")
	}

	record := h.loadState().Rules[testRuleID].Objects[testSourceUID]
	if record == nil {
		t.Fatalf("state lost the object record")
	}
	if record.PendingETag != object.etag {
		t.Errorf("PendingETag = %q, want the settled etag %q", record.PendingETag, object.etag)
	}
	if record.TargetETag != object.etag {
		t.Errorf("TargetETag = %q, want the settled etag %q", record.TargetETag, object.etag)
	}
}

func TestPrivateEventIsNotCopied(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceCal+"private.ics", `"s1"`, eventICS("priv@yandex", "Secret", "20260201T090000Z", "CLASS:PRIVATE"))

	result := h.run()
	if result.Counters.Created != 0 || result.Counters.Skipped != 1 {
		t.Errorf("counters = %+v, want the private event skipped", result.Counters)
	}
	if h.tgt.puts != 0 {
		t.Errorf("PUTs = %d, want 0: a private event must not be copied", h.tgt.puts)
	}

	// Turning include_private on makes the same source eligible.
	h.updateRule(t, func(rule *store.Rule) { rule.IncludePrivate = true })
	result = h.run()
	if result.Counters.Created != 1 {
		t.Errorf("counters = %+v, want created 1 after include_private", result.Counters)
	}
	if _, ok := h.tgt.object(expectedHref("priv@yandex")); !ok {
		t.Errorf("target objects = %v, want the private event copied", h.tgt.hrefs())
	}
}

func TestSyncWindowUsesUTCMidnight(t *testing.T) {
	h := newHarness(t, func(rule *store.Rule) { rule.SyncFrom = "2026-11-13" })
	// 2026-11-12T12:00Z is the afternoon of Nov 12 in Moscow, before the local
	// midnight of Nov 13 (2026-11-12T21:00Z): outside the window. Parsing
	// sync_from in the Moscow zone instead would move the window a day back and
	// wrongly copy it.
	h.src.seed(testSourceCal+"early.ics", `"s1"`, eventICS("early@yandex", "Early", "20261112T120000Z"))
	h.src.seed(testSourceCal+"inside.ics", `"s2"`, eventICS("inside@yandex", "Inside", "20261113T090000Z"))

	result := h.run()
	if result.Counters.Created != 1 || result.Counters.Skipped != 1 {
		t.Errorf("counters = %+v, want one created and one skipped", result.Counters)
	}
	if _, ok := h.tgt.object(expectedHref("inside@yandex")); !ok {
		t.Errorf("target objects = %v, want the in-window event", h.tgt.hrefs())
	}
	if _, ok := h.tgt.object(expectedHref("early@yandex")); ok {
		t.Errorf("target objects = %v, do not want the out-of-window event", h.tgt.hrefs())
	}
}

func TestConcurrentRunIsRejected(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))

	block := make(chan struct{})
	h.src.listStarted = make(chan struct{})
	h.src.listBlock = block

	done := make(chan error, 1)
	go func() {
		_, err := h.runner.Run(context.Background(), testRuleID, false)
		done <- err
	}()

	select {
	case <-h.src.listStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the first run never reached the source listing")
	}

	before := h.src.listCount()
	result, err := h.runner.Run(context.Background(), testRuleID, false)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run = error %v, want ErrAlreadyRunning", err)
	}
	if result.Counters != (status.Counters{}) || result.Partial || len(result.Suppressed) != 0 {
		t.Errorf("second Run = %+v, want the zero Result", result)
	}
	if got := h.src.listCount(); got != before {
		t.Errorf("second Run touched the collection: listings %d -> %d", before, got)
	}

	close(block)
	if err := <-done; err != nil {
		t.Fatalf("first run = error %v, want nil", err)
	}
}

func TestUnknownRuleIsAnError(t *testing.T) {
	h := newHarness(t)
	result, err := h.runner.Run(context.Background(), "no-such-rule", false)
	if err == nil {
		t.Fatal("Run of an unknown rule = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "no-such-rule") {
		t.Errorf("error %q does not name the rule", err)
	}
	if result.Counters != (status.Counters{}) || result.Partial || len(result.Suppressed) != 0 {
		t.Errorf("Result = %+v, want the zero Result", result)
	}
	if h.src.listCount() != 0 || h.tgt.listCount() != 0 {
		t.Errorf("unknown rule touched a collection: %d source, %d target listings", h.src.listCount(), h.tgt.listCount())
	}
}

// TestFailingDryRunWritesNothing pins that a dry run is a preview even when the
// rule it previews is broken: the error is returned, but neither machine file
// changes and the fail streak stays where the last real run left it.
func TestFailingDryRunWritesNothing(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	stateBefore := h.readFile(t, stateFileName)
	statusBefore := h.readFile(t, statusFileName)
	before := h.loadStatus().Rules[testRuleID]
	if before == nil {
		t.Fatalf("status has no entry for %q after a successful run", testRuleID)
	}

	h.tgt.listErr = errors.New("target collection is unavailable")
	h.now = h.now.Add(time.Hour)

	result, err := h.runner.Run(context.Background(), testRuleID, true)
	if err == nil {
		t.Fatal("dry run of a broken rule = nil error, want an error")
	}
	if result.Counters != (status.Counters{}) || result.Partial || len(result.Suppressed) != 0 {
		t.Errorf("failed dry run = %+v, want the zero Result", result)
	}
	if !bytes.Equal(stateBefore, h.readFile(t, stateFileName)) {
		t.Errorf("failed dry run rewrote state.json")
	}
	if !bytes.Equal(statusBefore, h.readFile(t, statusFileName)) {
		t.Errorf("failed dry run rewrote status.json")
	}

	after := h.loadStatus().Rules[testRuleID]
	if after == nil {
		t.Fatalf("status lost the entry for %q", testRuleID)
	}
	if after.FailStreak != before.FailStreak {
		t.Errorf("failed dry run changed FailStreak %d -> %d", before.FailStreak, after.FailStreak)
	}
	if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
		t.Errorf("failed dry run changed LastSuccessAt %v -> %v", before.LastSuccessAt, after.LastSuccessAt)
	}
}

// TestShutdownInterruptsRunWithoutFailure pins the shape of a run that stops
// because its context ended — a deploy, a reboot, the run's own deadline. Such a
// run is neither a success nor a failure: the records it completed are kept, the
// fail streak, the last success and the counters of the previous run stay
// untouched, status.json says partial, and the caller gets an *InterruptedError
// it can recognise.
func TestShutdownInterruptsRunWithoutFailure(t *testing.T) {
	t.Run("after an object was written, its record is kept", func(t *testing.T) {
		h := newHarness(t)
		h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
		h.run()

		before := h.loadStatus().Rules[testRuleID]
		if before == nil {
			t.Fatalf("status has no entry for %q after a successful run", testRuleID)
		}

		// The first object changes (so the interrupted run has something to
		// write), and a second object is added after it.
		h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Meeting, moved", "20260201T100000Z"))
		h.src.seed(testSourceCal+"def.ics", `"s3"`, eventICS("def@yandex", "After", "20260202T090000Z"))
		h.src.resetCalls()
		h.tgt.resetCalls()
		h.now = h.now.Add(time.Hour)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The gate is installed before the run and names only the second object:
		// the changed copy is written, then the read of the object the run has not
		// reached blocks until the test cancels. Gating after the first read would
		// race the engine's progress under load, and a test that is late must not
		// let the run finish the object it is supposed to interrupt.
		block := make(chan struct{}) // never closed: only the context releases a read
		h.src.setGetBlock(block)
		h.src.getBlockHref = testSourceCal + "def.ics"
		h.tgt.putDone = make(chan struct{}, 4)

		done := make(chan error, 1)
		go func() {
			_, err := h.runner.Run(ctx, testRuleID, false)
			done <- err
		}()

		select {
		case <-h.tgt.putDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the run never wrote the changed object")
		}
		cancel()

		err := <-done
		var interrupted *InterruptedError
		if !errors.As(err, &interrupted) {
			t.Fatalf("interrupted Run = error %v, want an *InterruptedError", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("interrupted Run = error %v, want errors.Is(err, context.Canceled)", err)
		}

		// The one write that finished is on the server and in state.json under its
		// source uid, with the ETag the server returned; the object the run did not
		// reach has no record.
		if h.tgt.puts != 1 {
			t.Errorf("interrupted run wrote %d copies, want the 1 it finished", h.tgt.puts)
		}
		memory := h.loadState()
		if memory.Complete {
			t.Error("state.json says the interrupted run completed")
		}
		ruleState := memory.Rules[testRuleID]
		if ruleState == nil {
			t.Fatalf("state.json lost the rule after an interrupted run")
		}
		record := ruleState.Objects[testSourceUID]
		if record == nil {
			t.Fatalf("state.json has no record for the object the run wrote: %+v", ruleState.Objects)
		}
		finished, ok := h.tgt.object(expectedHref(testSourceUID))
		if !ok {
			t.Fatalf("target objects = %v, want the copy the run finished", h.tgt.hrefs())
		}
		if record.TargetETag != finished.etag {
			t.Errorf("record TargetETag = %q, want the ETag the server holds (%q)", record.TargetETag, finished.etag)
		}
		if record.TargetHref != expectedHref(testSourceUID) {
			t.Errorf("record TargetHref = %q, want %q", record.TargetHref, expectedHref(testSourceUID))
		}
		if _, ok := ruleState.Objects["def@yandex"]; ok {
			t.Errorf("state.json has a record for an object the run never wrote: %+v", ruleState.Objects)
		}
		if !strings.Contains(string(finished.body), "Meeting, moved") {
			t.Errorf("the finished copy is not the updated one:\n%s", finished.body)
		}
		if hrefs := h.tgt.hrefs(); len(hrefs) != 1 {
			t.Errorf("target objects = %v, want only the copy the run finished", hrefs)
		}

		// status.json: the run happened and did not finish, and nothing else moved.
		after := h.loadStatus().Rules[testRuleID]
		if after == nil {
			t.Fatalf("status lost the entry for %q", testRuleID)
		}
		if !after.Partial {
			t.Error("Partial = false, want true for a run that stopped early")
		}
		if after.FailStreak != before.FailStreak {
			t.Errorf("interrupted run changed FailStreak %d -> %d", before.FailStreak, after.FailStreak)
		}
		if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
			t.Errorf("interrupted run changed LastSuccessAt %v -> %v", before.LastSuccessAt, after.LastSuccessAt)
		}
		if after.Counters != before.Counters {
			t.Errorf("interrupted run replaced the counters %+v -> %+v", before.Counters, after.Counters)
		}
		if len(after.Errors) != len(before.Errors) {
			t.Errorf("interrupted run wrote %d error entries, want the previous run's %d",
				len(after.Errors), len(before.Errors))
		}
		if !after.LastRunAt.Equal(h.now) {
			t.Errorf("LastRunAt = %v, want the interrupted run's moment %v", after.LastRunAt, h.now)
		}
	})

	t.Run("before anything was written, nothing is recorded", func(t *testing.T) {
		h := newHarness(t)
		h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
		h.run()

		before := h.loadStatus().Rules[testRuleID]
		if before == nil {
			t.Fatalf("status has no entry for %q after a successful run", testRuleID)
		}
		stateBefore := h.readFile(t, stateFileName)
		h.src.seed(testSourceCal+"def.ics", `"s2"`, eventICS("def@yandex", "New", "20260202T090000Z"))
		h.src.resetCalls()
		h.tgt.resetCalls()
		h.now = h.now.Add(time.Hour)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.src.getStarted = make(chan struct{})
		h.src.getBlock = make(chan struct{}) // never closed: only the context releases the read

		done := make(chan error, 1)
		go func() {
			_, err := h.runner.Run(ctx, testRuleID, false)
			done <- err
		}()

		select {
		case <-h.src.getStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("the run never reached the object loop")
		}
		cancel()

		err := <-done
		var interrupted *InterruptedError
		if !errors.As(err, &interrupted) {
			t.Fatalf("interrupted Run = error %v, want an *InterruptedError", err)
		}
		if h.tgt.puts != 0 {
			t.Errorf("interrupted run wrote %d copies, want 0", h.tgt.puts)
		}
		if !bytes.Equal(stateBefore, h.readFile(t, stateFileName)) {
			t.Error("interrupted run rewrote state.json although it had nothing to record")
		}

		after := h.loadStatus().Rules[testRuleID]
		if after == nil {
			t.Fatalf("status lost the entry for %q", testRuleID)
		}
		if !after.Partial {
			t.Error("Partial = false, want true for a run that stopped early")
		}
		if after.FailStreak != before.FailStreak {
			t.Errorf("interrupted run changed FailStreak %d -> %d", before.FailStreak, after.FailStreak)
		}
		if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
			t.Errorf("interrupted run changed LastSuccessAt %v -> %v", before.LastSuccessAt, after.LastSuccessAt)
		}
		if after.Counters != before.Counters {
			t.Errorf("interrupted run replaced the counters %+v -> %+v", before.Counters, after.Counters)
		}
	})
}

// TestServerTimeoutIsAFailureNotAnInterruption pins the line between "the run
// was stopped" and "the server stopped answering".
//
// caldavkit's http.Client has a 30 s timeout, and net/http reports it as an
// error satisfying errors.Is(err, context.DeadlineExceeded) while the run's own
// context is alive. That is the most common outage there is, so it must be a
// failure: the fail streak grows, the error lands in status.json and partial
// stays false. Classifying it as an interruption would hide it from the
// after_failures alert entirely.
func TestServerTimeoutIsAFailureNotAnInterruption(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	before := h.loadStatus().Rules[testRuleID]
	if before == nil {
		t.Fatalf("status has no entry for %q after a successful run", testRuleID)
	}
	h.now = h.now.Add(time.Hour)
	// What caldavkit reports when the request runs out but the run does not.
	h.src.listErr = fmt.Errorf("caldavkit: list objects %s: %w", testSourceCal, context.DeadlineExceeded)
	h.src.resetCalls()
	h.tgt.resetCalls()

	_, err := h.runner.Run(context.Background(), testRuleID, false)
	if err == nil {
		t.Fatal("Run = nil, want the listing failure")
	}
	var interruptedErr *InterruptedError
	if errors.As(err, &interruptedErr) {
		t.Fatalf("Run = %v, want a failure: a client timeout is not an interrupted run", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want the wrapped context.DeadlineExceeded preserved", err)
	}

	after := h.loadStatus().Rules[testRuleID]
	if after == nil {
		t.Fatalf("status lost the entry for %q", testRuleID)
	}
	if after.Partial {
		t.Error("Partial = true, want false: a server that stopped answering is a failure, not an interruption")
	}
	if after.FailStreak != before.FailStreak+1 {
		t.Errorf("FailStreak = %d, want %d: a server timeout must grow the streak", after.FailStreak, before.FailStreak+1)
	}
	if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
		t.Errorf("timeout advanced LastSuccessAt %v -> %v", before.LastSuccessAt, after.LastSuccessAt)
	}
	if len(after.Errors) != 1 {
		t.Fatalf("status errors = %+v, want the one timeout entry", after.Errors)
	}
	entry := after.Errors[0]
	if entry.Action != "list-source" {
		t.Errorf("error action = %q, want %q", entry.Action, "list-source")
	}
	if !strings.Contains(entry.Text, "context deadline exceeded") {
		t.Errorf("error text = %q, want the timeout reason", entry.Text)
	}
	if h.tgt.puts != 0 {
		t.Errorf("the failed run wrote %d copies, want 0", h.tgt.puts)
	}
}

// twoRuleHarness wires two independent rules over four in-memory collections and
// one accounts file, so a test can run both rules at the same time and check
// that the shared state.json and status.json keep every rule's records.
type twoRuleHarness struct {
	dir    string
	runner *Runner
	now    time.Time

	srcAlpha, tgtAlpha *fakeCollection
	srcBeta, tgtBeta   *fakeCollection
}

const (
	alphaRuleID = "r-alpha"
	betaRuleID  = "r-beta"
)

func newTwoRuleHarness(t *testing.T) *twoRuleHarness {
	t.Helper()
	dir := t.TempDir()
	accounts, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open accounts store: %v", err)
	}
	t.Cleanup(func() { _ = accounts.Close() })

	srcAlpha, tgtAlpha := newFakeCollection(), newFakeCollection()
	srcBeta, tgtBeta := newFakeCollection(), newFakeCollection()

	alpha := store.Rule{
		ID: alphaRuleID, Name: "Alpha", Enabled: true,
		Source:   store.Endpoint{Connection: "c-src-alpha", Calendar: "/src-alpha/"},
		Target:   store.Endpoint{Connection: "c-tgt-alpha", Calendar: "/tgt-alpha/"},
		Fields:   []string{"title", "date"},
		SyncFrom: defaultSyncFrom,
		Interval: "10m",
	}
	beta := store.Rule{
		ID: betaRuleID, Name: "Beta", Enabled: true,
		Source:   store.Endpoint{Connection: "c-src-beta", Calendar: "/src-beta/"},
		Target:   store.Endpoint{Connection: "c-tgt-beta", Calendar: "/tgt-beta/"},
		Fields:   []string{"title", "date"},
		SyncFrom: defaultSyncFrom,
		Interval: "10m",
	}

	if err := accounts.SaveAccounts(store.Accounts{
		Connections: []store.Connection{
			{ID: "c-src-alpha", Name: "Yandex alpha", URL: "https://caldav.yandex.ru", Username: "me@yandex.ru", Password: "secret"},
			{ID: "c-tgt-alpha", Name: "iCloud alpha", URL: "https://caldav.icloud.com", Username: "me@icloud.com", Password: "secret"},
			{ID: "c-src-beta", Name: "Yandex beta", URL: "https://caldav.yandex.ru", Username: "me@yandex.ru", Password: "secret"},
			{ID: "c-tgt-beta", Name: "iCloud beta", URL: "https://caldav.icloud.com", Username: "me@icloud.com", Password: "secret"},
		},
		Rules: []store.Rule{alpha, beta},
	}); err != nil {
		t.Fatalf("save accounts: %v", err)
	}

	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatalf("load Europe/Moscow: %v", err)
	}

	h := &twoRuleHarness{
		dir: dir, now: testNow,
		srcAlpha: srcAlpha, tgtAlpha: tgtAlpha,
		srcBeta: srcBeta, tgtBeta: tgtBeta,
	}
	h.runner = New(Deps{
		Store: accounts,
		ClientFor: func(conn store.Connection) (CollectionClient, error) {
			switch conn.ID {
			case "c-src-alpha":
				return srcAlpha, nil
			case "c-tgt-alpha":
				return tgtAlpha, nil
			case "c-src-beta":
				return srcBeta, nil
			case "c-tgt-beta":
				return tgtBeta, nil
			default:
				return nil, fmt.Errorf("unexpected connection %q", conn.ID)
			}
		},
		Now:      func() time.Time { return h.now },
		Log:      slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		DataDir:  dir,
		Location: location,
	})
	return h
}

// TestConcurrentRulesKeepEachOthersRecords pins that state.json and status.json
// are whole-file records: two rules running at the same time must each keep
// their entries instead of the later save overwriting the earlier one with a
// stale view of the file.
func TestConcurrentRulesKeepEachOthersRecords(t *testing.T) {
	h := newTwoRuleHarness(t)
	h.srcAlpha.seed("/src-alpha/a.ics", `"a1"`, eventICS("alpha@yandex", "Alpha", "20260201T090000Z"))
	h.srcBeta.seed("/src-beta/b.ics", `"b1"`, eventICS("beta@yandex", "Beta", "20260201T090000Z"))

	block := make(chan struct{})
	h.srcAlpha.listStarted = make(chan struct{})
	h.srcAlpha.listBlock = block

	errAlpha := make(chan error, 1)
	go func() {
		_, err := h.runner.Run(context.Background(), alphaRuleID, false)
		errAlpha <- err
	}()
	select {
	case <-h.srcAlpha.listStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the first rule never reached its source listing")
	}

	// The second rule starts while the first is held in its listing. An engine
	// without serialized load-modify-save lets beta finish here, and then
	// alpha's save writes its pre-beta view of the files back over beta's
	// records.
	betaStarted := make(chan struct{})
	errBeta := make(chan error, 1)
	go func() {
		close(betaStarted)
		_, err := h.runner.Run(context.Background(), betaRuleID, false)
		errBeta <- err
	}()
	<-betaStarted

	var betaErr error
	betaDone := false
	select {
	case betaErr = <-errBeta:
		betaDone = true
	case <-time.After(100 * time.Millisecond):
	}
	close(block)
	if err := <-errAlpha; err != nil {
		t.Fatalf("alpha run = error %v, want nil", err)
	}
	if !betaDone {
		betaErr = <-errBeta
	}
	if betaErr != nil {
		t.Fatalf("beta run = error %v, want nil", betaErr)
	}

	loadedState, err := state.Load(h.dir)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	for _, ruleID := range []string{alphaRuleID, betaRuleID} {
		ruleState := loadedState.Rules[ruleID]
		if ruleState == nil {
			t.Fatalf("state has no entry for %q: %+v", ruleID, loadedState.Rules)
		}
		if len(ruleState.Objects) != 1 {
			t.Errorf("state for %q = %+v, want one object", ruleID, ruleState.Objects)
		}
	}

	loadedStatus, err := status.Load(h.dir)
	if err != nil {
		t.Fatalf("load status: %v", err)
	}
	for _, ruleID := range []string{alphaRuleID, betaRuleID} {
		ruleStatus := loadedStatus.Rules[ruleID]
		if ruleStatus == nil {
			t.Fatalf("status has no entry for %q: %+v", ruleID, loadedStatus.Rules)
		}
		if ruleStatus.Counters.Created != 1 {
			t.Errorf("status for %q counters = %+v, want created 1", ruleID, ruleStatus.Counters)
		}
		if ruleStatus.FailStreak != 0 {
			t.Errorf("status for %q FailStreak = %d, want 0", ruleID, ruleStatus.FailStreak)
		}
	}
}
