package engine_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
	"github.com/peter-trerotola/monitaurus/internal/testkit"
)

// --- helpers ---------------------------------------------------------------

// errBrokenStream is what a [syncBuffer] fails with once its budget is spent.
var errBrokenStream = errors.New("broken stream")

func itoaTest(n int) string { return strconv.Itoa(n) }

// msg renders one chat message the way a tool would return it.
func msg(id, createdAt string) string {
	return `{"id":"` + id + `","createdAt":"` + createdAt + `"}`
}

// page renders one poll's answer: the page of messages a chat tool hands back
// on every call, newest last.
func page(messages ...string) string {
	return `{"messages":[` + strings.Join(messages, ",") + `]}`
}

// polls turns a list of page bodies into the observations a polling source
// produces, one observation per tick.
func polls(bodies ...string) []source.Observation {
	out := make([]source.Observation, 0, len(bodies))
	for _, b := range bodies {
		out = append(out, obs("mcp", "", b))
	}
	return out
}

// chatStream is the configuration the field request asked for, in this
// build's spelling: --items '.messages[]' --key .id --cursor .createdAt
// --emit new.
func chatStream(t *testing.T) engine.Stream {
	t.Helper()
	return newStream(t, ".messages[]", ".id", ".createdAt", engine.EmitNew)
}

func newStream(t *testing.T, items, key, cursor string, emit engine.EmitMode) engine.Stream {
	t.Helper()
	s := engine.Stream{Emit: emit}
	for _, p := range []struct {
		what string
		expr string
		into **match.Program
	}{
		{"items", items, &s.Items},
		{"key", key, &s.Key},
		{"cursor", cursor, &s.Cursor},
	} {
		if p.expr == "" {
			continue
		}
		prog, err := match.CompileProgram(p.what, p.expr)
		if err != nil {
			t.Fatalf("compile %s %q: %v", p.what, p.expr, err)
		}
		*p.into = prog
	}
	return s
}

// syncBuffer is a buffer safe to read while the engine is writing to it, so a
// test can watch the stream go quiet.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// fail, when positive, is the number of lines to accept before the
	// stream breaks, standing in for a consumer that went away mid-batch.
	fail  int
	lines int
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines++
	if b.fail > 0 && b.lines > b.fail {
		return 0, errBrokenStream
	}
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// releaseWhenQuiet releases the clock's held timers once every source has
// handed over its script *and* the event stream has stopped growing.
//
// A test that expects a timeout cannot simply release once the last
// observation was accepted: the engine still has to evaluate it, and
// checkpointing a cursor touches the disk. Waiting for quiet instead of for a
// fixed number of yields is what keeps these tests off the race.
func releaseWhenQuiet(clk *gatedClock, bufs []*syncBuffer, srcs ...*testkit.ScriptedSource) {
	go func() {
		for _, s := range srcs {
			for s.Emitted() < len(s.Emit) {
				runtime.Gosched()
			}
		}
		size := func() int {
			n := 0
			for _, b := range bufs {
				n += b.Len()
			}
			return n
		}
		// The stability window is generous on purpose. "Nothing has been
		// written for a while" is the only signal available here — a run
		// that legitimately reports nothing looks identical to one whose
		// goroutine has not been scheduled yet — and releasing the held
		// timeout early makes the run time out instead of reporting what
		// it was about to report. A loaded CI runner can stall a
		// goroutine for tens of milliseconds, so the quiet period is
		// measured in hundreds.
		last, stable := -1, 0
		for stable < 30 {
			time.Sleep(10 * time.Millisecond)
			if n := size(); n == last {
				stable++
				continue
			} else {
				last, stable = n, 0
			}
		}
		clk.Release()
	}()
}

// streamRun assembles a run over one polling source. count is the engine's
// match count: 1 is `wait`, a large number is `watch`.
type streamRun struct {
	stream   engine.Stream
	bodies   []string
	count    int
	st       *state.Store
	matchers []match.Matcher
	// failAfter breaks the event stream after this many lines, zero
	// meaning it never breaks.
	failAfter int

	out  *syncBuffer
	diag *syncBuffer
}

