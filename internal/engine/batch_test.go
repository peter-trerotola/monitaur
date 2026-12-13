package engine_test

import (
	"bytes"
	"context"
	"fmt"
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

// sync is the body of a non-matching observation used to flush the engine's
// fan-in: see [gatedSource.flush].
const syncBody = "__sync__"

// gatedSource is a source the test drives one observation at a time. Unlike
// [testkit.ScriptedSource] it hands over only what the test asks for, when the
// test asks for it, which is what lets a test place observations on either
// side of a debounce window.
type gatedSource struct {
	name string
	in   chan source.Observation
	ack  chan struct{}
	// stopped is closed when Run returns, which is how [gatedSource.send]
	// tells "the engine is not taking this yet" apart from "the engine has
	// finished and will never take anything again".
	stopped chan struct{}
}

func newGatedSource(name string) *gatedSource {
	return &gatedSource{
		name:    name,
		in:      make(chan source.Observation),
		ack:     make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

func (g *gatedSource) Identity() string { return g.name }

func (g *gatedSource) Run(ctx context.Context, out chan<- source.Observation) error {
	defer close(g.stopped)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case o := <-g.in:
			select {
			case out <- o:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case g.ack <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// send hands one observation to the engine and waits until its fan-in has
// taken delivery.
//
// An observation that satisfies the run is a legitimate second outcome: the
// engine takes it, finishes, and cancels the source's context before the ack
// is read, so Run returns without acking. Waiting on stopped as well as on
// ack is what keeps that from looking like a lost observation — the handover
// happened either way, and the run's own result is the assertion that matters.
func (g *gatedSource) send(t *testing.T, o source.Observation) {
	t.Helper()
	select {
	case g.in <- o:
	case <-g.stopped:
		return
	case <-time.After(30 * time.Second):
		t.Fatalf("engine never read observation %q", o.ID)
	}
	select {
	case <-g.ack:
	case <-g.stopped:
	case <-time.After(30 * time.Second):
		t.Fatalf("engine never accepted observation %q", o.ID)
	}
}

// flush sends a deliberately non-matching observation and returns once the
// engine has taken it.
//
// The fan-in is a chain of unbuffered channels, so a completed handover of
// observation n proves the main loop has already received observation n-1.
// Sending one throwaway observation therefore pushes every preceding real
// observation into the engine's hands — which is what makes a "burst inside
// the window" test deterministic rather than timing-dependent.
func (g *gatedSource) flush(t *testing.T) {
	t.Helper()
	g.send(t, source.Observation{Source: g.name, Body: []byte(syncBody)})
}

// matchExceptSync matches everything except a [gatedSource.flush] marker.
func matchExceptSync() match.Matcher {
	return funcMatcher(func(o source.Observation) (match.Verdict, error) {
		return match.Verdict{Matched: string(o.Body) != syncBody}, nil
	})
}

// lineWriter is an event-stream writer a test can wait on: it records every
// line and lets the test block until a line of a given kind has been written.
// Because the engine writes a line only after it has updated the state that
// line reports, waiting for a line is a race-free way to know the engine has
// moved on.
type lineWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	lines []string
	ch    chan string
}

func newLineWriter() *lineWriter {
	return &lineWriter{ch: make(chan string, 64)}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(p)
	line := strings.TrimSpace(string(p))
	w.lines = append(w.lines, line)
	w.mu.Unlock()
	select {
	case w.ch <- line:
	default:
	}
	return len(p), nil
}

func (w *lineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// await blocks until a line of kind k has been written.
func (w *lineWriter) await(t *testing.T, k event.Kind) {
	t.Helper()
	want := fmt.Sprintf(`"event":%q`, k)
	for {
		select {
		case line := <-w.ch:
			if strings.Contains(line, want) {
				return
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("no %s line was written; stream so far:\n%s", k, w.String())
		}
	}
}

// batchMeta reads the batch metadata off a match event.
func batchMeta(t *testing.T, ev event.Event) (id, index, size int) {
	t.Helper()
	get := func(k string) int {
		v, ok := ev.Extracted[k]
		if !ok {
			t.Fatalf("match event %+v carries no %s", ev, k)
		}
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			t.Fatalf("%s = %q, want an integer", k, v)
		}
		return n
	}
	return get(engine.MetaBatchID), get(engine.MetaBatchIndex), get(engine.MetaBatchSize)
}

// --- throttle-collect debouncing -------------------------------------------

// TestDebounceCollapsesBurstIntoOneBatch drives five observations into a
// single open window and asserts they are delivered as one batch.
func TestDebounceCollapsesBurstIntoOneBatch(t *testing.T) {
	const burst = 5

	clk := testkit.NewClock(time.Time{})
	out := newLineWriter()
	src := newGatedSource("ws")

	type outcome struct {
		res engine.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := engine.Run(context.Background(), engine.Options{
			Clock:    clk,
			Encoder:  event.NewEncoder(out, nil),
			Timeout:  time.Hour,
			Count:    burst,
			Debounce: engine.DefaultDebounceWindow,
			Conditions: []engine.Condition{{
				Name:     "stream",
				Source:   src,
				Matchers: []match.Matcher{matchExceptSync()},
			}},
		})
		done <- outcome{res, err}
	}()

	for i := 0; i < burst; i++ {
		src.send(t, obs("ws", fmt.Sprintf("m-%d", i), fmt.Sprintf("body-%d", i)))
	}
	src.flush(t)

	// The run timeout plus the open debounce window.
	clk.BlockUntil(2)
	clk.Advance(engine.DefaultDebounceWindow)

	got := <-done
	if got.err != nil {
		t.Fatalf("Run: %v", got.err)
	}
	if got.res.ExitCode != engine.ExitMatched || got.res.Matches != burst {
		t.Fatalf("result = %+v, want exit 0 with %d matches", got.res, burst)
	}

	evs := decode(t, out.String())
	matches := only(evs, event.KindMatch)
	if len(matches) != burst {
		t.Fatalf("got %d match events, want %d (stream: %v)", len(matches), burst, kinds(evs))
	}
	for i, ev := range matches {
		id, index, size := batchMeta(t, ev)
		if id != 1 {
			t.Errorf("match %d has batch id %d, want 1: the burst is one batch", i, id)
		}
		if size != burst {
			t.Errorf("match %d has batch size %d, want %d", i, size, burst)
		}
		if index != i {
			t.Errorf("match %d has batch index %d, want %d", i, index, i)
		}
	}
	// The batch is delivered as a unit: its matches are consecutive.
	first := len(evs) - 1 - burst
	for i := 0; i < burst; i++ {
		if evs[first+i].Event != event.KindMatch {
			t.Fatalf("stream = %v, want the batch's matches consecutive before done", kinds(evs))
		}
	}
}

// TestDebounceSplitsWindowsApart puts two observations in one window and two
// in the next, and asserts two distinct batches.
func TestDebounceSplitsWindowsApart(t *testing.T) {
	clk := testkit.NewClock(time.Time{})
	out := newLineWriter()
	src := newGatedSource("file")

	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(context.Background(), engine.Options{
			Clock:    clk,
			Encoder:  event.NewEncoder(out, nil),
			Timeout:  time.Hour,
			Count:    4,
			Debounce: 100 * time.Millisecond,
			Conditions: []engine.Condition{{
				Name:     "edits",
				Source:   src,
				Matchers: []match.Matcher{matchExceptSync()},
			}},
		})
		done <- res
	}()

	for phase, ids := range [][]string{{"a1", "a2"}, {"b1", "b2"}} {
		for _, id := range ids {
			src.send(t, obs("file", id, id))
		}
		src.flush(t)
		clk.BlockUntil(2) // the run timeout plus this phase's window
		clk.Advance(100 * time.Millisecond)
		if phase == 0 {
			// Wait for the first batch to land before opening the
			// second, so the phases cannot overlap.
			out.await(t, event.KindMatch)
		}
	}

	res := <-done
	if res.ExitCode != engine.ExitMatched || res.Matches != 4 {
		t.Fatalf("result = %+v, want exit 0 with four matches", res)
	}

	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 4 {
		t.Fatalf("got %d match events, want 4", len(matches))
	}
	wantIDs := []string{"a1", "a2", "b1", "b2"}
	for i, ev := range matches {
		id, index, size := batchMeta(t, ev)
		wantID, wantIndex := 1+i/2, i%2
		if id != wantID || index != wantIndex || size != 2 {
			t.Errorf("match %d (%s) has batch %d[%d] of %d, want %d[%d] of 2",
				i, wantIDs[i], id, index, size, wantID, wantIndex)
		}
	}
}

func TestDebounceOptOutPerCondition(t *testing.T) {
	// A negative per-condition window overrides a run-wide one, so the
	// condition's matches carry no batch metadata at all.
	var out bytes.Buffer
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:    newGatedClock(),
		Encoder:  event.NewEncoder(&out, nil),
		Debounce: engine.DefaultDebounceWindow,
		Conditions: []engine.Condition{{
			Name:     "immediate",
			Debounce: -1,
			Source: &testkit.ScriptedSource{
				Name: "http", Emit: []source.Observation{obs("http", "", "hi")},
			},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 1 {
		t.Fatalf("result = %+v, want exit 0 with one match", res)
	}
	matches := only(decode(t, out.String()), event.KindMatch)
	if len(matches) != 1 {
		t.Fatalf("got %d match events, want 1", len(matches))
	}
	if _, ok := matches[0].Extracted[engine.MetaBatchSize]; ok {
		t.Errorf("an undebounced match carries batch metadata: %v", matches[0].Extracted)
	}
}

func TestNegativeWindowsAreUsageErrors(t *testing.T) {
	good := engine.Condition{Name: "a", Source: &testkit.ScriptedSource{Name: "http"}}
	for _, tc := range []struct {
		name string
		opts engine.Options
	}{
		{"debounce", engine.Options{Conditions: []engine.Condition{good}, Debounce: -time.Second}},
		{"dedupe", engine.Options{Conditions: []engine.Condition{good}, DedupWindow: -time.Second}},
		{"keepalive", engine.Options{Conditions: []engine.Condition{good}, KeepaliveInterval: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.opts.Validate(); err == nil {
				t.Fatal("Validate = nil, want an error")
			}
		})
	}
}

// --- the within-run dedupe window ------------------------------------------

func TestDedupWindowSuppressesRepeats(t *testing.T) {
	for _, tc := range []struct {
		name string
		emit []source.Observation
	}{
		{
			name: "by id",
			emit: []source.Observation{
				obs("mcp", "msg-1", "a"),
				obs("mcp", "msg-1", "a"),
				obs("mcp", "msg-1", "a"),
				obs("mcp", "msg-2", "b"),
			},
		},
		{
			// With no ID the body's hash is the key, which is where
			// this window goes beyond the state store's dedupe.
			name: "by body hash",
			emit: []source.Observation{
				obs("http", "", "a"),
				obs("http", "", "a"),
				obs("http", "", "a"),
				obs("http", "", "b"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			res, err := engine.Run(context.Background(), engine.Options{
				Clock:          testkit.NewClock(time.Time{}),
				Encoder:        event.NewEncoder(&out, nil),
				Count:          2,
				DedupWindow:    engine.DefaultDedupWindow,
				IncludePayload: true,
				Conditions: []engine.Condition{{
					Name:     "msgs",
					Source:   &testkit.ScriptedSource{Name: tc.emit[0].Source, Emit: tc.emit},
					Matchers: []match.Matcher{alwaysMatch()},
				}},
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
				t.Fatalf("result = %+v, want exit 0 with two matches", res)
			}
			matches := only(decode(t, out.String()), event.KindMatch)
			if len(matches) != 2 {
				t.Fatalf("got %d match events, want 2", len(matches))
			}
			if got := string(matches[0].Payload); got != `"a"` {
				t.Errorf("first payload = %s, want \"a\"", got)
			}
			if got := string(matches[1].Payload); got != `"b"` {
				t.Errorf("second payload = %s, want \"b\": the repeats of \"a\" must be suppressed", got)
			}
		})
	}
}

func TestDedupWindowExpires(t *testing.T) {
	clk := testkit.NewClock(time.Time{})
	out := newLineWriter()
	src := newGatedSource("mcp")

	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(context.Background(), engine.Options{
			Clock:       clk,
			Encoder:     event.NewEncoder(out, nil),
			Timeout:     time.Hour,
			Count:       2,
			DedupWindow: engine.DefaultDedupWindow,
			Conditions: []engine.Condition{{
				Name:     "msgs",
				Source:   src,
				Matchers: []match.Matcher{alwaysMatch()},
			}},
		})
		done <- res
	}()

	repeat := obs("mcp", "msg-1", "a")
	src.send(t, repeat)
	// The match line is written only after the dedupe key is recorded.
	out.await(t, event.KindMatch)

	// Step past the window: the same observation is no longer a repeat.
	clk.Advance(engine.DefaultDedupWindow)
	src.send(t, repeat)

	res := <-done
	if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
		t.Fatalf("result = %+v, want exit 0 with two matches: the window must expire", res)
	}
}

func TestDedupWindowAndStateStoreAreIndependent(t *testing.T) {
	// The state store's dedupe is permanent and keyed on a non-empty ID;
	// the window also covers bodies. With the store configured, an
	// ID-carrying repeat is dropped by the store before the window ever
	// sees it, and the run behaves the same either way.
	st, err := state.Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:       testkit.NewClock(time.Time{}),
		Encoder:     event.NewEncoder(nil, nil),
		State:       st,
		Count:       2,
		DedupWindow: engine.DefaultDedupWindow,
		Conditions: []engine.Condition{{
			Name: "mixed",
			Source: &testkit.ScriptedSource{Name: "mcp", Emit: []source.Observation{
				obs("mcp", "msg-1", "a"),
				obs("mcp", "msg-1", "a"), // dropped by the state store
				obs("mcp", "", "a"),      // dropped by the window: same body
				obs("mcp", "", "b"),
			}},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
		t.Fatalf("result = %+v, want exit 0 with two matches", res)
	}
}

// --- keepalives ------------------------------------------------------------

// TestKeepaliveResetsOnRealEvents asserts the keepalive cadence measures
// silence: a match written mid-interval pushes the next keepalive out.
func TestKeepaliveResetsOnRealEvents(t *testing.T) {
	const interval = 10 * time.Second

	clk := testkit.NewClock(time.Time{})
	out := newLineWriter()
	src := newGatedSource("ws")

	done := make(chan engine.Result, 1)
	go func() {
		res, _ := engine.Run(context.Background(), engine.Options{
			Clock:             clk,
			Encoder:           event.NewEncoder(out, nil),
			Timeout:           time.Hour,
			Count:             2,
			KeepaliveInterval: interval,
			Conditions: []engine.Condition{{
				Name:     "stream",
				Source:   src,
				Matchers: []match.Matcher{alwaysMatch()},
			}},
		})
		done <- res
	}()

	out.await(t, event.KindOpen)
	clk.BlockUntil(2) // the run timeout plus the keepalive

	// A full interval of silence produces a keepalive.
	clk.Advance(interval)
	out.await(t, event.KindKeepalive)
	clk.BlockUntil(2) // the keepalive re-arms

	// Half an interval later a real event lands, which resets the cadence.
	clk.Advance(interval / 2)
	src.send(t, obs("ws", "m-1", "1"))
	out.await(t, event.KindMatch)

	// The keepalive timer now expires, but the match was only half an
	// interval ago, so it must re-arm instead of firing.
	clk.Advance(interval / 2)
	clk.BlockUntil(2)

	// Half an interval more and the silence is a full interval again.
	clk.Advance(interval / 2)
	out.await(t, event.KindKeepalive)
	clk.BlockUntil(2)

	src.send(t, obs("ws", "m-2", "2"))
	res := <-done
	if res.ExitCode != engine.ExitMatched {
		t.Fatalf("result = %+v, want exit 0", res)
	}

	want := []event.Kind{
		event.KindOpen,
		event.KindKeepalive,
		event.KindMatch,
		event.KindKeepalive,
		event.KindMatch,
		event.KindDone,
	}
	got := kinds(decode(t, out.String()))
	if len(got) != len(want) {
		t.Fatalf("stream = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stream = %v, want %v", got, want)
		}
	}
}

// --- the full-run wire format ----------------------------------------------

// TestRunEmitsGoldenEventSequence pins the exact NDJSON a complete run writes:
// one open event naming the conditions, a checkpointed match per satisfied
// observation, and a done event carrying the exit code and reason.
func TestRunEmitsGoldenEventSequence(t *testing.T) {
	st, err := state.Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	var out bytes.Buffer

	// The manual clock never advances here — no timers are armed — so every
	// timestamp in the golden output is the clock's fixed start.
	res, err := engine.Run(context.Background(), engine.Options{
		Clock:          testkit.NewClock(time.Time{}),
		Encoder:        event.NewEncoder(&out, nil),
		State:          st,
		Count:          2,
		IncludePayload: true,
		Conditions: []engine.Condition{{
			Name: "ready",
			Source: &testkit.ScriptedSource{Name: "http", Emit: []source.Observation{
				obs("http", "e-1", `{"ok":true}`),
				obs("http", "e-2", `{"ok":false}`),
			}},
			Matchers: []match.Matcher{alwaysMatch()},
		}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != engine.ExitMatched || res.Matches != 2 {
		t.Fatalf("result = %+v, want exit 0 with two matches", res)
	}

	// The http source's body is written by whatever answered the request,
	// so every match from it is marked untrusted — see source.Untrusted.
	const ts = `"ts":"2026-01-02T03:04:05.123456789Z"`
	want := strings.Join([]string{
		`{"event":"open",` + ts + `,"condition":"ready"}`,
		`{"event":"match",` + ts + `,"seq":1,"condition":"ready","source":"http","target":"target-http","matched":{"ready":"true"},"untrusted":true,"payload":{"ok":true}}`,
		`{"event":"match",` + ts + `,"seq":2,"condition":"ready","source":"http","target":"target-http","matched":{"ready":"true"},"untrusted":true,"payload":{"ok":false}}`,
		`{"event":"done",` + ts + `,"exit_code":0,"reason":"matched"}`,
		"",
	}, "\n")

	if out.String() != want {
		t.Errorf("event stream mismatch\n got:\n%s\nwant:\n%s", out.String(), want)
	}
}
