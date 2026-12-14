package clock_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/clock"
)

func TestRealClockNowAdvances(t *testing.T) {
	c := clock.New()
	first := c.Now()
	if first.IsZero() {
		t.Fatal("Now returned the zero time")
	}
	if second := c.Now(); second.Before(first) {
		t.Errorf("time went backwards: %s then %s", first, second)
	}
}

func TestRealClockAfterFiresImmediatelyForNonPositive(t *testing.T) {
	c := clock.New()
	for _, d := range []time.Duration{0, -time.Second} {
		select {
		case <-c.After(d):
		case <-time.After(time.Second):
			t.Errorf("After(%s) did not fire promptly", d)
		}
	}
}

func TestRealClockAfterFires(t *testing.T) {
	c := clock.New()
	select {
	case <-c.After(time.Millisecond):
	case <-time.After(5 * time.Second):
		t.Error("After(1ms) did not fire")
	}
}

func TestSleepReturnsOnDeadline(t *testing.T) {
	if err := clock.Sleep(context.Background(), clock.New(), time.Millisecond); err != nil {
		t.Errorf("Sleep = %v, want nil", err)
	}
}

func TestSleepReturnsImmediatelyForNonPositive(t *testing.T) {
	// A zero sleep must not depend on the clock at all.
	if err := clock.Sleep(context.Background(), blockingClock{}, 0); err != nil {
		t.Errorf("Sleep = %v, want nil", err)
	}
}

func TestSleepAbortsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// An already-cancelled context short-circuits even a long sleep.
	if err := clock.Sleep(ctx, blockingClock{}, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Sleep = %v, want context.Canceled", err)
	}
}

func TestSleepAbortsWhenCancelledWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- clock.Sleep(ctx, blockingClock{}, time.Hour) }()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Sleep = %v, want context.Canceled", err)
	}
}

// blockingClock never fires, so a test can prove a wait ended because of its
// context rather than because time passed.
type blockingClock struct{}

func (blockingClock) Now() time.Time { return time.Time{} }

func (blockingClock) After(time.Duration) <-chan time.Time { return make(chan time.Time) }
