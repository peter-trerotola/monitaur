package engine

import (
	"testing"
	"time"
)

// base is an arbitrary fixed instant; these tests are about intervals, not
// about any particular clock reading.
var base = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// TestWindowFiresOnTheNthHitInsideTheSpan pins the threshold itself: four hits
// inside a ten-minute window report their running count and do not fire, and
// the fifth fires carrying the total.
func TestWindowFiresOnTheNthHitInsideTheSpan(t *testing.T) {
	w := newWindow(Options{MinCount: 5, Window: 10 * time.Minute})

	for i := 1; i <= 4; i++ {
		count, fired := w.record(base.Add(time.Duration(i) * time.Minute))
		if fired {
			t.Fatalf("hit %d fired, want the window to wait for five", i)
		}
		if count != i {
			t.Errorf("hit %d reported count %d, want %d", i, count, i)
		}
	}
	count, fired := w.record(base.Add(5 * time.Minute))
	if !fired || count != 5 {
		t.Errorf("fifth hit reported (%d, %t), want (5, true)", count, fired)
	}
}

// TestWindowSlidesSoStaleHitsStopCounting is the sliding half of the contract:
// hits that have aged out of the span are not evidence of a rate any more.
func TestWindowSlidesSoStaleHitsStopCounting(t *testing.T) {
	w := newWindow(Options{MinCount: 3, Window: time.Minute})

	for i := range 2 {
		if _, fired := w.record(base.Add(time.Duration(i) * time.Second)); fired {
			t.Fatalf("hit %d fired early", i)
		}
	}
	// Two minutes later the first two hits are long gone, so this is the
	// first hit of a new window rather than the third of the old one.
	count, fired := w.record(base.Add(2 * time.Minute))
	if fired {
		t.Error("a hit two minutes after the others fired a one-minute window")
	}
	if count != 1 {
		t.Errorf("count %d, want 1: the stale hits should have been dropped", count)
	}
}

// TestWindowKeepsAHitExactlyOneSpanOld pins the boundary, which is inclusive:
// "5 in 10m" is true of five hits spanning exactly ten minutes.
func TestWindowKeepsAHitExactlyOneSpanOld(t *testing.T) {
	w := newWindow(Options{MinCount: 2, Window: time.Minute})
	if _, fired := w.record(base); fired {
		t.Fatal("the first hit fired a two-hit window")
	}
	count, fired := w.record(base.Add(time.Minute))
	if !fired || count != 2 {
		t.Errorf("a hit exactly one span later reported (%d, %t), want (2, true)", count, fired)
	}
}

// TestAFiredWindowIsClearedSoAWatchReportsBurstsNotTails explains the reset: a
// `watch --min-count 3` should report once per burst of three, not once per
// match from the third onward.
func TestAFiredWindowIsClearedSoAWatchReportsBurstsNotTails(t *testing.T) {
	w := newWindow(Options{MinCount: 3, Window: time.Hour})
	for i := range 3 {
		w.record(base.Add(time.Duration(i) * time.Second))
	}
	count, fired := w.record(base.Add(4 * time.Second))
	if fired {
		t.Errorf("the fourth match fired again (count %d); the window should have been cleared", count)
	}
}

// TestNoWindowMeansEveryMatchFires keeps the default path honest: a run with
// no minimum count behaves exactly as it did before aggregation existed, and
// the nil window is safe to call.
func TestNoWindowMeansEveryMatchFires(t *testing.T) {
	var w *window
	if w != nil {
		t.Fatal("newWindow should be nil for a run with no minimum count")
	}
	if got := newWindow(Options{}); got != nil {
		t.Fatalf("newWindow(Options{}) = %v, want nil", got)
	}
	if count, fired := w.record(base); !fired || count != 0 {
		t.Errorf("nil window reported (%d, %t), want (0, true)", count, fired)
	}
}