// run executes one run and returns its result with the decoded streams.
func (sr *streamRun) run(t *testing.T) (engine.Result, []event.Event, []event.Event) {
	t.Helper()
	sr.out = &syncBuffer{fail: sr.failAfter}
	sr.diag = &syncBuffer{}
	count := sr.count
	if count == 0 {
		count = 1
	}

	clk := newGatedClock()
	src := &testkit.ScriptedSource{Name: "mcp", Emit: polls(sr.bodies...)}

	opts := engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(sr.out, sr.diag),
		Count:   count,
		Timeout: time.Hour,
		State:   sr.st,
		// A run that means to be picked back up is a resumable run: the
		// alternative deletes its state on timeout, cursor included.
		// That is the shape an agent re-arming a wait uses, so it is
		// the shape these tests use.
		Resumable: sr.st != nil,
		Conditions: []engine.Condition{{
			Name:     "chat",
			Source:   src,
			Matchers: sr.matchers,
			Stream:   sr.stream,
		}},
		IncludePayload: true,
	}
	releaseWhenQuiet(clk, []*syncBuffer{sr.out, sr.diag}, src)
	res, _ := engine.Run(context.Background(), opts)
	return res, only(decode(t, sr.out.String()), event.KindMatch), decode(t, sr.diag.String())
}

// keysOf lists the item keys of a run's match events, which is the whole
// question these tests ask.
func keysOf(evs []event.Event) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.ItemKey)
	}
	return out
}

func cursorsOf(evs []event.Event) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Cursor)
	}
	return out
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// liveMatches drops replayed events, leaving the matches this run produced.
func liveMatches(evs []event.Event) []event.Event {
	var out []event.Event
	for _, ev := range evs {
		if !ev.Replay {
			out = append(out, ev)
		}
	}
	return out
}

func openStore(t *testing.T, dir, runID string) *state.Store {
	t.Helper()
	st, err := state.Open(dir, runID)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	return st
}

// --- the baseline ----------------------------------------------------------

// TestEmitNewBaselinesTheFirstPollAndReportsNothing is the headline promise:
// starting a watch on a chat does not replay the backlog.
func TestEmitNewBaselinesTheFirstPollAndReportsNothing(t *testing.T) {
	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(msg("m1", "2026-01-01T00:00:01Z"), msg("m2", "2026-01-01T00:00:02Z"))},
		count:  maxTestCount,
	}
	_, matches, diags := sr.run(t)

	if len(matches) != 0 {
		t.Errorf("the first poll emitted %d match(es); a baseline must emit none:\n%s",
			len(matches), sr.out.String())
	}
	logs := only(diags, event.KindLog)
	if len(logs) != 1 {
		t.Fatalf("want exactly one log event reporting the baseline, got %d:\n%s", len(logs), sr.diag.String())
	}
	if got := logs[0].Extracted[engine.MetaBaselineItems]; got != "2" {
		t.Errorf("baseline_items = %q, want \"2\"", got)
	}
	if !strings.Contains(logs[0].Message, "baseline") {
		t.Errorf("the baseline log does not say so: %q", logs[0].Message)
	}
	if got := logs[0].Cursor; got != "2026-01-01T00:00:02Z" {
		t.Errorf("the baseline log's cursor = %q, want the newest item's", got)
	}
}

// maxTestCount stands in for `watch`: a count no run reaches.
const maxTestCount = 1 << 30

// --- new items -------------------------------------------------------------

// TestEmitNewReportsOnlyItemsNewerThanTheCursor walks the field request's
// exact scenario: a baseline poll, then a poll whose page has grown.
func TestEmitNewReportsOnlyItemsNewerThanTheCursor(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	m2 := msg("m2", "2026-01-01T00:00:02Z")
	m3 := msg("m3", "2026-01-01T00:00:03Z")

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1, m2), page(m1, m2, m3)},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m3"}) {
		t.Errorf("reported %v, want only the unseen m3", keysOf(matches))
	}
	if len(matches) == 1 {
		if got := matches[0].Cursor; got != "2026-01-01T00:00:03Z" {
			t.Errorf("cursor = %q, want the item's own createdAt", got)
		}
		if !strings.Contains(string(matches[0].Payload), `"m3"`) {
			t.Errorf("payload is not the item: %s", matches[0].Payload)
		}
	}
}

