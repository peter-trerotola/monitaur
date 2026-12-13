package engine_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
	"github.com/peter-trerotola/monitaurus/internal/testkit"
)

// --- a clock the test fires by hand ---------------------------------------
//
// The absence tests are about the order of two things — a match arriving and a
// window expiring — so neither may happen on its own schedule. This clock
// hands out timers that fire only when the test says so, and a Now() the test
// advances explicitly, which is what makes "a match reset the window" a
// deterministic assertion rather than a race.

type armedClock struct {
	mu     sync.Mutex
	now    time.Time
	armed  []chan time.Time
	spans  []time.Duration
	fireCh chan struct{}
}

func newArmedClock() *armedClock {
	return &armedClock{
		now:    time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC),
		fireCh: make(chan struct{}, 64),
	}
}

func (c *armedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *armedClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.armed = append(c.armed, ch)
	c.spans = append(c.spans, d)
	c.mu.Unlock()
	// Announce the arming so a test can wait for the engine to be ready
	// for the next shot instead of guessing.
	select {
	case c.fireCh <- struct{}{}:
	default:
	}
	return ch
}

// Advance moves the clock forward without firing anything.
func (c *armedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// AwaitArm blocks until the engine has armed at least n timers. Every test
// here waits for the arming before moving the clock, because a clock advanced
// *before* a window is armed moves the window with it and nothing expires.
func (c *armedClock) AwaitArm(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		c.mu.Lock()
		armed := len(c.spans)
		c.mu.Unlock()
		if armed >= n {
			return
		}
		select {
		case <-c.fireCh:
		case <-deadline:
			t.Fatalf("only %d timer(s) armed, want %d", armed, n)
		}
	}
}

// FireNext fires the most recently armed timer, waiting for one to exist.
func (c *armedClock) FireNext(t *testing.T) {
	t.Helper()
	c.AwaitArm(t, 1)
	c.mu.Lock()
	n := len(c.armed)
	if n == 0 {
		c.mu.Unlock()
		t.Fatal("every armed timer has already been fired")
	}
	ch := c.armed[n-1]
	c.armed = c.armed[:n-1]
	now := c.now
	c.mu.Unlock()
	ch <- now
}

// Spans returns every duration the engine asked to wait for.
func (c *armedClock) Spans() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.spans...)
}

// syncBuf is a buffer safe to read while the engine writes to it, so a test
// can wait for an event to have been emitted.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// awaitEvents blocks until the stream holds at least n events of kind k.
func (s *syncBuf) awaitEvents(t *testing.T, k string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Count(s.String(), `"event":"`+k+`"`) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d %s event(s); stream holds:\n%s", n, k, s.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// blocking is a source that emits what it is given and then stays open, which
// is what every push source does and what an absence window is measured over.
func blocking(name string, obsv ...source.Observation) *testkit.ScriptedSource {
	return &testkit.ScriptedSource{Name: name, Emit: obsv}
}

// pokeSource hands over observations only when the test says so, which is
// what makes the interleaving of a heartbeat and a window expiry an assertion
// rather than a race.
type pokeSource struct {
	name string
	in   chan source.Observation
}

func newPokeSource(name string) *pokeSource {
	return &pokeSource{name: name, in: make(chan source.Observation)}
}

func (p *pokeSource) Identity() string { return p.name }

func (p *pokeSource) Run(ctx context.Context, out chan<- source.Observation) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case o := <-p.in:
			select {
			case out <- o:
			case <-ctx.Done():
				return nil
			}
		}
	}
}

// Poke delivers one observation, blocking until the engine takes it.
func (p *pokeSource) Poke(t *testing.T, o source.Observation) {
	t.Helper()
	select {
	case p.in <- o:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine never took the observation")
	}
}

// --- absence ---------------------------------------------------------------

