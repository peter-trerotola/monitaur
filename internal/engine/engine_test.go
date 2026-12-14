package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/engine"
	"github.com/peter-trerotola/montitaur/internal/event"
	"github.com/peter-trerotola/montitaur/internal/event/state"
	"github.com/peter-trerotola/montitaur/internal/match"
	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// --- helpers ---------------------------------------------------------------

// holdAbove splits short waits from long ones in [gatedClock]. Backoff delays
// and keepalive intervals in these tests sit below it; run timeouts that the
// test wants to control sit above it.
const holdAbove = 30 * time.Second

// gatedClock fires short timers immediately and holds long ones until the test
// releases them, recording every duration it was asked to wait.
//
// Firing short timers at once lets a test walk a whole backoff schedule with
// no sleeping. Holding long ones lets a test that wants a timeout decide
// *when* the timeout happens, so observations the engine should have processed
// first are not raced past by an instantly-expiring deadline.
type gatedClock struct {
	mu       sync.Mutex
	now      time.Time
	seen     []time.Duration
	held     []chan time.Time
	released bool
}

func newGatedClock() *gatedClock {
	return &gatedClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *gatedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gatedClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, d)

	if d > holdAbove && !c.released {
		c.held = append(c.held, ch)
		return ch
	}
	c.now = c.now.Add(d)
	ch <- c.now
	return ch
}

// Release fires every held timer, and makes future long waits fire at once.
func (c *gatedClock) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released = true
	for _, ch := range c.held {
		select {
		case ch <- c.now:
		default:
		}
	}
	c.held = nil
}

// Held returns how many long timers are waiting for a release.
func (c *gatedClock) Held() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.held)
}

func (c *gatedClock) delays() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.seen))
	copy(out, c.seen)
	return out
}

// releaseAfterEmitting releases the clock's held timers once every source has
// handed over its whole script, so a test that expects a timeout still sees
// the observations that came before it.
func releaseAfterEmitting(clk *gatedClock, srcs ...*testkit.ScriptedSource) {
	go func() {
		for _, s := range srcs {
			for s.Emitted() < len(s.Emit) {
				runtime.Gosched()
			}
		}
		// Let the engine drain what it has been handed before the
		// deadline lands on it.
		for i := 0; i < 100; i++ {
			runtime.Gosched()
		}
		clk.Release()
	}()
}

// releaseAfterRuns releases the clock's held timers once src has been started
// at least n times, which is how a backoff test bounds the retry loop.
func releaseAfterRuns(clk *gatedClock, src *testkit.ScriptedSource, n int) {
	go func() {
		for src.Runs() < n {
			runtime.Gosched()
		}
		clk.Release()
	}()
}

// obs returns an observation for a condition's source.
func obs(src, id string, body string) source.Observation {
	return source.Observation{
		Source: src,
		Target: "target-" + src,
		At:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		ID:     id,
		Body:   []byte(body),
	}
}

// funcMatcher adapts a function to [match.Matcher].
type funcMatcher func(source.Observation) (match.Verdict, error)

func (f funcMatcher) Match(o source.Observation) (match.Verdict, error) { return f(o) }

func alwaysMatch() match.Matcher {
	return funcMatcher(func(source.Observation) (match.Verdict, error) {
		return match.Verdict{Matched: true}, nil
	})
}

func neverMatch() match.Matcher {
	return funcMatcher(func(source.Observation) (match.Verdict, error) {
		return match.Verdict{}, nil
	})
}

func failingMatcher(err error) match.Matcher {
	return funcMatcher(func(source.Observation) (match.Verdict, error) {
		return match.Verdict{}, err
	})
}

// decode parses an NDJSON stream into events.
func decode(t *testing.T, raw string) []event.Event {
	t.Helper()
	var out []event.Event
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var ev event.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

func kinds(evs []event.Event) []event.Kind {
	out := make([]event.Kind, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Event)
	}
	return out
}