// TestEmitNewEmitsEveryNewItemInCursorOrder pins the ordering: a poll that
// grew by three reports three matches, oldest first.
func TestEmitNewEmitsEveryNewItemInCursorOrder(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	// Deliberately out of order in the payload, so the ordering under test
	// is the cursor's and not the array's.
	grown := page(m1, msg("m4", "2026-01-01T00:00:04Z"), msg("m2", "2026-01-01T00:00:02Z"), msg("m3", "2026-01-01T00:00:03Z"))

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), grown},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m2", "m3", "m4"}) {
		t.Errorf("reported %v, want m2, m3, m4 in cursor order", keysOf(matches))
	}
}

// TestEmitNewWaitEmitsEveryNewItemBeforeExiting is the guarantee an agent
// harness re-arming a `wait` depends on: one wake reports *every* item that is
// currently new, never just the first.
func TestEmitNewWaitEmitsEveryNewItemBeforeExiting(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	grown := page(m1, msg("m2", "2026-01-01T00:00:02Z"), msg("m3", "2026-01-01T00:00:03Z"), msg("m4", "2026-01-01T00:00:04Z"))

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), grown},
		count:  1, // `wait`: one match satisfies the run
	}
	res, matches, _ := sr.run(t)

	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	if !equalStrings(keysOf(matches), []string{"m2", "m3", "m4"}) {
		t.Errorf("a wait reported %v; every currently-new item must be emitted before it exits",
			keysOf(matches))
	}
}

// TestEmitNewWaitRearmedReportsNothingUntilSomethingArrives is the other half
// of the re-arm loop: picking the same run id back up replays nothing.
func TestEmitNewWaitRearmedReportsNothingUntilSomethingArrives(t *testing.T) {
	dir := t.TempDir()
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	m2 := msg("m2", "2026-01-01T00:00:02Z")

	first := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), page(m1, m2)},
		count:  1,
		st:     openStore(t, dir, "rearm"),
	}
	if _, matches, _ := first.run(t); !equalStrings(keysOf(matches), []string{"m2"}) {
		t.Fatalf("first wait reported %v, want m2", keysOf(matches))
	}

	// Re-armed against an unchanged page: nothing is new.
	second := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1, m2), page(m1, m2)},
		count:  1,
		st:     openStore(t, dir, "rearm"),
	}
	_, matches, diags := second.run(t)
	if got := liveMatches(matches); len(got) != 0 {
		t.Errorf("the re-armed wait reported %v, want nothing new", keysOf(got))
	}
	for _, d := range only(diags, event.KindLog) {
		if strings.Contains(d.Message, "baseline") {
			t.Errorf("a resumed run must not baseline again:\n%s", second.diag.String())
		}
	}

	// Now a third message arrives, and the re-armed wait fires on it.
	third := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1, m2, msg("m3", "2026-01-01T00:00:03Z"))},
		count:  1,
		st:     openStore(t, dir, "rearm"),
	}
	_, matches, _ = third.run(t)
	if !equalStrings(keysOf(liveMatches(matches)), []string{"m3"}) {
		t.Errorf("reported %v, want m3", keysOf(liveMatches(matches)))
	}
}

// --- ties and identity -----------------------------------------------------

// TestEmitNewDedupesTheTieAtTheCursorBoundary is the agent's exact concern:
// two messages share a timestamp, one was delivered, the other was not.
func TestEmitNewDedupesTheTieAtTheCursorBoundary(t *testing.T) {
	const tie = "2026-01-01T00:00:02Z"
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	m2 := msg("m2", tie)
	m3 := msg("m3", tie) // same instant as m2, but not yet seen

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1, m2), page(m1, m2, m3)},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m3"}) {
		t.Errorf("reported %v: the sibling at the cursor must be reported once, and m2 not again",
			keysOf(matches))
	}
}

