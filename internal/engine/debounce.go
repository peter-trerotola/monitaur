package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// Debounce and dedupe defaults.
const (
	// DefaultDebounceWindow is the throttle-collect window a condition uses
	// when debouncing is enabled without an explicit duration.
	DefaultDebounceWindow = 50 * time.Millisecond
	// DefaultDedupWindow is the sliding within-run dedupe window used when
	// dedupe is enabled without an explicit duration.
	DefaultDedupWindow = 30 * time.Second
)

// Reserved keys the engine sets on a match event's Extracted map when the
// match was delivered as part of a debounced batch. They are engine-owned:
// a matcher that extracts a value under one of these names is overwritten,
// and consumers may rely on their meaning.
const (
	// MetaBatchSize is how many match events this batch contains.
	MetaBatchSize = "batch_size"
	// MetaBatchIndex is this event's zero-based position within its batch.
	MetaBatchIndex = "batch_index"
	// MetaBatchID identifies the batch, counting from one within a run.
	MetaBatchID = "batch_id"
)

// Reserved keys the engine sets when a condition splits a polled payload into
// items. They are engine-owned on the same terms as the batch keys above.
const (
	// MetaBaselineItems is how many items a first poll skipped, set on the
	// log event that reports the baseline.
	MetaBaselineItems = "baseline_items"
	// MetaDupsCollapsed is how many same-key siblings within one poll this
	// match stood in for. It is set only when there was at least one.
	MetaDupsCollapsed = "dups_collapsed"
	// MetaFingerprint identifies what recurred, when recurrence counting
	// is on. It is also the name of the field written into the item's own
	// payload, so a matcher can read it.
	MetaFingerprint = "fingerprint"
	// MetaSeenCount is how many times this fingerprint has been reported,
	// counting this one: 1 is a first occurrence.
	MetaSeenCount = "seen_count"
	// MetaFirstSeen is the cursor value of this fingerprint's first
	// occurrence.
	MetaFirstSeen = "first_seen"
)

// Reserved keys the engine sets on an error event reporting a retryable
// source failure.
const (
	// MetaAttempt is the consecutive-failure count, counting from one.
	MetaAttempt = "attempt"
	// MetaRetryIn is the backoff delay before the next start, as a Go
	// duration string.
	MetaRetryIn = "retry_in"
	// MetaRetryInMS is the same delay in whole milliseconds.
	MetaRetryInMS = "retry_in_ms"
)

// throttle-collect debouncing
//
// The model is watchexec's: the first observation from a condition opens a
// window, everything the condition produces inside that window is collected,
// and when the window closes the collected observations are evaluated and
// delivered together. Matched observations in a batch are emitted as
// consecutive match events carrying [MetaBatchSize], [MetaBatchIndex] and
// [MetaBatchID], so a consumer can reassemble the unit.
//
// A batch is delivered whole: the run's satisfaction (count, any/all) is
// re-checked only after every match event in the batch has been written, so
// Count can be overshot by at most one batch.
//
// Window timing goes through the injected [clock.Clock]; the engine does not
// sleep.
type batcher struct {
	windows []time.Duration
	pending [][]source.Observation
	open    []bool
}

// newBatcher resolves the effective window for every condition. A zero window
// means the condition is not debounced and its observations are handled one at
// a time, exactly as before debouncing existed.
func newBatcher(opts Options) *batcher {
	b := &batcher{
		windows: make([]time.Duration, len(opts.Conditions)),
		pending: make([][]source.Observation, len(opts.Conditions)),
		open:    make([]bool, len(opts.Conditions)),
	}
	for i, c := range opts.Conditions {
		b.windows[i] = effectiveDebounce(opts.Debounce, c.Debounce)
	}
	return b
}

// effectiveDebounce resolves a condition's window against the run-wide
// default: a negative condition window disables debouncing for that condition,
// a zero one inherits the run default, and the run default's zero means off.
func effectiveDebounce(run, cond time.Duration) time.Duration {
	switch {
	case cond < 0:
		return 0
	case cond > 0:
		return cond
	case run > 0:
		return run
	default:
		return 0
	}
}

// enabled reports whether condition idx is debounced.
func (b *batcher) enabled(idx int) bool { return b.windows[idx] > 0 }

// collect adds obs to condition idx's pending batch and reports whether a new
// window must be armed.
func (b *batcher) collect(idx int, obs source.Observation) (window time.Duration, arm bool) {
	b.pending[idx] = append(b.pending[idx], obs)
	if b.open[idx] {
		return 0, false
	}
	b.open[idx] = true
	return b.windows[idx], true
}

// take closes condition idx's window and returns what it collected.
func (b *batcher) take(idx int) []source.Observation {
	b.open[idx] = false
	out := b.pending[idx]
	b.pending[idx] = nil
	return out
}

// armWindow signals idx on ch once the window has elapsed on clk.
func armWindow(ctx context.Context, clk clock.Clock, d time.Duration, idx int, ch chan<- int) {
	timer := clk.After(d)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-timer:
		}
		select {
		case ch <- idx:
		case <-ctx.Done():
		}
	}()
}

// within-run dedupe
//
// dedupe suppresses an observation whose key was already emitted less than a
// window ago. The key is (source, ID), or (source, sha256(Body)) when the
// source did not identify the observation.
//
// This is deliberately distinct from the state store's dedupe
// ([state.Store.MarkSeen]), which is permanent and spans runs so that a
// resumed run never re-delivers an item it already delivered. This window is
// in-memory and bounded: it collapses a source that restates the same item
// while a single run is watching, and forgets it once the window passes, so a
// genuinely recurring event is still reported. Both can be active at once; the
// store is consulted first.
type dedupe struct {
	window time.Duration
	seen   map[string]time.Time
}

func newDedupe(window time.Duration) *dedupe {
	if window <= 0 {
		return nil
	}
	return &dedupe{window: window, seen: map[string]time.Time{}}
}

func dedupeKey(obs source.Observation) string {
	if obs.ID != "" {
		return obs.Source + "\x00id\x00" + obs.ID
	}
	sum := sha256.Sum256(obs.Body)
	return obs.Source + "\x00body\x00" + hex.EncodeToString(sum[:])
}

// suppressed reports whether obs was already emitted inside the window. It
// also expires entries that have aged out, so the map tracks only the window.
func (d *dedupe) suppressed(obs source.Observation, now time.Time) bool {
	if d == nil {
		return false
	}
	k := dedupeKey(obs)
	at, ok := d.seen[k]
	if !ok {
		return false
	}
	if now.Sub(at) >= d.window {
		delete(d.seen, k)
		return false
	}
	return true
}

// record notes that obs has been emitted at now, and prunes keys that have
// fallen out of the window so the map stays proportional to the window rather
// than to the length of the run.
func (d *dedupe) record(obs source.Observation, now time.Time) {
	if d == nil {
		return
	}
	for k, at := range d.seen {
		if now.Sub(at) >= d.window {
			delete(d.seen, k)
		}
	}
	d.seen[dedupeKey(obs)] = now
}

func itoa(n int) string { return strconv.Itoa(n) }
