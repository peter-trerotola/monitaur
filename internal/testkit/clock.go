// Package testkit provides the test doubles montitaur packages share: a
// manual-advance clock, scripted HTTP and websocket servers, an in-process
// gRPC harness, and a scripted external-command stub.
//
// Everything here is meant for _test.go files. It lives in a non-test package
// so that several packages can use it, and it deliberately imports nothing
// from internal/engine, so that engine tests can use it without an import
// cycle.
package testkit

import (
	"sync"
	"time"

	"github.com/peter-trerotola/montitaur/internal/clock"
)

// Clock is a manual-advance [clock.Clock]. Time moves only when a test calls
// [Clock.Advance] or [Clock.Set], so a test can exercise minutes of backoff
// without sleeping and without flaking.
type Clock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*waiter
	cond    *sync.Cond
}

type waiter struct {
	deadline time.Time
	ch       chan time.Time
}

// NewClock returns a clock reading start. A zero start is replaced with a
// fixed, arbitrary instant so that timestamps in golden output are stable.
func NewClock(start time.Time) *Clock {
	if start.IsZero() {
		start = time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	}
	c := &Clock{now: start}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Now returns the clock's current time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After registers a timer and returns its channel. A non-positive duration
// fires immediately. Timers fire only when the clock is advanced past their
// deadline.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, &waiter{deadline: c.now.Add(d), ch: ch})
	c.cond.Broadcast()
	return ch
}

// Advance moves the clock forward by d, firing every timer whose deadline has
// now passed.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(c.now.Add(d))
}

// Set moves the clock to t, firing every timer whose deadline has now passed.
// Setting the clock backwards is allowed and fires nothing.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(t)
}

func (c *Clock) setLocked(t time.Time) {
	c.now = t
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.deadline.After(c.now) {
			w.ch <- c.now
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
	c.cond.Broadcast()
}

// Waiters returns how many timers are currently pending.
func (c *Clock) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// BlockUntil waits until at least n timers are pending. Use it to synchronise
// with code that is about to wait, so an Advance cannot race ahead of the
// After call it is meant to release.
func (c *Clock) BlockUntil(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.waiters) < n {
		c.cond.Wait()
	}
}

// compile-time assertion that Clock satisfies the production interface.
var _ clock.Clock = (*Clock)(nil)