// TestEmitNewKeyBeatsCursorAtTheBoundary covers the tool that restates an item
// it already delivered with a *later* timestamp. Identity is the more
// trustworthy of the two statements, so the item does not come back.
func TestEmitNewKeyBeatsCursorAtTheBoundary(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	m2 := msg("m2", "2026-01-01T00:00:02Z")
	// The same id, drifting forward in time.
	m2Later := msg("m2", "2026-01-01T00:00:09Z")

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), page(m1, m2), page(m1, m2Later)},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m2"}) {
		t.Errorf("reported %v: an already-delivered key must not return on a future cursor",
			keysOf(matches))
	}
}

// TestEmitNewCollapsesSameKeyWithinOnePoll pins the squash semantics a content
// key buys: ten identical messages in one poll are one thing that happened.
func TestEmitNewCollapsesSameKeyWithinOnePoll(t *testing.T) {
	first := `{"text":"boot","createdAt":"2026-01-01T00:00:01Z"}`
	repeat := func(ts string) string {
		return `{"text":"disk full","createdAt":"` + ts + `"}`
	}
	grown := page(first,
		repeat("2026-01-01T00:00:02Z"),
		repeat("2026-01-01T00:00:03Z"),
		repeat("2026-01-01T00:00:04Z"))

	sr := &streamRun{
		// Keyed by content, not by id: that is what asks for the squash.
		stream: newStream(t, ".messages[]", ".text", ".createdAt", engine.EmitNew),
		bodies: []string{page(first), grown},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"disk full"}) {
		t.Fatalf("reported %v, want one emission for the repeated content", keysOf(matches))
	}
	if got := matches[0].Extracted[engine.MetaDupsCollapsed]; got != "2" {
		t.Errorf("dups_collapsed = %q, want \"2\" (three siblings, one reported)", got)
	}
	if got := matches[0].Cursor; got != "2026-01-01T00:00:04Z" {
		t.Errorf("cursor = %q, want the newest of the collapsed siblings", got)
	}
}

// TestEmitNewKeyedByIDDoesNotCollapseDistinctItems is the other side of the
// same coin: with a unique key, collapsing is a no-op.
func TestEmitNewKeyedByIDDoesNotCollapseDistinctItems(t *testing.T) {
	same := func(id, ts string) string {
		return `{"id":"` + id + `","text":"disk full","createdAt":"` + ts + `"}`
	}
	m1 := same("m1", "2026-01-01T00:00:01Z")
	grown := page(m1, same("m2", "2026-01-01T00:00:02Z"), same("m3", "2026-01-01T00:00:03Z"))

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), grown},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m2", "m3"}) {
		t.Errorf("reported %v, want both distinct ids", keysOf(matches))
	}
	for _, ev := range matches {
		if _, ok := ev.Extracted[engine.MetaDupsCollapsed]; ok {
			t.Errorf("item %q carries dups_collapsed, but nothing was collapsed", ev.ItemKey)
		}
	}
}

// --- restarts --------------------------------------------------------------

// TestEmitNewResumesFromThePersistedCursor proves the cursor outlives the
// process: a reconnect retains it rather than re-baselining.
func TestEmitNewResumesFromThePersistedCursor(t *testing.T) {
	dir := t.TempDir()
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	m2 := msg("m2", "2026-01-01T00:00:02Z")

	first := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1)},
		count:  maxTestCount,
		st:     openStore(t, dir, "resume"),
	}
	if _, matches, _ := first.run(t); len(matches) != 0 {
		t.Fatalf("the baseline run reported %v", keysOf(matches))
	}

	// A fresh store over the same file is a fresh process over the same
	// run id, which is what a reconnect is.
	second := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1, m2)},
		count:  maxTestCount,
		st:     openStore(t, dir, "resume"),
	}
	_, matches, diags := second.run(t)

	if !equalStrings(keysOf(liveMatches(matches)), []string{"m2"}) {
		t.Errorf("after a restart the run reported %v, want only m2", keysOf(liveMatches(matches)))
	}
	if logs := only(diags, event.KindLog); len(logs) != 0 {
		t.Errorf("a restart must not baseline again, got %d log event(s):\n%s", len(logs), second.diag.String())
	}
}

