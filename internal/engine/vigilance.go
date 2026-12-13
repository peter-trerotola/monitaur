package engine

import (
	"fmt"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/event"
)

// The vigilance primitives: two ways of waiting that are not "tell me when
// this happens".
//
// Everything else in the engine answers a question about one observation: did
// it match? Both primitives here answer a question about a *stretch of time*,
// which is why they live together and share one [Options.Window]:
//
//   - Absence ([Options.Absent]) fires when nothing matched for the whole
//     window. The event is the silence — a dead man's switch over a heartbeat.
//   - Window aggregation ([Options.MinCount]) fires when enough matched inside
//     one sliding window. The event is the rate.
//
// They are mutually exclusive on purpose. "Fire when nothing arrives" and
// "fire when five things arrive" are opposite readings of the same window, and
// a run asking for both is a mistake worth refusing rather than resolving.

// Vigilance meta keys. Like every other engine-owned key these land in an
// event's "extracted" map, which is additive: a consumer that does not know
// them sees an ordinary match event.
const (
	// MetaAbsence is "true" on the match event an absence window produces.
	// Its presence is what tells a consumer this event reports a silence
	// rather than an observation, so branch on it rather than on a payload
	// that absence events do not carry.
	MetaAbsence = "absence"
	// MetaWindow is the window the event is about, as a duration string.
	// It is carried by both primitives.
	MetaWindow = "window"
	// MetaLastMatch is when this condition last matched before the absence
	// fired, as RFC3339Nano — or the literal "null" when it never matched
	// at all. The two cases are worth telling apart: a heartbeat that
	// stopped is not the same incident as one that never started.
	MetaLastMatch = "last_match"
	// MetaCount is how many matches fell inside the window that fired, set
	// on the match event that completed a [Options.MinCount] threshold.
	MetaCount = "count"
)

// absenceNever is the [MetaLastMatch] value for a run whose condition has not
// matched once. It is the string "null" rather than an omitted key so that a
// consumer reading extracted.last_match always finds something, and so that
// "never" is visibly different from "unknown".
const absenceNever = "null"

// window is a sliding count of match times.
//
// It holds timestamps rather than a counter because the question is "how many
// in the last ten minutes", which a counter cannot answer: every record first
// drops the hits that have aged out of the span. A fired window is cleared, so
// a `watch` reports one event per burst of N rather than one per match from
// the Nth onward.
type window struct {
	span time.Duration
	min  int
	hits []time.Time
}

// newWindow returns the aggregator for opts, or nil when the run does not
// aggregate. A nil *window is inert, so the cost to every ordinary run is one
// nil check.
func newWindow(opts Options) *window {
	if opts.MinCount <= 0 {
		return nil
	}
	return &window{span: opts.Window, min: opts.MinCount}
}

