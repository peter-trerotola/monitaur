package engine

import (
	"testing"

	"github.com/peter-trerotola/monitaurus/internal/event/state"
)

// TestRecurrenceCounts walks the counter: a first sighting is 1, a repeat
// increments, and the first-seen cursor is the one the first sighting carried.
func TestRecurrenceCounts(t *testing.T) {
	r := newRecurrence(0, nil)

	if n, first := r.observe("a", "t1"); n != 1 || first != "t1" {
		t.Errorf("first sighting = (%d, %q), want (1, \"t1\")", n, first)
	}
	if n, first := r.observe("a", "t2"); n != 2 || first != "t1" {
		t.Errorf("second sighting = (%d, %q), want (2, \"t1\"): first_seen must not move", n, first)
	}
	if n, _ := r.observe("b", "t3"); n != 1 {
		t.Errorf("a different fingerprint started at %d, want 1", n)
	}
	if n, _ := r.observe("a", "t4"); n != 3 {
		t.Errorf("third sighting = %d, want 3", n)
	}
}

// TestRecurrenceDefaultCap pins the documented default.
func TestRecurrenceDefaultCap(t *testing.T) {
	if got := newRecurrence(0, nil).cap; got != DefaultFingerprintCap {
		t.Errorf("default cap = %d, want %d", got, DefaultFingerprintCap)
	}
}

// TestRecurrenceEvictsLeastRecentlySeen is the honest half of the feature: the
// counter is bounded, so an evicted fingerprint that comes back starts over.
// A count is therefore a lower bound, never an overstatement — and emission is
// not affected either way.
func TestRecurrenceEvictsLeastRecentlySeen(t *testing.T) {
	r := newRecurrence(2, nil)

	r.observe("a", "t1")
	r.observe("b", "t2")
	// Touching "a" makes "b" the least recently seen, so inserting "c"
	// evicts "b" rather than "a".
	if n, _ := r.observe("a", "t3"); n != 2 {
		t.Fatalf("a = %d, want 2", n)
	}
	r.observe("c", "t4")

	if len(r.entries) != 2 {
		t.Errorf("the counter holds %d entries, want the cap of 2", len(r.entries))
	}
	if n, _ := r.observe("a", "t5"); n != 3 {
		t.Errorf("the recently seen fingerprint = %d, want 3: it must not have been evicted", n)
	}
	if n, first := r.observe("b", "t6"); n != 1 || first != "t6" {
		t.Errorf("the evicted fingerprint = (%d, %q), want (1, \"t6\"): eviction restarts the count",
			n, first)
	}
}

// TestRecurrenceRoundTripsThroughState proves a count survives a restart, and
// that reloading restores the eviction order rather than scrambling it.
func TestRecurrenceRoundTripsThroughState(t *testing.T) {
	r := newRecurrence(3, nil)
	r.observe("a", "t1")
	r.observe("b", "t2")
	r.observe("a", "t3")

	snap := r.snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot holds %d entries, want 2", len(snap))
	}
	// Least recently seen first: "b" was touched before "a" was touched
	// again, so "b" leads.
	if snap[0].FP != "b" || snap[1].FP != "a" {
		t.Errorf("snapshot order = %q, %q; want b then a (least recently seen first)",
			snap[0].FP, snap[1].FP)
	}

	again := newRecurrence(3, snap)
	if n, first := again.observe("a", "t9"); n != 3 || first != "t1" {
		t.Errorf("after a reload a = (%d, %q), want (3, \"t1\")", n, first)
	}
}

// TestRecurrenceIgnoresRubbishInState keeps a hand-edited or truncated state
// file from producing a counter that double-counts a fingerprint.
func TestRecurrenceIgnoresRubbishInState(t *testing.T) {
	r := newRecurrence(5, []state.Fingerprint{
		{FP: "a", Count: 2},
		{FP: "", Count: 9},
		{FP: "a", Count: 7},
	})
	if len(r.entries) != 1 {
		t.Fatalf("loaded %d entries, want 1", len(r.entries))
	}
	if n, _ := r.observe("a", ""); n != 3 {
		t.Errorf("a = %d, want 3: the duplicate entry must be ignored, not merged", n)
	}
}

// TestFingerprintIsATruncatedDigest pins the shape that goes on the wire.
func TestFingerprintIsATruncatedDigest(t *testing.T) {
	fp := fingerprintOf("disk full")
	if len(fp) != fingerprintLen {
		t.Errorf("fingerprint %q is %d characters, want %d", fp, len(fp), fingerprintLen)
	}
	if fp == fingerprintOf("disk nearly full") {
		t.Error("two different bases produced the same fingerprint")
	}
	if fp != fingerprintOf("disk full") {
		t.Error("the same basis produced two different fingerprints")
	}
}

// TestCompareCursorsOrdersIntegersNumerically covers the ordering rule
// directly, including the case string ordering would get wrong.
func TestCompareCursorsOrdersIntegersNumerically(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"9", "10", -1},
		{"10", "9", 1},
		{"10", "10", 0},
		{"", "1", -1},
		{"1", "", 1},
		{"", "", 0},
		{"2026-01-01T00:00:01Z", "2026-01-01T00:00:02Z", -1},
		{"1797003764.000200", "1797003764.000300", -1},
		{"abc", "abd", -1},
		// A mixed pair falls back to text, which is all that can be said
		// about it.
		{"10", "abc", -1},
	}
	for _, tc := range tests {
		if got := compareCursors(tc.a, tc.b); got != tc.want {
			t.Errorf("compareCursors(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