// TestEmitNewKilledMidBatchResumesAtTheUndeliveredItem is the invariant the
// cursor's placement exists for: it never runs ahead of an item a consumer has
// not seen. The stream is broken after the first of three items, which is what
// a kill mid-batch looks like from the engine's side.
func TestEmitNewKilledMidBatchResumesAtTheUndeliveredItem(t *testing.T) {
	dir := t.TempDir()
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	grown := page(m1, msg("m2", "2026-01-01T00:00:02Z"), msg("m3", "2026-01-01T00:00:03Z"), msg("m4", "2026-01-01T00:00:04Z"))

	// Baseline first, in its own process.
	baseline := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1)},
		count:  maxTestCount,
		st:     openStore(t, dir, "killed"),
	}
	if _, matches, _ := baseline.run(t); len(matches) != 0 {
		t.Fatalf("the baseline run reported %v", keysOf(matches))
	}

	// Now a poll with three new items, against a stream that dies after
	// the first match line. The open event is written first, so the budget
	// is two lines.
	dying := &streamRun{
		stream:    chatStream(t),
		bodies:    []string{grown},
		count:     maxTestCount,
		st:        openStore(t, dir, "killed"),
		failAfter: 2,
	}
	_, matches, _ := dying.run(t)
	if !equalStrings(keysOf(matches), []string{"m2"}) {
		t.Fatalf("the dying run wrote %v, want just m2 before the stream broke", keysOf(matches))
	}

	// Restarted, it must deliver m3 and m4 — and not m2 again, other than
	// as the documented replay of an unacknowledged event.
	restarted := &streamRun{
		stream: chatStream(t),
		bodies: []string{grown},
		count:  maxTestCount,
		st:     openStore(t, dir, "killed"),
	}
	_, matches, _ = restarted.run(t)
	if !equalStrings(keysOf(liveMatches(matches)), []string{"m3", "m4"}) {
		t.Errorf("the restarted run reported %v, want m3 and m4", keysOf(liveMatches(matches)))
	}
	for _, ev := range liveMatches(matches) {
		if ev.ItemKey == "m2" {
			t.Error("m2 was delivered twice: the cursor did not record the item it wrote")
		}
	}
}

// --- items, matchers and backward compatibility ----------------------------

// TestItemsSplitsThePayloadAndRunsMatchersPerItem proves --items works on its
// own, with the default emit mode: the matcher sees one item at a time.
func TestItemsSplitsThePayloadAndRunsMatchersPerItem(t *testing.T) {
	body := page(
		`{"id":"m1","text":"hello"}`,
		`{"id":"m2","text":"ship it"}`,
		`{"id":"m3","text":"ship it too"}`)

	shipIt, err := match.Compile(match.Spec{Kind: match.KindJQ, Pattern: `.text | test("ship it")`})
	if err != nil {
		t.Fatalf("compile matcher: %v", err)
	}

	sr := &streamRun{
		stream:   newStream(t, ".messages[]", ".id", "", engine.EmitAll),
		bodies:   []string{body},
		count:    maxTestCount,
		matchers: []match.Matcher{shipIt},
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m2", "m3"}) {
		t.Errorf("reported %v: the matcher must run per item, not against the whole page",
			keysOf(matches))
	}
	for _, ev := range matches {
		if strings.Contains(string(ev.Payload), "messages") {
			t.Errorf("payload is the whole page, not the item: %s", ev.Payload)
		}
	}
}

// TestEmitDefaultIsUnchanged is the backward-compatibility test: a condition
// with no streaming fields behaves exactly as it did before they existed —
// one match per observation, no item_key, no cursor.
func TestEmitDefaultIsUnchanged(t *testing.T) {
	sr := &streamRun{
		bodies:   []string{page(msg("m1", "1")), page(msg("m1", "1"))},
		count:    maxTestCount,
		matchers: []match.Matcher{alwaysMatch()},
	}
	_, matches, diags := sr.run(t)

	if len(matches) != 2 {
		t.Errorf("got %d matches, want one per observation", len(matches))
	}
	for _, ev := range matches {
		if ev.ItemKey != "" || ev.Cursor != "" {
			t.Errorf("a condition with no streaming fields carried item_key=%q cursor=%q",
				ev.ItemKey, ev.Cursor)
		}
	}
	if logs := only(diags, event.KindLog); len(logs) != 0 {
		t.Errorf("the default mode baselined something:\n%s", sr.diag.String())
	}
}

