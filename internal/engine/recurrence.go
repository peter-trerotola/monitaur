package engine

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/peter-trerotola/monitaurus/internal/event/state"
)

// DefaultFingerprintCap is how many distinct fingerprints a condition
// remembers when recurrence counting is on and no cap was given.
const DefaultFingerprintCap = 10_000

// fingerprintLen is how much of the digest a fingerprint shows. Eight bytes
// is far more than enough to tell apart the items one condition sees, and it
// keeps the state file and the event line readable.
const fingerprintLen = 16

// recurrence counts how often each fingerprint has been reported, so that
// *repetition itself* becomes something a condition can match on.
//
// The counter never suppresses anything. It annotates: an emitted item gains
// the fingerprint, the number of times that fingerprint has been seen
// (counting this one), and the cursor value of its first occurrence. What to
// do about a recurrence is then a matcher's business — report only the first
// (`seen_count == 1`), only the fifth (`seen_count >= 5`, which is how "wake
// me when this has happened five times" is written), or simply carry the count
// along.
//
// Memory is bounded by a cap on the number of distinct fingerprints, evicting
// the least recently seen. Eviction degrades the annotation conservatively: an
// evicted fingerprint that recurs starts again at 1, so a count is a lower
// bound on a long-running watch, never an overstatement. Emission is not
// affected either way, because the count does not gate it.
type recurrence struct {
	cap     int
	order   []string
	entries map[string]*recurEntry
}

type recurEntry struct {
	count     int
	firstSeen string
}

// newRecurrence builds a counter from whatever was persisted, oldest entry
// first. A cap of zero takes [DefaultFingerprintCap].
func newRecurrence(cap int, stored []state.Fingerprint) *recurrence {
	if cap <= 0 {
		cap = DefaultFingerprintCap
	}
	r := &recurrence{
		cap:     cap,
		order:   make([]string, 0, len(stored)),
		entries: make(map[string]*recurEntry, len(stored)),
	}
	for _, f := range stored {
		if f.FP == "" || r.entries[f.FP] != nil {
			continue
		}
		r.entries[f.FP] = &recurEntry{count: f.Count, firstSeen: f.FirstSeen}
		r.order = append(r.order, f.FP)
	}
	r.evict()
	return r
}

// observe records one occurrence of fp and returns the resulting count and the
// cursor value of the first occurrence. cursor is remembered only for a
// fingerprint being seen for the first time.
func (r *recurrence) observe(fp, cursor string) (int, string) {
	if e, ok := r.entries[fp]; ok {
		e.count++
		r.touch(fp)
		return e.count, e.firstSeen
	}
	r.entries[fp] = &recurEntry{count: 1, firstSeen: cursor}
	r.order = append(r.order, fp)
	r.evict()
	return 1, cursor
}

// touch moves fp to the most-recently-seen end of the order.
func (r *recurrence) touch(fp string) {
	for i, k := range r.order {
		if k != fp {
			continue
		}
		r.order = append(r.order[:i], r.order[i+1:]...)
		break
	}
	r.order = append(r.order, fp)
}

// evict drops the least recently seen fingerprints until the cap is met.
func (r *recurrence) evict() {
	for len(r.order) > r.cap {
		delete(r.entries, r.order[0])
		r.order = r.order[1:]
	}
}

// snapshot renders the counter for the state file, oldest entry first so that
// reloading it restores the same eviction order.
func (r *recurrence) snapshot() []state.Fingerprint {
	if len(r.order) == 0 {
		return nil
	}
	out := make([]state.Fingerprint, 0, len(r.order))
	for _, fp := range r.order {
		e := r.entries[fp]
		if e == nil {
			continue
		}
		out = append(out, state.Fingerprint{FP: fp, Count: e.count, FirstSeen: e.firstSeen})
	}
	return out
}

// fingerprintOf digests the basis a recurrence is counted by.
func fingerprintOf(basis string) string {
	sum := sha256.Sum256([]byte(basis))
	return hex.EncodeToString(sum[:])[:fingerprintLen]
}
