package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

func TestEffectiveDebounce(t *testing.T) {
	tests := []struct {
		name string
		run  time.Duration
		cond time.Duration
		want time.Duration
	}{
		{"both off", 0, 0, 0},
		{"run default inherited", 50 * time.Millisecond, 0, 50 * time.Millisecond},
		{"condition overrides run", 50 * time.Millisecond, time.Second, time.Second},
		{"condition opts out", 50 * time.Millisecond, -1, 0},
		{"condition only", 0, 2 * time.Second, 2 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveDebounce(tc.run, tc.cond); got != tc.want {
				t.Errorf("effectiveDebounce(%s, %s) = %s, want %s", tc.run, tc.cond, got, tc.want)
			}
		})
	}
}

func TestBatcherCollectsUntilWindowCloses(t *testing.T) {
	b := newBatcher(Options{
		Debounce: DefaultDebounceWindow,
		Conditions: []Condition{
			{Name: "a", Source: &testkit.ScriptedSource{Name: "a"}},
			{Name: "b", Source: &testkit.ScriptedSource{Name: "b"}, Debounce: -1},
		},
	})

	if !b.enabled(0) {
		t.Error("condition 0 inherits the run-wide window and must be debounced")
	}
	if b.enabled(1) {
		t.Error("condition 1 opted out and must not be debounced")
	}

	// The first observation arms a window; later ones join it.
	w, arm := b.collect(0, source.Observation{ID: "1"})
	if !arm || w != DefaultDebounceWindow {
		t.Fatalf("first collect = (%s, %v), want (%s, true)", w, arm, DefaultDebounceWindow)
	}
	for _, id := range []string{"2", "3"} {
		if _, arm := b.collect(0, source.Observation{ID: id}); arm {
			t.Errorf("collect of %q armed a second window", id)
		}
	}

	got := b.take(0)
	if len(got) != 3 {
		t.Fatalf("batch has %d observations, want 3", len(got))
	}
	if len(b.take(0)) != 0 {
		t.Error("taking a batch must clear it")
	}

	// A closed window re-arms on the next observation.
	if _, arm := b.collect(0, source.Observation{ID: "4"}); !arm {
		t.Error("the observation after a closed window must arm a new one")
	}
}

func TestDedupeWindow(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	withID := source.Observation{Source: "mcp", ID: "msg-1", Body: []byte("hello")}
	sameIDOtherBody := source.Observation{Source: "mcp", ID: "msg-1", Body: []byte("edited")}
	otherSource := source.Observation{Source: "gh", ID: "msg-1", Body: []byte("hello")}
	noID := source.Observation{Source: "http", Body: []byte("same")}
	noIDSame := source.Observation{Source: "http", Body: []byte("same")}
	noIDOther := source.Observation{Source: "http", Body: []byte("different")}

	d := newDedupe(30 * time.Second)
	if d.suppressed(withID, t0) {
		t.Error("an unseen observation must not be suppressed")
	}
	d.record(withID, t0)

	if !d.suppressed(withID, t0) {
		t.Error("a repeat of an emitted ID must be suppressed")
	}
	if !d.suppressed(sameIDOtherBody, t0) {
		t.Error("dedupe keys on the ID, so a changed body with the same ID is still a repeat")
	}
	if d.suppressed(otherSource, t0) {
		t.Error("the same ID from a different source is a different key")
	}

	// Bodies stand in for a missing ID.
	d.record(noID, t0)
	if !d.suppressed(noIDSame, t0) {
		t.Error("an identical body with no ID must be suppressed")
	}
	if d.suppressed(noIDOther, t0) {
		t.Error("a different body must not be suppressed")
	}

	// The window is sliding: one nanosecond short still suppresses, the
	// window boundary itself does not.
	if !d.suppressed(withID, t0.Add(30*time.Second-time.Nanosecond)) {
		t.Error("an observation inside the window must be suppressed")
	}
	if d.suppressed(withID, t0.Add(30*time.Second)) {
		t.Error("the window must expire")
	}
	if d.suppressed(noID, t0.Add(time.Minute)) {
		t.Error("a body key must expire too")
	}

	// Expiry prunes, so the map tracks the window rather than the run.
	d.record(noIDOther, t0.Add(time.Minute))
	if len(d.seen) != 1 {
		t.Errorf("seen holds %d keys, want 1: aged-out keys must be pruned", len(d.seen))
	}

	// A zero window means no dedupe at all, and the nil receiver is safe.
	var off *dedupe
	if newDedupe(0) != nil {
		t.Error("newDedupe(0) must disable dedupe")
	}
	if off.suppressed(withID, t0) {
		t.Error("a disabled dedupe must suppress nothing")
	}
	off.record(withID, t0)
}

func TestRetryEventCarriesBackoffMetadata(t *testing.T) {
	r := &runner{clk: testkit.NewClock(time.Time{})}
	ev := r.retryEvent("flaky", 3, 2*time.Second, errors.New("connection refused"))

	if !ev.Event.Diagnostic() {
		t.Errorf("retry event kind = %s, want a diagnostic kind", ev.Event)
	}
	if ev.Condition != "flaky" {
		t.Errorf("condition = %q, want %q", ev.Condition, "flaky")
	}
	if ev.Extracted[MetaAttempt] != "3" {
		t.Errorf("%s = %q, want \"3\"", MetaAttempt, ev.Extracted[MetaAttempt])
	}
	if ev.Extracted[MetaRetryIn] != "2s" {
		t.Errorf("%s = %q, want \"2s\"", MetaRetryIn, ev.Extracted[MetaRetryIn])
	}
	if ev.Extracted[MetaRetryInMS] != "2000" {
		t.Errorf("%s = %q, want \"2000\"", MetaRetryInMS, ev.Extracted[MetaRetryInMS])
	}
	if ev.Message == "" || ev.Extracted[MetaRetryIn] == "" {
		t.Errorf("retry event = %+v, want both a message and structured fields", ev)
	}
}