// TestEmitNewWithNoMatcherReportsEveryNewItem is "wake me on anything new",
// which is the shape with no matcher at all.
func TestEmitNewWithNoMatcherReportsEveryNewItem(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{page(m1), page(m1, msg("m2", "2026-01-01T00:00:02Z"))},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)
	if !equalStrings(keysOf(matches), []string{"m2"}) {
		t.Errorf("reported %v, want m2", keysOf(matches))
	}
}

// TestEmitNewDeclinedItemsDoNotBlockTheCursor pins the interplay with
// matchers: an item the matchers reject is accounted for, so it neither
// reappears nor holds the stream back.
func TestEmitNewDeclinedItemsDoNotBlockTheCursor(t *testing.T) {
	onlyAlerts, err := match.Compile(match.Spec{Kind: match.KindJQ, Pattern: `.kind == "alert"`})
	if err != nil {
		t.Fatalf("compile matcher: %v", err)
	}
	item := func(id, kind, ts string) string {
		return `{"id":"` + id + `","kind":"` + kind + `","createdAt":"` + ts + `"}`
	}
	m1 := item("m1", "chatter", "2026-01-01T00:00:01Z")
	grown := page(m1,
		item("m2", "chatter", "2026-01-01T00:00:02Z"),
		item("m3", "alert", "2026-01-01T00:00:03Z"))

	sr := &streamRun{
		stream:   chatStream(t),
		bodies:   []string{page(m1), grown, grown},
		count:    maxTestCount,
		matchers: []match.Matcher{onlyAlerts},
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m3"}) {
		t.Errorf("reported %v, want the alert once: a declined item must be consumed, not repeated",
			keysOf(matches))
	}
	if len(matches) == 1 && matches[0].Cursor != "2026-01-01T00:00:03Z" {
		t.Errorf("cursor = %q, want the alert's own", matches[0].Cursor)
	}
}

// TestCursorOnANumericSequence proves a sequence number orders numerically,
// so poll 9 does not outrank poll 10.
func TestCursorOnANumericSequence(t *testing.T) {
	item := func(id string, seq int) string {
		return `{"id":"` + id + `","seq":` + itoaTest(seq) + `}`
	}
	nine := page(item("m9", 9))
	ten := page(item("m9", 9), item("m10", 10))

	sr := &streamRun{
		stream: newStream(t, ".messages[]", ".id", ".seq", engine.EmitNew),
		bodies: []string{nine, ten},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m10"}) {
		t.Errorf("reported %v, want m10: 10 is after 9, not before it", keysOf(matches))
	}
	if len(matches) == 1 && !equalStrings(cursorsOf(matches), []string{"10"}) {
		t.Errorf("cursor = %v, want \"10\"", cursorsOf(matches))
	}
}

// TestEmitNewReportsAMissingCursorOnce makes a misspelled --cursor visible:
// such an item would otherwise be silently dropped for ever.
func TestEmitNewReportsAMissingCursorOnce(t *testing.T) {
	m1 := msg("m1", "2026-01-01T00:00:01Z")
	sr := &streamRun{
		stream: newStream(t, ".messages[]", ".id", ".createdAtt", engine.EmitNew),
		bodies: []string{page(m1), page(m1, msg("m2", "2026-01-01T00:00:02Z"))},
		count:  maxTestCount,
	}
	_, _, diags := sr.run(t)

	errs := only(diags, event.KindError)
	if len(errs) != 1 {
		t.Fatalf("want exactly one diagnostic about the missing cursor, got %d:\n%s",
			len(errs), sr.diag.String())
	}
	if !strings.Contains(errs[0].Message, "cursor") {
		t.Errorf("the diagnostic does not name the cursor: %q", errs[0].Message)
	}
}