func only(evs []event.Event, k event.Kind) []event.Event {
	var out []event.Event
	for _, ev := range evs {
		if ev.Event == k {
			out = append(out, ev)
		}
	}
	return out
}

// identityJitter makes backoff deterministic by always taking the full bound.
func identityJitter(bound time.Duration) time.Duration { return bound }

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// --- the exit-code table ---------------------------------------------------

// TestExitCodeTable walks every exit code the engine can produce. The final
// subtest asserts the table is exhaustively covered, so adding a code without
// a test fails the build.
func TestExitCodeTable(t *testing.T) {
	covered := map[int]bool{}

	tests := []struct {
		name     string
		wantCode int
		wantErr  bool
		// setup returns the options to run plus the stdout buffer.
		setup func(t *testing.T) (engine.Options, *bytes.Buffer)
	}{
		{
			name:     "matched",
			wantCode: engine.ExitMatched,
			setup: func(*testing.T) (engine.Options, *bytes.Buffer) {
				var out bytes.Buffer
				return engine.Options{
					Clock:   newGatedClock(),
					Encoder: event.NewEncoder(&out, nil),
					Conditions: []engine.Condition{{
						Name:     "ready",
						Source:   &testkit.ScriptedSource{Name: "http", Emit: []source.Observation{obs("http", "", `{"ok":true}`)}},
						Matchers: []match.Matcher{alwaysMatch()},
					}},
				}, &out
			},
		},
		{
			name:     "runtime error",
			wantCode: engine.ExitRuntimeError,
			wantErr:  true,
			setup: func(*testing.T) (engine.Options, *bytes.Buffer) {
				// A broken stdout is a runtime failure: the engine
				// cannot report what it sees.
				return engine.Options{
					Clock:   newGatedClock(),
					Encoder: event.NewEncoder(failWriter{}, nil),
					Conditions: []engine.Condition{{
						Name:   "ready",
						Source: &testkit.ScriptedSource{Name: "http"},
					}},
				}, nil
			},
		},
		{
			name:     "usage error",
			wantCode: engine.ExitUsage,
			wantErr:  true,
			setup: func(*testing.T) (engine.Options, *bytes.Buffer) {
				// No conditions: nothing to wait for.
				return engine.Options{Clock: newGatedClock()}, nil
			},
		},
		{
			name:     "source fatal",
			wantCode: engine.ExitSourceFatal,
			wantErr:  true,
			setup: func(*testing.T) (engine.Options, *bytes.Buffer) {
				var out bytes.Buffer
				return engine.Options{
					Clock:   newGatedClock(),
					Encoder: event.NewEncoder(&out, nil),
					Conditions: []engine.Condition{{
						Name: "ready",
						Source: &testkit.ScriptedSource{
							Name: "http",
							Errs: []error{source.Fatal(errors.New("401 unauthorized"))},
						},
					}},
				}, &out
			},
		},
		{
			name:     "resumable timeout",
			wantCode: engine.ExitResumableTimeout,
			setup: func(t *testing.T) (engine.Options, *bytes.Buffer) {
				var out bytes.Buffer
				st, err := state.Open(t.TempDir(), "run")
				if err != nil {
					t.Fatalf("state.Open: %v", err)
				}
				return engine.Options{
					Clock:     newGatedClock(),
					Encoder:   event.NewEncoder(&out, nil),
					Timeout:   time.Second,
					Resumable: true,
					State:     st,
					Conditions: []engine.Condition{{
						Name:     "ready",
						Source:   &testkit.ScriptedSource{Name: "http"},
						Matchers: []match.Matcher{neverMatch()},
					}},
				}, &out
			},
		},
		{
			name:     "timeout",
			wantCode: engine.ExitTimeout,
			setup: func(*testing.T) (engine.Options, *bytes.Buffer) {
				var out bytes.Buffer
				return engine.Options{
					Clock:   newGatedClock(),
					Encoder: event.NewEncoder(&out, nil),
					Timeout: time.Second,
					Conditions: []engine.Condition{{
						Name:     "ready",
						Source:   &testkit.ScriptedSource{Name: "http"},
						Matchers: []match.Matcher{neverMatch()},
					}},
				}, &out
			},
		},
	}

	for _, tc := range tests {
		covered[tc.wantCode] = true
		t.Run(tc.name, func(t *testing.T) {
			opts, out := tc.setup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			res, err := engine.Run(ctx, opts)
			if res.ExitCode != tc.wantCode {
				t.Errorf("exit code = %d, want %d (reason %q, err %v)",
					res.ExitCode, tc.wantCode, res.Reason, err)
			}
			if tc.wantErr && err == nil {
				t.Error("want a non-nil error alongside the exit code")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if res.Reason == "" {
				t.Error("every outcome must carry a reason")
			}
			if out == nil {
				return
			}
			// Every run that can write must end with a done event
			// carrying the same exit code.
			evs := decode(t, out.String())
			if len(evs) == 0 {
				t.Fatal("no events written")
			}
			last := evs[len(evs)-1]
			if last.Event != event.KindDone {
				t.Errorf("last event = %s, want done (stream: %v)", last.Event, kinds(evs))
			}
			if last.ExitCode == nil || *last.ExitCode != tc.wantCode {
				t.Errorf("done event exit_code = %v, want %d", last.ExitCode, tc.wantCode)
			}
		})
	}

	t.Run("table is exhaustive", func(t *testing.T) {
		for _, code := range engine.ExitCodes() {
			if !covered[code] {
				t.Errorf("exit code %d has no test", code)
			}
		}
	})
}

// --- validation ------------------------------------------------------------

func TestValidate(t *testing.T) {
	good := engine.Condition{Name: "a", Source: &testkit.ScriptedSource{Name: "http"}}

	tests := []struct {
		name string
		opts engine.Options
		ok   bool
	}{
		{"minimal", engine.Options{Conditions: []engine.Condition{good}}, true},
		{"mode any", engine.Options{Conditions: []engine.Condition{good}, Mode: engine.ModeAny}, true},
		{"mode all", engine.Options{Conditions: []engine.Condition{good}, Mode: engine.ModeAll}, true},
		{"no conditions", engine.Options{}, false},
		{"unknown mode", engine.Options{Conditions: []engine.Condition{good}, Mode: "most"}, false},
		{"negative timeout", engine.Options{Conditions: []engine.Condition{good}, Timeout: -time.Second}, false},
		{"nil source", engine.Options{Conditions: []engine.Condition{{Name: "a"}}}, false},
		{"duplicate names", engine.Options{Conditions: []engine.Condition{good, good}}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.opts.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate = %v, want nil", err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatal("Validate = nil, want an error")
				}
				if !errors.Is(err, engine.ErrUsage) {
					t.Errorf("error %v does not wrap ErrUsage", err)
				}
			}
		})
	}
}