// record adds a match at now and reports how many hits are inside the window,
// together with whether that reaches the threshold.
//
// A nil window reports (0, true): a run that does not aggregate treats every
// match as a reason to fire, which is exactly what it did before aggregation
// existed.
func (w *window) record(now time.Time) (int, bool) {
	if w == nil {
		return 0, true
	}
	cutoff := now.Add(-w.span)
	kept := w.hits[:0]
	for _, t := range w.hits {
		// Inclusive at the cutoff: a hit exactly one window old is
		// still in the window, which is the reading that makes
		// "5 in 10m" true for five hits spanning exactly ten minutes.
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	w.hits = append(kept, now)

	if len(w.hits) < w.min {
		return len(w.hits), false
	}
	count := len(w.hits)
	w.hits = w.hits[:0]
	return count, true
}

// validateVigilance reports a window configuration that cannot be carried out.
// Every error wraps [ErrUsage], so each of them is exit code 2 rather than a
// run that quietly does something else.
func (o Options) validateVigilance() error {
	if o.Window < 0 {
		return fmt.Errorf("%w: negative window %s", ErrUsage, o.Window)
	}
	if o.MinCount < 0 {
		return fmt.Errorf("%w: negative minimum count %d", ErrUsage, o.MinCount)
	}
	if o.Absent && o.MinCount > 0 {
		return fmt.Errorf("%w: absence and a minimum count are opposite readings of the same window; "+
			"use --absent to wait for silence or --min-count to wait for a rate, not both", ErrUsage)
	}
	if o.Absent && o.Window <= 0 {
		return fmt.Errorf("%w: absence needs a window to be absent for; pass --window", ErrUsage)
	}
	if o.MinCount > 0 && o.Window <= 0 {
		return fmt.Errorf("%w: a minimum count needs a window to count within; pass --window", ErrUsage)
	}
	if o.Window > 0 && !o.Absent && o.MinCount == 0 {
		return fmt.Errorf("%w: a window describes either an absence or a minimum count; "+
			"pass --absent or --min-count alongside it", ErrUsage)
	}
	return nil
}

// noteMatch records that something matched, which is what resets an absence
// window. It is called for every emitted match, including the ones a minimum
// count has not yet let fire.
func (r *runner) noteMatch(at time.Time) {
	r.lastMatch = at
	r.hasMatch = true
	r.lastActivity = r.clk.Now()
}

// armAbsence returns the timer an absence run waits on, and nil for every
// other run.
func (r *runner) armAbsence() <-chan time.Time {
	if !r.opts.Absent {
		return nil
	}
	r.lastActivity = r.clk.Now()
	return r.clk.After(r.opts.Window)
}

// onAbsence handles an expired absence timer.
//
// A match since the timer was armed does not cancel it — there is nothing to
// cancel a [clock.Clock] timer with — so the deadline is re-armed for the
// remainder of the window instead, exactly as the keepalive cadence is. The
// second return is the timer to wait on next, nil once the run is over.
func (r *runner) onAbsence() (<-chan time.Time, bool, error) {
	if quiet := r.clk.Now().Sub(r.lastActivity); quiet < r.opts.Window {
		return r.clk.After(r.opts.Window - quiet), false, nil
	}

	last := absenceNever
	if r.hasMatch {
		last = r.lastMatch.UTC().Format(time.RFC3339Nano)
	}
	name := r.conditionList()
	ev := event.New(event.KindMatch, r.clk.Now())
	ev.Condition = name
	// The silence belongs to the whole run rather than to one observation,
	// so there is no source, target or payload to report — and "matched"
	// says how it was satisfied rather than claiming a matcher fired.
	ev.Matched = map[string]string{name: "absent"}
	ev.Extracted = map[string]string{
		MetaAbsence:   "true",
		MetaWindow:    r.opts.Window.String(),
		MetaLastMatch: last,
	}
	if err := r.emitCounted(ev); err != nil {
		return nil, false, err
	}

	// An absence that fires *is* the awaited event, so it counts towards
	// satisfaction like any match: `wait` exits 0 here. A `watch`, whose
	// count is unreachable, re-arms and reports the next silence too.
	if r.fires >= r.want {
		return nil, true, nil
	}
	r.lastActivity = r.clk.Now()
	return r.clk.After(r.opts.Window), false, nil
}

// emitCounted writes a synthesised match event through the same checkpoint,
// numbering and counting path an observed one takes, so that --ack, --count
// and a resumed run treat an absence exactly like a match.
func (r *runner) emitCounted(ev event.Event) error {
	if st := r.opts.State; st != nil {
		checkpointed, err := st.Checkpoint(ev)
		if err != nil {
			return fmt.Errorf("checkpoint absence: %w", err)
		}
		r.seq = checkpointed.Seq
		ev = checkpointed
	} else {
		r.seq++
		ev.Seq = r.seq
	}
	if err := r.emit(ev); err != nil {
		return err
	}
	r.matches++
	r.fires++
	return nil
}

// PayloadMode selects how much of an observation a match event carries.
//
// It is a security control rather than a formatting preference. A match event
// is how monitaurus wakes an agent, and in the ordinary case its payload is a
// sentence somebody else wrote — a Slack message, a webhook body, a NOTIFY
// payload. Everything that travels is text that will be read by something with
// the agent's permissions, so the useful question is not "can I see the body?"
// but "how little of it do I need?".
type PayloadMode string

const (
	// PayloadFull carries the whole observed body. It is the default, and
	// what every release before this one did.
	PayloadFull PayloadMode = "full"
	// PayloadExtracted carries no body at all: only the fields the
	// condition's own --extract expressions pulled out. It is the
	// recommended form for a content-bearing source — extract the sender
	// and the timestamp, not the prose — because it reduces the
	// attacker-authored surface to fields the operator named in advance.
	PayloadExtracted PayloadMode = "extracted"
	// PayloadNone carries neither a body nor extracted values: the event
	// reports that a condition was satisfied, which is sometimes all a
	// caller needs to act.
	PayloadNone PayloadMode = "none"
)

// PayloadModes returns the modes in help order.
func PayloadModes() []PayloadMode { return []PayloadMode{PayloadFull, PayloadExtracted, PayloadNone} }

// validate reports an unknown mode.
func (m PayloadMode) validate() error {
	switch m {
	case "", PayloadFull, PayloadExtracted, PayloadNone:
		return nil
	default:
		return fmt.Errorf("unknown payload mode %q; want one of full, extracted, none", m)
	}
}

// payloadMode resolves the run's effective payload mode, honouring the older
// boolean spelling so that a caller which has not been updated behaves exactly
// as it did.
func (r *runner) payloadMode() PayloadMode {
	if r.opts.Payload != "" {
		return r.opts.Payload
	}
	if r.opts.IncludePayload {
		return PayloadFull
	}
	return PayloadNone
}