// TestItemsRejectsANonJSONPayload: a condition that asked for items and got
// text is told so, rather than having the whole body matched as if nothing had
// been configured.
func TestItemsRejectsANonJSONPayload(t *testing.T) {
	sr := &streamRun{
		stream: newStream(t, ".messages[]", "", "", engine.EmitAll),
		bodies: []string{"not json at all"},
		count:  maxTestCount,
	}
	_, matches, diags := sr.run(t)

	if len(matches) != 0 {
		t.Errorf("an unsplittable payload produced %d match(es)", len(matches))
	}
	// The diagnosis is a log rather than an error, and it is the loud
	// once-per-run explanation the non-JSON trap exists to give: it names
	// the offending byte and the likeliest cause. See notjson.go.
	logs := only(diags, event.KindLog)
	if len(logs) != 1 || !strings.Contains(logs[0].Message, "body is not JSON") {
		t.Errorf("want one diagnostic naming the unparseable body, got:\n%s", sr.diag.String())
	}
	if !strings.Contains(logs[0].Message, "first byte") {
		t.Errorf("the diagnostic does not name the offending byte: %q", logs[0].Message)
	}
}

// --- the resumable outbox versus --emit new --------------------------------
//
// These pin the defect a production operator reported against v2.2.0:
// restarting a long-lived `watch --emit new` on an existing run ID replayed 28
// retained outbox events that the run had already delivered. The outbox exists
// for the crash window between checkpointing an event and writing it, and it
// must keep covering that window — but it must never restate an item the
// delivery cursor proves was printed, because "an item is reported once" is
// the whole promise of --emit new.

// chatPage renders a page of n messages, m1..mn, one second apart, in the
// shape the reported monitor polled.
func chatPage(n int) string {
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, msg("m"+itoaTest(i), "2026-01-01T00:00:"+pad2(i)+"Z"))
	}
	return page(out...)
}

// pad2 renders a second-of-minute as two digits so the cursor values sort
// lexicographically the way real RFC 3339 timestamps do.
func pad2(n int) string {
	if n < 10 {
		return "0" + itoaTest(n)
	}
	return itoaTest(n)
}

// TestEmitNewRestartDoesNotReplayRetainedOutboxEvents is the reported
// scenario, at its reported size: one message baselines the run, 28 more
// arrive and are delivered, nothing acknowledges them, and the process is
// restarted on the same run ID. The restart must report nothing at all.
func TestEmitNewRestartDoesNotReplayRetainedOutboxEvents(t *testing.T) {
	dir := t.TempDir()

	// The first run baselines on one message, then delivers 28.
	first := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(1), chatPage(29)},
		count:  maxTestCount,
		st:     openStore(t, dir, "lead-stream"),
	}
	_, matches, _ := first.run(t)
	if got := len(liveMatches(matches)); got != 28 {
		t.Fatalf("the first run delivered %d match(es), want 28:\n%s", got, first.out.String())
	}
	if pending := first.st.Pending(); pending != 28 {
		t.Fatalf("outbox holds %d unacknowledged event(s), want 28", pending)
	}

	// The restart sees the same page and no acknowledgement. Every retained
	// event is behind the stored cursor, so none of them may be re-emitted.
	second := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(29), chatPage(29)},
		count:  maxTestCount,
		st:     openStore(t, dir, "lead-stream"),
	}
	_, matches, diags := second.run(t)
	if len(matches) != 0 {
		t.Errorf("the restart emitted %d event(s), want none; replays were %v",
			len(matches), keysOf(matches))
	}

	// The suppressed entries are dropped rather than carried: an outbox
	// that replayed-and-suppressed forever would never let the state file
	// shrink.
	if pending := second.st.Pending(); pending != 0 {
		t.Errorf("outbox still holds %d proven-delivered event(s), want 0", pending)
	}
	if !anyLogContains(diags, "28 retained event(s) were already delivered") {
		t.Errorf("the restart did not report what it suppressed:\n%s", second.diag.String())
	}
}