// TestAbsenceFiresWhenNothingMatchesWithinTheWindow is the dead man's switch:
// the silence itself is the event, it is reported as a match carrying
// absence:true, and `wait` exits 0 because that silence is what was awaited.
func TestAbsenceFiresWhenNothingMatchesWithinTheWindow(t *testing.T) {
	clk := newArmedClock()
	var out syncBuf

	done := make(chan engine.Result, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		res, err := engine.Run(ctx, engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(&out, nil),
			Absent:  true,
			Window:  90 * time.Second,
			Conditions: []engine.Condition{{
				Name:     "heartbeat",
				Source:   blocking("pg"),
				Matchers: []match.Matcher{alwaysMatch()},
			}},
		})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()

	clk.AwaitArm(t, 1)
	clk.Advance(90 * time.Second)
	clk.FireNext(t)

	res := <-done
	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code %d, want %d: an absence that fires is the awaited event",
			res.ExitCode, engine.ExitMatched)
	}
	if res.Reason != "absent" {
		t.Errorf("reason %q, want %q", res.Reason, "absent")
	}
	if res.Matches != 1 {
		t.Errorf("Matches = %d, want 1", res.Matches)
	}

	evs := decode(t, out.String())
	matches := only(evs, event.KindMatch)
	if len(matches) != 1 {
		t.Fatalf("got %d match events, want 1:\n%s", len(matches), out.String())
	}
	m := matches[0]
	if m.Extracted[engine.MetaAbsence] != "true" {
		t.Errorf("extracted[%s] = %q, want \"true\"", engine.MetaAbsence, m.Extracted[engine.MetaAbsence])
	}
	if m.Extracted[engine.MetaWindow] != "1m30s" {
		t.Errorf("extracted[%s] = %q, want \"1m30s\"", engine.MetaWindow, m.Extracted[engine.MetaWindow])
	}
	if m.Extracted[engine.MetaLastMatch] != "null" {
		t.Errorf("extracted[%s] = %q, want \"null\": nothing had matched yet",
			engine.MetaLastMatch, m.Extracted[engine.MetaLastMatch])
	}
	if m.Condition != "heartbeat" {
		t.Errorf("condition %q, want %q", m.Condition, "heartbeat")
	}
	if m.Seq != 1 {
		t.Errorf("seq %d, want 1: an absence is numbered like any match", m.Seq)
	}
	if len(m.Payload) != 0 {
		t.Errorf("an absence event carries a payload %q; there is no observation to report", m.Payload)
	}
}

// TestAMatchResetsTheAbsenceTimer is the other half of the contract: a
// heartbeat that arrives keeps the switch from tripping, and the window is
// measured from that heartbeat rather than from the start of the run.
func TestAMatchResetsTheAbsenceTimer(t *testing.T) {
	clk := newArmedClock()
	var out syncBuf
	beats := newPokeSource("pg")

	done := make(chan engine.Result, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		res, err := engine.Run(ctx, engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(&out, nil),
			Absent:  true,
			Window:  90 * time.Second,
			Conditions: []engine.Condition{{
				Name:     "heartbeat",
				Source:   beats,
				Matchers: []match.Matcher{alwaysMatch()},
			}},
		})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()

	// The heartbeat lands 30 seconds into the window...
	clk.AwaitArm(t, 1)
	clk.Advance(30 * time.Second)
	beats.Poke(t, obs("pg", "", `{"beat":1}`))
	out.awaitEvents(t, "match", 1)
	beatAt := clk.Now()

	// ...so when the original 90-second deadline expires, only 60 seconds
	// of silence have passed and the window is re-armed for the remaining
	// 30 rather than fired.
	clk.Advance(60 * time.Second)
	clk.FireNext(t)
	// Waiting for the second arming is what proves the engine took the
	// re-arm branch rather than the fire branch, before anything is
	// asserted about what it did or did not emit.
	clk.AwaitArm(t, 2)
	if n := strings.Count(out.String(), `"absence":"true"`); n != 0 {
		t.Fatalf("absence fired %d time(s) despite a heartbeat inside the window:\n%s", n, out.String())
	}

	clk.Advance(30 * time.Second)
	clk.FireNext(t)
	res := <-done

	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	evs := decode(t, out.String())
	matches := only(evs, event.KindMatch)
	if len(matches) != 2 {
		t.Fatalf("got %d match events, want 2 (the heartbeat and the absence):\n%s", len(matches), out.String())
	}
	if matches[0].Extracted[engine.MetaAbsence] != "" {
		t.Error("the heartbeat's own match event claims to be an absence")
	}
	last := matches[1].Extracted[engine.MetaLastMatch]
	if want := beatAt.UTC().Format(time.RFC3339Nano); last != want {
		t.Errorf("extracted[%s] = %q, want the heartbeat's time %q", engine.MetaLastMatch, last, want)
	}

	// The re-arm asked for the remainder of the window, not a fresh one:
	// that is what makes the window measure silence rather than wall time.
	if spans := clk.Spans(); len(spans) < 2 || spans[1] != 30*time.Second {
		t.Errorf("re-armed for %v, want the remaining 30s (spans: %v)", spans, spans)
	}
}