// --- modes and counting ----------------------------------------------------

func TestModeAnySatisfiedByFirstCondition(t *testing.T) {
	var out bytes.Buffer
	silent := &testkit.ScriptedSource{Name: "silent"}
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		Mode:    engine.ModeAny,
		Conditions: []engine.Condition{
			{Name: "quiet", Source: silent},
			{Name: "loud", Source: &testkit.ScriptedSource{
				Name: "http", Emit: []source.Observation{obs("http", "", "hi")},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 1 {
		t.Errorf("result = %+v, want exit 0 with one match", res)
	}
	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 1 || matches[0].Condition != "loud" {
		t.Errorf("matches = %+v, want a single match on \"loud\"", matches)
	}
}

func TestModeAllRequiresEveryCondition(t *testing.T) {
	// Only one of the two conditions ever fires, so "all" must time out
	// even though a match was emitted.
	var out bytes.Buffer
	clk := newGatedClock()
	fires := &testkit.ScriptedSource{
		Name: "http", Emit: []source.Observation{obs("http", "", "hi")},
	}
	releaseAfterEmitting(clk, fires)

	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(&out, nil),
		Mode:    engine.ModeAll,
		Timeout: time.Hour,
		Conditions: []engine.Condition{
			{Name: "fires", Source: fires},
			{Name: "never", Source: &testkit.ScriptedSource{Name: "silent"}},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitTimeout)
	}
	if res.Matches != 1 {
		t.Errorf("matches = %d, want 1 (the condition that did fire)", res.Matches)
	}
}

func TestModeAllSatisfiedWhenEveryConditionFires(t *testing.T) {
	var out bytes.Buffer
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		Mode:    engine.ModeAll,
		Timeout: time.Minute,
		Conditions: []engine.Condition{
			{Name: "a", Source: &testkit.ScriptedSource{
				Name: "a", Emit: []source.Observation{obs("a", "", "1")},
			}},
			{Name: "b", Source: &testkit.ScriptedSource{
				Name: "b", Emit: []source.Observation{obs("b", "", "2")},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
		t.Errorf("result = %+v, want exit 0 with two matches", res)
	}
	fired := map[string]bool{}
	for _, ev := range only(decode(t, out.String()), event.KindMatch) {
		fired[ev.Condition] = true
	}
	if !fired["a"] || !fired["b"] {
		t.Errorf("conditions fired = %v, want both a and b", fired)
	}
}

func TestCountRequiresNMatches(t *testing.T) {
	var out bytes.Buffer
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		Count:   3,
		Timeout: time.Minute,
		Conditions: []engine.Condition{{
			Name: "stream",
			Source: &testkit.ScriptedSource{Name: "ws", Emit: []source.Observation{
				obs("ws", "", "1"), obs("ws", "", "2"), obs("ws", "", "3"), obs("ws", "", "4"),
			}},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 3 {
		t.Errorf("result = %+v, want exit 0 with exactly three matches", res)
	}
	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 3 {
		t.Fatalf("emitted %d matches, want 3", len(matches))
	}
	for i, ev := range matches {
		if ev.Seq != i+1 {
			t.Errorf("match %d has seq %d, want %d", i, ev.Seq, i+1)
		}
	}
}

func TestZeroTimeoutWaitsForever(t *testing.T) {
	// With Timeout zero the engine must register no timeout timer, so the
	// only way out is a match or cancellation.
	clk := newGatedClock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(ctx, engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(nil, nil),
			Conditions: []engine.Condition{{
				Name:     "never",
				Source:   &testkit.ScriptedSource{Name: "silent"},
				Matchers: []match.Matcher{neverMatch()},
			}},
		})
		done <- res
	}()
	cancel()
	res := <-done
	if res.ExitCode != engine.ExitMatched || res.Reason != "canceled" {
		t.Errorf("result = %+v, want a clean cancellation", res)
	}
	if len(clk.delays()) != 0 {
		t.Errorf("a zero timeout must arm no timer, got %v", clk.delays())
	}
}

// --- matching --------------------------------------------------------------

func TestAllMatchersMustAgree(t *testing.T) {
	var out bytes.Buffer
	clk := newGatedClock()
	src := &testkit.ScriptedSource{
		Name: "http", Emit: []source.Observation{obs("http", "", "hi")},
	}
	releaseAfterEmitting(clk, src)

	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(&out, nil),
		Timeout: time.Hour,
		Conditions: []engine.Condition{{
			Name:     "both",
			Source:   src,
			Matchers: []match.Matcher{alwaysMatch(), neverMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want a timeout: one dissenting matcher blocks the match", res.ExitCode)
	}
	if got := only(decode(t, out.String()), event.KindMatch); len(got) != 0 {
		t.Errorf("emitted %d matches, want none", len(got))
	}
}

func TestNoMatchersMeansEveryObservationMatches(t *testing.T) {
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(nil, nil),
		Conditions: []engine.Condition{{
			Name: "anything",
			Source: &testkit.ScriptedSource{
				Name: "file", Emit: []source.Observation{obs("file", "", "")},
			},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code = %d, want 0", res.ExitCode)
	}
}

func TestMatcherErrorIsDiagnosticNotFatal(t *testing.T) {
	var out, diag bytes.Buffer
	clk := newGatedClock()
	src := &testkit.ScriptedSource{
		Name: "http", Emit: []source.Observation{obs("http", "", "hi")},
	}
	releaseAfterEmitting(clk, src)

	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(&out, &diag),
		Timeout: time.Hour,
		Conditions: []engine.Condition{{
			Name:     "broken",
			Source:   src,
			Matchers: []match.Matcher{failingMatcher(errors.New("malformed JSON"))},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want a timeout: a matcher error is not fatal", res.ExitCode)
	}
	if !strings.Contains(diag.String(), "malformed JSON") {
		t.Errorf("matcher error was not reported as a diagnostic: %s", diag.String())
	}
	if strings.Contains(out.String(), "malformed JSON") {
		t.Error("diagnostics must not pollute the event stream")
	}
}

func TestMatchEventCarriesExtractedValues(t *testing.T) {
	var out bytes.Buffer
	extracting := funcMatcher(func(source.Observation) (match.Verdict, error) {
		return match.Verdict{Matched: true, Extracted: map[string]string{"sha": "abc123"}}, nil
	})
	alsoExtracting := funcMatcher(func(source.Observation) (match.Verdict, error) {
		return match.Verdict{Matched: true, Extracted: map[string]string{"branch": "main"}}, nil
	})

	if _, err := engine.Run(context.Background(), engine.Options{
		Clock:          newGatedClock(),
		Encoder:        event.NewEncoder(&out, nil),
		IncludePayload: true,
		Conditions: []engine.Condition{{
			Name: "ci",
			Source: &testkit.ScriptedSource{
				Name: "http", Emit: []source.Observation{obs("http", "", `{"ok":true}`)},
			},
			Matchers: []match.Matcher{extracting, alsoExtracting},
		}},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 1 {
		t.Fatalf("got %d matches, want 1", len(matches))
	}
	got := matches[0]
	if got.Extracted["sha"] != "abc123" || got.Extracted["branch"] != "main" {
		t.Errorf("extracted = %v, want values merged from both matchers", got.Extracted)
	}
	if got.Matched["ci"] != "true" {
		t.Errorf("matched = %v, want the condition name", got.Matched)
	}
	if got.Source != "http" || got.Target != "target-http" {
		t.Errorf("source/target = %q/%q, want them copied from the observation", got.Source, got.Target)
	}
	if string(got.Payload) != `{"ok":true}` {
		t.Errorf("payload = %s, want the observation body", got.Payload)
	}
}

func TestPayloadOmittedUnlessRequested(t *testing.T) {
	var out bytes.Buffer
	if _, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		Conditions: []engine.Condition{{
			Name: "ci",
			Source: &testkit.ScriptedSource{
				Name: "http", Emit: []source.Observation{obs("http", "", `{"secretish":true}`)},
			},
		}},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(out.String(), "secretish") {
		t.Errorf("payload leaked without IncludePayload: %s", out.String())
	}
}

// --- backoff ---------------------------------------------------------------

func TestRetryableErrorBacksOffExponentially(t *testing.T) {
	clk := newGatedClock()
	src := &testkit.ScriptedSource{
		Name: "flaky",
		Errs: []error{
			errors.New("connection refused"),
			errors.New("connection refused"),
			errors.New("connection refused"),
		},
	}
	var diag bytes.Buffer

	// After three failures the fourth run blocks, so the run ends when the
	// test releases the held timeout.
	releaseAfterRuns(clk, src, 4)

	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(nil, &diag),
		Timeout: time.Hour,
		Backoff: engine.Backoff{Jitter: identityJitter},
		Conditions: []engine.Condition{{
			Name:     "flaky",
			Source:   src,
			Matchers: []match.Matcher{neverMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitTimeout)
	}
	if got := src.Runs(); got < 4 {
		t.Errorf("source ran %d times, want at least 4 (3 failures plus a restart)", got)
	}

	want := []time.Duration{
		500 * time.Millisecond, // attempt 1: base
		time.Second,            // attempt 2: base * 2
		2 * time.Second,        // attempt 3: base * 4
	}
	var backoffs []time.Duration
	for _, d := range clk.delays() {
		if d != time.Hour { // ignore the run timeout
			backoffs = append(backoffs, d)
		}
	}
	if len(backoffs) < len(want) {
		t.Fatalf("recorded delays %v, want at least %v", backoffs, want)
	}
	for i, w := range want {
		if backoffs[i] != w {
			t.Errorf("backoff %d = %s, want %s (all delays: %v)", i+1, backoffs[i], w, backoffs)
		}
	}
	if !strings.Contains(diag.String(), "retrying in") {
		t.Errorf("retries must be reported as diagnostics: %s", diag.String())
	}
}

func TestFatalErrorStopsImmediatelyWithoutRetrying(t *testing.T) {
	clk := newGatedClock()
	src := &testkit.ScriptedSource{
		Name: "auth",
		Errs: []error{source.Fatal(errors.New("401 unauthorized"))},
	}
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   clk,
		Encoder: event.NewEncoder(nil, nil),
		Timeout: time.Hour,
		Backoff: engine.Backoff{Jitter: identityJitter},
		Conditions: []engine.Condition{{
			Name:     "auth",
			Source:   src,
			Matchers: []match.Matcher{neverMatch()},
		}},
	})
	if res.ExitCode != engine.ExitSourceFatal {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitSourceFatal)
	}
	if err == nil || !strings.Contains(err.Error(), "401 unauthorized") {
		t.Errorf("error = %v, want it to name the fatal cause", err)
	}
	if got := src.Runs(); got != 1 {
		t.Errorf("source ran %d times, want exactly 1: fatal errors are not retried", got)
	}
	for _, d := range clk.delays() {
		if d != time.Hour {
			t.Errorf("a fatal error must arm no backoff timer, got %s", d)
		}
	}
}

// --- state integration -----------------------------------------------------

func TestReplaysUnackedEventsOnResume(t *testing.T) {
	dir := t.TempDir()

	// Seed state as a killed run would leave it: two checkpointed matches,
	// only the first of which the consumer saw.
	seed, err := state.Open(dir, "run-1")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	for _, cond := range []string{"first", "second"} {
		ev := event.New(event.KindMatch, time.Now())
		ev.Condition = cond
		if _, err := seed.Checkpoint(ev); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
	}

	resumed, err := state.Open(dir, "run-1")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	var out bytes.Buffer
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		State:   resumed,
		Ack:     1, // the consumer processed seq 1 before the kill
		Timeout: time.Second,
		Conditions: []engine.Condition{{
			Name:     "ready",
			Source:   &testkit.ScriptedSource{Name: "http"},
			Matchers: []match.Matcher{neverMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitTimeout)
	}

	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 1 {
		t.Fatalf("replayed %d events, want 1", len(matches))
	}
	got := matches[0]
	if !got.Replay {
		t.Error("a replayed event must set replay")
	}
	if got.Seq != 2 || got.Condition != "second" {
		t.Errorf("replayed %+v, want seq 2 on condition \"second\"", got)
	}
	// Replays come before anything the new run observes.
	if first := decode(t, out.String())[0]; first.Event != event.KindOpen {
		t.Errorf("first event = %s, want open", first.Event)
	}
	if second := decode(t, out.String())[1]; second.Event != event.KindMatch || !second.Replay {
		t.Errorf("second event = %+v, want the replay to come first", second)
	}
}

func TestResumableTimeoutKeepsStateAndPlainTimeoutDiscardsIt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resumable bool
		wantFile  bool
		wantCode  int
	}{
		{"resumable keeps state", true, true, engine.ExitResumableTimeout},
		{"plain timeout discards state", false, false, engine.ExitTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := state.Open(t.TempDir(), "run")
			if err != nil {
				t.Fatalf("state.Open: %v", err)
			}
			// Force the file into existence so its removal is
			// observable.
			if _, err := st.Checkpoint(event.New(event.KindMatch, time.Now())); err != nil {
				t.Fatalf("Checkpoint: %v", err)
			}

			res, err := engine.Run(context.Background(), engine.Options{
				Clock:     newGatedClock(),
				Encoder:   event.NewEncoder(nil, nil),
				Timeout:   time.Second,
				Resumable: tc.resumable,
				State:     st,
				Ack:       99, // clear the seeded event so it is not replayed
				Conditions: []engine.Condition{{
					Name:     "never",
					Source:   &testkit.ScriptedSource{Name: "silent"},
					Matchers: []match.Matcher{neverMatch()},
				}},
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.ExitCode != tc.wantCode {
				t.Errorf("exit code = %d, want %d", res.ExitCode, tc.wantCode)
			}
			_, statErr := os.Stat(st.Path())
			if gotFile := statErr == nil; gotFile != tc.wantFile {
				t.Errorf("state file exists = %v, want %v", gotFile, tc.wantFile)
			}
		})
	}
}

func TestDedupesObservationsWithTheSameID(t *testing.T) {
	st, err := state.Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	var out bytes.Buffer
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		State:   st,
		Count:   2,
		Timeout: time.Minute,
		Conditions: []engine.Condition{{
			Name: "msgs",
			Source: &testkit.ScriptedSource{Name: "mcp", Emit: []source.Observation{
				obs("mcp", "msg-1", "a"),
				obs("mcp", "msg-1", "a"), // duplicate: must be dropped
				obs("mcp", "msg-1", "a"), // duplicate: must be dropped
				obs("mcp", "msg-2", "b"),
			}},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
		t.Errorf("result = %+v, want exit 0 with two matches", res)
	}
	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 2 {
		t.Fatalf("emitted %d matches, want 2: duplicates must be dropped", len(matches))
	}
}

func TestEmptyIDOptsOutOfDedupe(t *testing.T) {
	st, err := state.Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(nil, nil),
		State:   st,
		Count:   3,
		Timeout: time.Minute,
		Conditions: []engine.Condition{{
			Name: "polls",
			Source: &testkit.ScriptedSource{Name: "http", Emit: []source.Observation{
				obs("http", "", "same"), obs("http", "", "same"), obs("http", "", "same"),
			}},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Matches != 3 {
		t.Errorf("matches = %d, want 3: identical bodies without an ID are distinct observations", res.Matches)
	}
}

func TestCheckpointPrecedesPrint(t *testing.T) {
	// The ordering guarantee: by the time a match line is written, the
	// state file already records it. An encoder that inspects the state
	// file as it writes proves the sequence.
	st, err := state.Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	inspector := &stateInspectingWriter{path: st.Path()}

	if _, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(inspector, nil),
		State:   st,
		Conditions: []engine.Condition{{
			Name: "ready",
			Source: &testkit.ScriptedSource{
				Name: "http", Emit: []source.Observation{obs("http", "", "ok")},
			},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if inspector.seqAtMatchWrite != 1 {
		t.Errorf("state recorded seq %d when the match line was written, want 1",
			inspector.seqAtMatchWrite)
	}
}

// stateInspectingWriter reads the state file at the moment a match line is
// written, capturing the sequence number already persisted.
type stateInspectingWriter struct {
	path            string
	seqAtMatchWrite int
}

func (w *stateInspectingWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"event":"match"`)) {
		raw, err := os.ReadFile(w.path)
		if err == nil {
			var st state.State
			if json.Unmarshal(raw, &st) == nil {
				w.seqAtMatchWrite = st.LastSeq
			}
		}
	}
	return len(p), nil
}

// --- keepalives ------------------------------------------------------------

func TestKeepalivesGoToTheEventStream(t *testing.T) {
	// The manual clock lets the test pace keepalives exactly: two ticks,
	// then the deadline.
	clk := testkit.NewClock(time.Time{})
	var out, diag bytes.Buffer

	type outcome struct {
		res engine.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := engine.Run(context.Background(), engine.Options{
			Clock:             clk,
			Encoder:           event.NewEncoder(&out, &diag),
			Timeout:           time.Hour,
			KeepaliveInterval: 10 * time.Second,
			Conditions: []engine.Condition{{
				Name:     "never",
				Source:   &testkit.ScriptedSource{Name: "silent"},
				Matchers: []match.Matcher{neverMatch()},
			}},
		})
		done <- outcome{res, err}
	}()

	// Both the timeout and the first keepalive are armed up front.
	clk.BlockUntil(2)
	for i := 0; i < 2; i++ {
		clk.Advance(10 * time.Second)
		clk.BlockUntil(2) // the keepalive re-arms after firing
	}
	clk.Advance(time.Hour)

	got := <-done
	if got.err != nil {
		t.Fatalf("Run: %v", got.err)
	}
	if got.res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want %d", got.res.ExitCode, engine.ExitTimeout)
	}
	if n := len(only(decode(t, out.String()), event.KindKeepalive)); n != 2 {
		t.Errorf("got %d keepalives on the event stream, want 2: %v",
			n, kinds(decode(t, out.String())))
	}
	if strings.Contains(diag.String(), "keepalive") {
		t.Error("keepalives belong on the event stream, not the diagnostic stream")
	}
}

// --- clock discipline ------------------------------------------------------

// TestEngineUsesInjectedClockForTimeouts drives a timeout with the manual
// testkit clock, proving the engine waits on the injected clock and never on
// the wall clock.
func TestEngineUsesInjectedClockForTimeouts(t *testing.T) {
	clk := testkit.NewClock(time.Time{})
	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(context.Background(), engine.Options{
			Clock:   clk,
			Encoder: event.NewEncoder(nil, nil),
			Timeout: 30 * time.Minute,
			Conditions: []engine.Condition{{
				Name:     "never",
				Source:   &testkit.ScriptedSource{Name: "silent"},
				Matchers: []match.Matcher{neverMatch()},
			}},
		})
		done <- res
	}()

	// Nothing happens until time is advanced.
	clk.BlockUntil(1)
	select {
	case res := <-done:
		t.Fatalf("run finished before the clock advanced: %+v", res)
	case <-time.After(20 * time.Millisecond):
	}

	clk.Advance(30 * time.Minute)
	res := <-done
	if res.ExitCode != engine.ExitTimeout {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitTimeout)
	}
}

func TestOpenEventNamesEveryCondition(t *testing.T) {
	var out bytes.Buffer
	if _, err := engine.Run(context.Background(), engine.Options{
		Clock:   newGatedClock(),
		Encoder: event.NewEncoder(&out, nil),
		Timeout: time.Second,
		Conditions: []engine.Condition{
			{Name: "a", Source: &testkit.ScriptedSource{Name: "a"}, Matchers: []match.Matcher{neverMatch()}},
			// An unnamed condition falls back to its source identity.
			{Source: &testkit.ScriptedSource{Name: "http:example.com"}, Matchers: []match.Matcher{neverMatch()}},
		},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	open := only(decode(t, out.String()), event.KindOpen)
	if len(open) != 1 {
		t.Fatalf("got %d open events, want exactly 1", len(open))
	}
	if open[0].Condition != "a,http:example.com" {
		t.Errorf("open condition = %q, want \"a,http:example.com\"", open[0].Condition)
	}
}