// TestEmitNewRestartStillReportsItemsThatArrivedWhileItWasDown checks the
// suppression is scoped to what was delivered: an item newer than the stored
// cursor is still new after a restart, which is the reason the cursor is
// persisted at all.
func TestEmitNewRestartStillReportsItemsThatArrivedWhileItWasDown(t *testing.T) {
	dir := t.TempDir()

	first := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(1), chatPage(29)},
		count:  maxTestCount,
		st:     openStore(t, dir, "lead-stream"),
	}
	first.run(t)

	second := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(30), chatPage(30)},
		count:  maxTestCount,
		st:     openStore(t, dir, "lead-stream"),
	}
	_, matches, _ := second.run(t)
	if got := keysOf(liveMatches(matches)); !equalStrings(got, []string{"m30"}) {
		t.Errorf("the restart reported %v, want only the message that arrived while it was down", got)
	}
	if replays := len(matches) - len(liveMatches(matches)); replays != 0 {
		t.Errorf("the restart replayed %d already-delivered event(s), want 0", replays)
	}
}

// TestOutboxStillReplaysAnEventTheCursorDoesNotCover is the other half of the
// contract, and the reason the fix is a cursor test rather than a blanket
// "never replay under --emit new".
//
// The outbox exists for the window between checkpointing an event and writing
// it to stdout. An event lost in that window was never delivered, so the
// cursor never advanced past it — it sits at or above the mark with its key
// unrecorded. Such an event must still be replayed, and must still say so.
func TestOutboxStillReplaysAnEventTheCursorDoesNotCover(t *testing.T) {
	dir := t.TempDir()
	st := openStore(t, dir, "crashed")

	// A run that delivered up to m2 and then died after checkpointing m3
	// but before printing it.
	if err := st.SetCursor("chat", state.Cursor{
		Baselined: true,
		Value:     "2026-01-01T00:00:02Z",
		Keys:      []string{"m2"},
	}); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	lost := event.New(event.KindMatch, time.Unix(0, 0).UTC())
	lost.Condition = "chat"
	lost.ItemKey = "m3"
	lost.Cursor = "2026-01-01T00:00:03Z"
	if _, err := st.Checkpoint(lost); err != nil {
		t.Fatalf("checkpoint the lost event: %v", err)
	}

	sr := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(3), chatPage(3)},
		count:  maxTestCount,
		st:     openStore(t, dir, "crashed"),
	}
	_, matches, _ := sr.run(t)

	replays := 0
	for _, ev := range matches {
		if ev.Replay {
			replays++
			if ev.ItemKey != "m3" {
				t.Errorf("replayed %q, want the event lost in the crash window", ev.ItemKey)
			}
		}
	}
	if replays != 1 {
		t.Fatalf("want the uncovered event replayed exactly once, got %d replay(s):\n%s",
			replays, sr.out.String())
	}
}

// TestAckDropsRetainedEventsOnRestart records exactly what --ack covers: it is
// a watermark over sequence numbers, so acknowledging the highest sequence the
// consumer processed drops that entry and every earlier one from the outbox.
// It is independent of the cursor suppression above, and remains the way a
// consumer retires events a run cannot prove were delivered.
func TestAckDropsRetainedEventsOnRestart(t *testing.T) {
	dir := t.TempDir()

	first := &streamRun{
		stream: chatStream(t),
		bodies: []string{chatPage(1), chatPage(29)},
		count:  maxTestCount,
		st:     openStore(t, dir, "acked"),
	}
	_, matches, _ := first.run(t)
	last := matches[len(matches)-1].Seq
	if last != 28 {
		t.Fatalf("the last delivered event has seq %d, want 28", last)
	}

	st := openStore(t, dir, "acked")
	if err := st.Ack(last); err != nil {
		t.Fatalf("ack %d: %v", last, err)
	}
	if pending := st.Pending(); pending != 0 {
		t.Errorf("after --ack %d the outbox holds %d event(s), want 0", last, pending)
	}
	if got := st.Acked(); got != last {
		t.Errorf("acknowledged watermark = %d, want %d", got, last)
	}
}

// anyLogContains reports whether some log event's message contains want.
func anyLogContains(diags []event.Event, want string) bool {
	for _, ev := range only(diags, event.KindLog) {
		if strings.Contains(ev.Message, want) {
			return true
		}
	}
	return false
}