// TestWatchReArmsTheAbsenceWindow pins the `watch` half: an unreachable match
// count means every silence is reported, one event per window.
func TestWatchReArmsTheAbsenceWindow(t *testing.T) {
	clk := newArmedClock()
	var out syncBuf

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(ctx, engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(&out, nil),
			Absent:  true,
			Window:  time.Minute,
			// What `watch` passes: a count no run can reach.
			Count: int(^uint(0) >> 1),
			Conditions: []engine.Condition{{
				Name:     "heartbeat",
				Source:   blocking("webhook"),
				Matchers: []match.Matcher{alwaysMatch()},
			}},
		})
		done <- res
	}()

	for i := range 3 {
		clk.AwaitArm(t, i+1)
		clk.Advance(time.Minute)
		clk.FireNext(t)
		out.awaitEvents(t, "match", i+1)
	}
	cancel()
	res := <-done

	if res.Matches != 3 {
		t.Errorf("Matches = %d, want 3: a watch reports every window", res.Matches)
	}
	for i, m := range only(decode(t, out.String()), event.KindMatch) {
		if m.Extracted[engine.MetaAbsence] != "true" {
			t.Errorf("match %d is not an absence event", i)
		}
	}
}

// TestAbsenceWithEmitNewIsAboutTheAbsenceOfNewItems pins the composition with
// the stateful modes, which is the one that could plausibly have gone the
// other way: a source that keeps restating the same items is silent as far as
// `--emit new` is concerned, so the absence still fires.
func TestAbsenceWithEmitNewIsAboutTheAbsenceOfNewItems(t *testing.T) {
	clk := newArmedClock()
	var out syncBuf

	const page = `{"messages":[{"id":"a"},{"id":"b"}]}`
	items, err := match.CompileProgram("items", ".messages[]")
	if err != nil {
		t.Fatalf("compile items: %v", err)
	}
	key, err := match.CompileProgram("key", ".id")
	if err != nil {
		t.Fatalf("compile key: %v", err)
	}

	done := make(chan engine.Result, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		res, err := engine.Run(ctx, engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(&out, nil),
			Absent:  true,
			Window:  time.Minute,
			Conditions: []engine.Condition{{
				Name: "chat",
				// The same page, three times: a baseline and two
				// polls with nothing new in them.
				Source:   blocking("mcp", obs("mcp", "", page), obs("mcp", "", page), obs("mcp", "", page)),
				Matchers: []match.Matcher{alwaysMatch()},
				Stream:   engine.Stream{Items: items, Key: key, Emit: engine.EmitNew},
			}},
		})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()

	clk.AwaitArm(t, 1)
	clk.Advance(time.Minute)
	clk.FireNext(t)
	res := <-done

	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 1 {
		t.Fatalf("got %d match events, want only the absence:\n%s", len(matches), out.String())
	}
	if matches[0].Extracted[engine.MetaLastMatch] != "null" {
		t.Errorf("extracted[%s] = %q, want \"null\": no *new* item ever arrived",
			engine.MetaLastMatch, matches[0].Extracted[engine.MetaLastMatch])
	}
}

// --- window aggregation ----------------------------------------------------

// runMinCount runs a min-count condition over a fixed script and returns the
// events it produced. Observations are all delivered inside one window,
// because the clock only moves when a test moves it.
func runMinCount(t *testing.T, opts engine.Options, cond engine.Condition) ([]event.Event, engine.Result) {
	t.Helper()
	clk := newArmedClock()
	var out syncBuf
	opts.Clock = clk
	opts.Encoder = event.NewEncoder(&out, nil)
	opts.Conditions = []engine.Condition{cond}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := engine.Run(ctx, opts)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run: %v", err)
	}
	return decode(t, out.String()), res
}

