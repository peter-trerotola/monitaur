// Package clock abstracts the passage of time so that montitaur can be
// tested without sleeping.
//
// The engine never calls [time.Sleep], [time.After] or [time.Now] directly;
// every wait goes through a [Clock]. Production code uses [Real]; tests use the
// manual-advance clock in internal/testkit, which lets a table-driven test
// drive hours of backoff in microseconds.
package clock

import (
	"context"
	"time"
)

// Clock is a source of time and of timed notifications.
//
// Implementations must be safe for concurrent use.
type Clock interface {
	// Now returns the current time.
	Now() time.Time
	// After returns a channel that receives the then-current time once d
	// has elapsed. A non-positive d must fire as soon as possible.
	After(d time.Duration) <-chan time.Time
}

// Real is a [Clock] backed by the standard library wall clock.
type Real struct{}

// New returns a [Clock] backed by the wall clock.
func New() Clock { return Real{} }

// Now returns the current wall-clock time.
func (Real) Now() time.Time { return time.Now() }

// After returns a channel that receives after d has elapsed.
func (Real) After(d time.Duration) <-chan time.Time {
	if d <= 0 {
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
	return time.After(d)
}

// Sleep waits for d on c, returning early with ctx.Err() if ctx is cancelled
// first. A non-positive d returns immediately (still honouring an
// already-cancelled context).
func Sleep(ctx context.Context, c Clock, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.After(d):
		return nil
	}
}