// TestMinCountFiresOnlyOnTheNthMatchInTheWindow is the rate primitive: the
// matches below the threshold are still reported — they are real — but only
// the one that completes the count ends the wait, and only it carries the
// aggregate fields.
func TestMinCountFiresOnlyOnTheNthMatchInTheWindow(t *testing.T) {
	var script []source.Observation
	for range 5 {
		script = append(script, obs("pg", "", `{"alert":"disk full"}`))
	}

	evs, res := runMinCount(t,
		engine.Options{MinCount: 5, Window: 10 * time.Minute},
		engine.Condition{
			Name:     "alerts",
			Source:   blocking("pg", script...),
			Matchers: []match.Matcher{alwaysMatch()},
		})

	if res.ExitCode != engine.ExitMatched {
		t.Fatalf("exit code %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	matches := only(evs, event.KindMatch)
	if len(matches) != 5 {
		t.Fatalf("got %d match events, want 5", len(matches))
	}
	for i, m := range matches[:4] {
		if m.Extracted[engine.MetaCount] != "" {
			t.Errorf("match %d carries count %q before the threshold was reached",
				i, m.Extracted[engine.MetaCount])
		}
	}
	fired := matches[4]
	if fired.Extracted[engine.MetaCount] != "5" {
		t.Errorf("extracted[%s] = %q, want \"5\"", engine.MetaCount, fired.Extracted[engine.MetaCount])
	}
	if fired.Extracted[engine.MetaWindow] != "10m0s" {
		t.Errorf("extracted[%s] = %q, want \"10m0s\"", engine.MetaWindow, fired.Extracted[engine.MetaWindow])
	}
	if fired.Extracted[engine.MetaAbsence] != "" {
		t.Error("a rate event claims to be an absence event")
	}
}

// TestMinCountCountsTotalMatchesWhileFingerprintStillAnnotates pins the
// compose rule that could have gone either way: the window counts *total*
// matches, not distinct fingerprints. Recurrence counting annotates the same
// events it always did, and changes none of the arithmetic.
func TestMinCountCountsTotalMatchesWhileFingerprintStillAnnotates(t *testing.T) {
	var script []source.Observation
	for range 3 {
		// The same alert three times: one distinct fingerprint, three
		// matches.
		script = append(script, obs("pg", "", `{"text":"disk full"}`))
	}
	fp, err := match.CompileProgram("fingerprint", ".text")
	if err != nil {
		t.Fatalf("compile fingerprint: %v", err)
	}

	evs, res := runMinCount(t,
		engine.Options{MinCount: 3, Window: time.Hour},
		engine.Condition{
			Name:     "alerts",
			Source:   blocking("pg", script...),
			Matchers: []match.Matcher{alwaysMatch()},
			Stream:   engine.Stream{Annotate: true, Fingerprint: fp},
		})

	if res.ExitCode != engine.ExitMatched {
		t.Fatalf("exit code %d, want %d: three matches of one fingerprint are still three matches",
			res.ExitCode, engine.ExitMatched)
	}
	matches := only(evs, event.KindMatch)
	if len(matches) != 3 {
		t.Fatalf("got %d match events, want 3", len(matches))
	}
	if got := matches[2].Extracted[engine.MetaCount]; got != "3" {
		t.Errorf("extracted[%s] = %q, want \"3\" (total matches, not distinct fingerprints)",
			engine.MetaCount, got)
	}
	if got := matches[2].Extracted[engine.MetaSeenCount]; got != "3" {
		t.Errorf("extracted[%s] = %q, want \"3\": the fingerprint still annotates",
			engine.MetaSeenCount, got)
	}
	if matches[2].Extracted[engine.MetaFingerprint] == "" {
		t.Error("the fired event lost its fingerprint annotation")
	}
}

// TestMinCountWithEmitNewCountsOnlyNewItems pins the other compose rule: in
// new-only mode the window is fed by new items alone, so a source restating
// the same page forever never reaches a threshold.
func TestMinCountWithEmitNewCountsOnlyNewItems(t *testing.T) {
	items, err := match.CompileProgram("items", ".messages[]")
	if err != nil {
		t.Fatalf("compile items: %v", err)
	}
	key, err := match.CompileProgram("key", ".id")
	if err != nil {
		t.Fatalf("compile key: %v", err)
	}

	// A page that grows by one item per poll: the baseline reports
	// nothing, then one new item per poll. Three new items reach a
	// threshold of three.
	pages := []source.Observation{
		obs("mcp", "", `{"messages":[{"id":"a"}]}`),
		obs("mcp", "", `{"messages":[{"id":"a"},{"id":"b"}]}`),
		obs("mcp", "", `{"messages":[{"id":"a"},{"id":"b"},{"id":"c"}]}`),
		obs("mcp", "", `{"messages":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"d"}]}`),
	}

	evs, res := runMinCount(t,
		engine.Options{MinCount: 3, Window: time.Hour},
		engine.Condition{
			Name:     "chat",
			Source:   blocking("mcp", pages...),
			Matchers: []match.Matcher{alwaysMatch()},
			Stream:   engine.Stream{Items: items, Key: key, Emit: engine.EmitNew},
		})

	if res.ExitCode != engine.ExitMatched {
		t.Fatalf("exit code %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	matches := only(evs, event.KindMatch)
	if len(matches) != 3 {
		t.Fatalf("got %d match events, want 3 (b, c and d; a was the baseline):\n%v", len(matches), matches)
	}
	if got := matches[2].Extracted[engine.MetaCount]; got != "3" {
		t.Errorf("extracted[%s] = %q, want \"3\"", engine.MetaCount, got)
	}
	// The baselined item must not have been counted: if it had, the
	// threshold would have been reached one poll earlier.
	if matches[0].ItemKey != "b" {
		t.Errorf("first counted item was %q, want \"b\": the baseline was counted", matches[0].ItemKey)
	}
}

// --- the refusals ----------------------------------------------------------

// TestVigilanceConfigurationsThatAreRefused walks the combinations that cannot
// mean anything, each of which must be a usage error — exit 2 — rather than a
// run that quietly does something else.
func TestVigilanceConfigurationsThatAreRefused(t *testing.T) {
	cond := engine.Condition{
		Name:     "c",
		Source:   blocking("pg"),
		Matchers: []match.Matcher{alwaysMatch()},
	}

	tests := []struct {
		name string
		opts engine.Options
		want string
	}{
		{
			name: "absence and a minimum count read the same window two ways",
			opts: engine.Options{Absent: true, MinCount: 5, Window: time.Minute},
			want: "opposite readings",
		},
		{
			name: "absence with no window has nothing to be absent for",
			opts: engine.Options{Absent: true},
			want: "needs a window",
		},
		{
			name: "a minimum count with no window has nothing to count within",
			opts: engine.Options{MinCount: 5},
			want: "needs a window",
		},
		{
			name: "a window on its own describes neither",
			opts: engine.Options{Window: time.Minute},
			want: "either an absence or a minimum count",
		},
		{
			name: "a negative window",
			opts: engine.Options{Absent: true, Window: -time.Minute},
			want: "negative window",
		},
		{
			name: "a negative minimum count",
			opts: engine.Options{MinCount: -1, Window: time.Minute},
			want: "negative minimum count",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Conditions = []engine.Condition{cond}
			opts.Clock = newArmedClock()

			if err := opts.Validate(); err == nil {
				t.Fatal("Validate accepted a configuration that cannot be carried out")
			} else if !errors.Is(err, engine.ErrUsage) {
				t.Errorf("error does not wrap ErrUsage: %v", err)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not explain the problem (want %q)", err, tc.want)
			}

			res, err := engine.Run(context.Background(), opts)
			if res.ExitCode != engine.ExitUsage {
				t.Errorf("exit code %d, want %d", res.ExitCode, engine.ExitUsage)
			}
			if err == nil {
				t.Error("Run returned no error for a refused configuration")
			}
		})
	}
}
