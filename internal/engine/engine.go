// Package engine runs a set of wait conditions to completion.
//
// A condition pairs one [source.Source] with zero or more [match.Matcher]s.
// The engine starts every condition's source concurrently, fans their
// observations into a single loop, decides which observations satisfy which
// condition, emits the resulting events through an [event.Encoder], and
// returns the exit code the process should use.
//
// Three rules shape the design:
//
//   - All timing goes through a [clock.Clock]. The engine never sleeps, so
//     tests drive backoff and timeouts deterministically.
//   - Retry is the default. A source returning an ordinary error is restarted
//     after a jittered exponential [Backoff]; only an error satisfying
//     [source.IsFatal] ends the run.
//   - Checkpoint before print. When a state store is configured, every match
//     is durably recorded before it is written to stdout, so a crash costs a
//     duplicate rather than a lost event.
//
// Two optional filters sit between a source and its matchers:
//
//   - Throttle-collect debouncing ([Options.Debounce], [Condition.Debounce])
//     collects a burst into one batch and delivers it as a unit; see
//     [batcher] and the [MetaBatchSize] family of event keys.
//   - A sliding dedupe window ([Options.DedupWindow]) suppresses an
//     observation the run already emitted. It complements, rather than
//     replaces, the state store's permanent across-run dedupe; see [dedupe].
package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// Mode selects how multiple conditions combine.
type Mode string

const (
	// ModeAny satisfies the run as soon as one condition matches. It is the
	// default.
	ModeAny Mode = "any"
	// ModeAll requires every condition to have matched at least once.
	ModeAll Mode = "all"
)

// Condition is one thing to wait for: a source to observe and the matchers
// that decide whether what it saw counts.
type Condition struct {
	// Name identifies the condition in emitted events. It should be unique
	// within a run; when empty the engine substitutes the source identity.
	Name string
	// Source produces observations. Required.
	Source source.Source
	// Matchers must all report a match for the observation to satisfy this
	// condition. An empty slice means every observation matches, which is
	// how "wait until this source emits anything" is expressed.
	Matchers []match.Matcher
	// Debounce overrides [Options.Debounce] for this condition. Zero
	// inherits the run-wide setting; a negative value disables debouncing
	// for this condition even when the run enables it. See
	// [DefaultDebounceWindow].
	Debounce time.Duration
	// Stream splits a polled source's payload into items and selects
	// whether every item or only an unseen one is reported. The zero value
	// reports whole observations, which is what every condition did before
	// item streaming existed. See [Stream].
	Stream Stream
}

// Options configures a single [Run].
type Options struct {
	// Conditions are the things to wait for. At least one is required.
	Conditions []Condition
	// Mode selects how conditions combine. Empty means [ModeAny].
	Mode Mode
	// Timeout bounds the run. Zero means wait forever.
	Timeout time.Duration
	// Count is how many matches must accumulate before the run succeeds.
	// Values below one are treated as one.
	Count int
	// Resumable keeps run state on timeout and reports
	// [ExitResumableTimeout] instead of [ExitTimeout], so the caller can
	// pick the run back up.
	Resumable bool
	// Ack acknowledges every persisted event up to this sequence number
	// before the run starts, dropping them from the replay set. Zero
	// acknowledges nothing.
	Ack int
	// KeepaliveInterval emits a keepalive event when no event has been
	// written for this long. Any event written resets the cadence. Zero
	// disables keepalives.
	KeepaliveInterval time.Duration
	// Debounce is the run-wide throttle-collect window: the first
	// observation from a condition opens a window, everything that
	// condition produces inside it is collected, and the batch is
	// evaluated and delivered as one unit when the window closes. Zero
	// disables debouncing; [DefaultDebounceWindow] is the conventional
	// value to pass. Per-condition overrides live on [Condition.Debounce].
	Debounce time.Duration
	// DedupWindow suppresses an observation whose (Source, ID) — or
	// (Source, hash of Body) when ID is empty — was already emitted less
	// than this long ago. Zero disables it; [DefaultDedupWindow] is the
	// conventional value to pass. This is a within-run sliding window,
	// independent of the state store's permanent across-run dedupe.
	DedupWindow time.Duration
	// Absent inverts what the run waits for: the condition fires when
	// *nothing* matched for a whole [Options.Window], and any match resets
	// the window. It requires a window, and excludes MinCount. See the
	// vigilance primitives in vigilance.go.
	Absent bool
	// MinCount fires only once this many matches have landed inside one
	// sliding [Options.Window]. Below one it is off. It requires a window,
	// and excludes Absent.
	MinCount int
	// Window is the span both vigilance primitives measure over. It is
	// meaningless, and refused, without one of them.
	Window time.Duration
	// Control receives supervision commands bridged from the run's local
	// control socket: an immediate poll, a graceful stop, a cursor reset,
	// a synthetic injection, a status question. Nil means the run is not
	// supervised. It is the only instruction path into a running engine;
	// nothing an observation carries can ever reach it.
	Control <-chan ControlRequest
	// Clock supplies time. Nil means the wall clock.
	Clock clock.Clock
	// Encoder writes events. Nil discards them.
	Encoder *event.Encoder
	// State persists delivery progress and dedupe keys. Nil means the run
	// is not resumable and events are numbered in memory only.
	State *state.Store
	// Backoff controls source restart delays. The zero value uses the
	// documented defaults.
	Backoff Backoff
	// IncludePayload attaches the observation body to match events. It is
	// the older spelling of Payload: when Payload is empty, true means
	// [PayloadFull] and false means [PayloadNone].
	IncludePayload bool
	// Payload selects how much of an observation a match event carries.
	// Empty defers to IncludePayload. See [PayloadMode], and the reason
	// the narrow modes exist: a payload is attacker-authored text being
	// handed to an agent, so the amount of it that travels is a security
	// decision.
	Payload PayloadMode
}

// Result summarises how a run ended.
type Result struct {
	// ExitCode is the process exit status; see the Exit* constants.
	ExitCode int
	// Reason is a short human-readable explanation, also carried on the
	// done event.
	Reason string
	// Matches is how many match events the run emitted, excluding replays.
	Matches int
}

// ErrUsage marks a configuration problem, which maps to [ExitUsage].
var ErrUsage = errors.New("invalid configuration")

// Validate reports whether the options describe a runnable configuration.
// Every error it returns wraps [ErrUsage].
func (o Options) Validate() error {
	if len(o.Conditions) == 0 {
		return fmt.Errorf("%w: no conditions to wait for", ErrUsage)
	}
	switch o.Mode {
	case "", ModeAny, ModeAll:
	default:
		return fmt.Errorf("%w: unknown mode %q", ErrUsage, o.Mode)
	}
	if o.Timeout < 0 {
		return fmt.Errorf("%w: negative timeout %s", ErrUsage, o.Timeout)
	}
	if o.Debounce < 0 {
		return fmt.Errorf("%w: negative debounce window %s", ErrUsage, o.Debounce)
	}
	if o.DedupWindow < 0 {
		return fmt.Errorf("%w: negative dedupe window %s", ErrUsage, o.DedupWindow)
	}
	if o.KeepaliveInterval < 0 {
		return fmt.Errorf("%w: negative keepalive interval %s", ErrUsage, o.KeepaliveInterval)
	}
	if err := o.validateVigilance(); err != nil {
		return err
	}
	if err := o.Payload.validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	seen := make(map[string]struct{}, len(o.Conditions))
	for i, c := range o.Conditions {
		if c.Source == nil {
			return fmt.Errorf("%w: condition %d has no source", ErrUsage, i)
		}
		name := c.displayName()
		if _, dup := seen[name]; dup {
			return fmt.Errorf("%w: duplicate condition name %q", ErrUsage, name)
		}
		seen[name] = struct{}{}
		if err := c.Stream.validate(); err != nil {
			return fmt.Errorf("%w: condition %q: %w", ErrUsage, name, err)
		}
	}
	return nil
}

func (c Condition) displayName() string {
	if c.Name != "" {
		return c.Name
	}
	if c.Source != nil {
		return c.Source.Identity()
	}
	return ""
}

// observed carries an observation together with the condition it came from.
type observed struct {
	cond int
	obs  source.Observation
}

// Run waits for the configured conditions and returns the exit code to use.
//
// Run always attempts to emit a done event before returning, even on failure.
// A non-nil error accompanies a non-zero exit code and describes the failure;
// a timeout or an unsatisfied wait is reported through the exit code with a
// nil error, since neither is a malfunction.
func Run(ctx context.Context, opts Options) (Result, error) {
	if err := opts.Validate(); err != nil {
		return Result{ExitCode: ExitUsage, Reason: err.Error()}, err
	}

	clk := opts.Clock
	if clk == nil {
		clk = clock.New()
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeAny
	}
	want := opts.Count
	if want < 1 {
		want = 1
	}

	r := &runner{
		opts:     opts,
		clk:      clk,
		mode:     mode,
		want:     want,
		batch:    newBatcher(opts),
		dedup:    newDedupe(opts.DedupWindow),
		trackers: newTrackers(opts),
		traps:    newTraps(opts),
		win:      newWindow(opts),
	}
	res, err := r.run(ctx)

	// The done event is best-effort: a broken stdout must not mask the real
	// outcome, but it does downgrade a clean run to a runtime error.
	if derr := r.emit(event.Done(clk.Now(), res.ExitCode, res.Reason)); derr != nil && err == nil {
		res.ExitCode = ExitRuntimeError
		res.Reason = derr.Error()
		err = derr
	}
	return res, err
}

type runner struct {
	opts  Options
	clk   clock.Clock
	mode  Mode
	want  int
	batch *batcher
	dedup *dedupe
	// trackers hold per-condition item-streaming state, indexed like
	// Options.Conditions. An entry is nil for a condition that does not
	// split its payload into items.
	trackers []*tracker
	// traps hold per-condition records of undecodable bodies, indexed like
	// Options.Conditions. See notjson.go.
	traps []*jsonTrap
	// win is the sliding match-count window, nil unless the run aggregates.
	win *window

	// matches counts the match events written, which is what Result
	// reports. fires counts the ones that count towards satisfaction: the
	// two differ only when a minimum count is set, where the matches below
	// the threshold are reported but do not end the run.
	matches int
	fires   int
	seq     int

	// startedAt is when the run loop opened, reported on a status poke.
	startedAt time.Time

	// deadline is when the run's --timeout expires, zero when it has none.
	// It is kept so that a keepalive coming due at the same instant as the
	// timeout does not race it.
	deadline time.Time

	// lastMatch is when the run last matched, and hasMatch whether it ever
	// did; lastActivity is the point an absence window measures silence
	// from. See vigilance.go.
	lastMatch    time.Time
	hasMatch     bool
	lastActivity time.Time

	// lastWrite is when the most recent event was written. The keepalive
	// cadence measures from it, so a run producing real events does not
	// also produce keepalives.
	lastWrite time.Time
	// batches counts delivered batches, numbering [MetaBatchID].
	batches int
}

func (r *runner) emit(ev event.Event) error {
	if !ev.Event.Diagnostic() {
		// Diagnostics go to stderr; only the event stream resets the
		// keepalive cadence.
		r.lastWrite = r.clk.Now()
	}
	if r.opts.Encoder == nil {
		return nil
	}
	return r.opts.Encoder.Encode(ev)
}

func (r *runner) emitDiag(ev event.Event) {
	// Diagnostics are advisory; a failure to write one is not worth
	// failing a run over.
	_ = r.emit(ev)
}

func (r *runner) run(ctx context.Context) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r.startedAt = r.clk.Now()
	open := event.New(event.KindOpen, r.clk.Now())
	open.Condition = r.conditionList()
	if err := r.emit(open); err != nil {
		return Result{ExitCode: ExitRuntimeError, Reason: err.Error()}, err
	}

	if res, err, done := r.resume(); done {
		return res, err
	}

	fired := make([]bool, len(r.opts.Conditions))
	obsCh := make(chan observed)
	errCh := make(chan error, 1)
	// batchCh carries the index of a condition whose throttle-collect
	// window has closed. It is buffered per condition so a window goroutine
	// never blocks the loop it is reporting to.
	batchCh := make(chan int, len(r.opts.Conditions))

	for i, c := range r.opts.Conditions {
		go r.supervise(ctx, i, c, obsCh, errCh)
	}

	var timeoutCh <-chan time.Time
	if r.opts.Timeout > 0 {
		timeoutCh = r.clk.After(r.opts.Timeout)
		r.deadline = r.clk.Now().Add(r.opts.Timeout)
	}
	var keepaliveCh <-chan time.Time
	if r.opts.KeepaliveInterval > 0 {
		keepaliveCh = r.clk.After(r.opts.KeepaliveInterval)
	}
	absenceCh := r.armAbsence()

	for {
		select {
		case <-ctx.Done():
			return Result{
				ExitCode: ExitMatched,
				Reason:   "canceled",
				Matches:  r.matches,
			}, nil

		case <-timeoutCh:
			return r.onTimeout()

		case <-keepaliveCh:
			// The run is already over: a keepalive saying "still
			// waiting" past the deadline is noise, and when both
			// timers come due at once the select would otherwise
			// pick between them at random.
			if !r.deadline.IsZero() && !r.clk.Now().Before(r.deadline) {
				return r.onTimeout()
			}
			// A real event written since the timer was armed
			// pushes the next keepalive out, so the cadence
			// measures silence rather than wall time.
			if quiet := r.clk.Now().Sub(r.lastWrite); quiet < r.opts.KeepaliveInterval {
				keepaliveCh = r.clk.After(r.opts.KeepaliveInterval - quiet)
				continue
			}
			// Keepalives are advisory: a failure to write one
			// should not abort an otherwise healthy wait.
			_ = r.emit(event.New(event.KindKeepalive, r.clk.Now()))
			keepaliveCh = r.clk.After(r.opts.KeepaliveInterval)

		case <-absenceCh:
			next, satisfied, err := r.onAbsence()
			if err != nil {
				return Result{
					ExitCode: exitFor(err),
					Reason:   err.Error(),
					Matches:  r.matches,
				}, err
			}
			if satisfied {
				// The silence is the awaited event, so this is
				// a clean, matched exit like any other.
				return Result{
					ExitCode: ExitMatched,
					Reason:   "absent",
					Matches:  r.matches,
				}, nil
			}
			absenceCh = next

		case req := <-r.opts.Control:
			if stop := r.handleControl(req); stop {
				// A poked stop is a graceful one: state is kept
				// whatever --resumable said, because somebody
				// stopping a run by hand intends to pick it up.
				return Result{
					ExitCode: ExitResumableTimeout,
					Reason:   "stopped by poke (state kept, resumable)",
					Matches:  r.matches,
				}, nil
			}

		case err := <-errCh:
			// Only fatal errors reach the main loop; retryable ones
			// are handled inside supervise.
			return Result{
				ExitCode: ExitSourceFatal,
				Reason:   err.Error(),
				Matches:  r.matches,
			}, err

		case o := <-obsCh:
			if r.batch.enabled(o.cond) {
				// Collect: the batch is evaluated when its
				// window closes, not now.
				if w, arm := r.batch.collect(o.cond, o.obs); arm {
					armWindow(ctx, r.clk, w, o.cond, batchCh)
				}
				continue
			}
			satisfied, err := r.handleBatch(o.cond, []source.Observation{o.obs}, false, fired)
			if err != nil {
				return Result{
					ExitCode: exitFor(err),
					Reason:   err.Error(),
					Matches:  r.matches,
				}, err
			}
			if satisfied {
				return Result{
					ExitCode: ExitMatched,
					Reason:   "matched",
					Matches:  r.matches,
				}, nil
			}

		case idx := <-batchCh:
			satisfied, err := r.handleBatch(idx, r.batch.take(idx), true, fired)
			if err != nil {
				return Result{
					ExitCode: exitFor(err),
					Reason:   err.Error(),
					Matches:  r.matches,
				}, err
			}
			if satisfied {
				return Result{
					ExitCode: ExitMatched,
					Reason:   "matched",
					Matches:  r.matches,
				}, nil
			}
		}
	}
}

// resume acknowledges persisted events and re-emits whatever is still
// outstanding. Its third return reports whether the run is already over.
func (r *runner) resume() (Result, error, bool) {
	st := r.opts.State
	if st == nil {
		return Result{}, nil, false
	}
	if r.opts.Ack > 0 {
		if err := st.Ack(r.opts.Ack); err != nil {
			return Result{ExitCode: ExitRuntimeError, Reason: err.Error()}, err, true
		}
	}
	r.seq = st.LastSeq()

	// An outbox entry the delivery cursor already covers was printed before
	// the run stopped, so re-emitting it would break the one promise
	// --emit new makes: an item is reported once. The outbox is for the
	// crash window between checkpoint and write, and an entry in that
	// window is *not* covered by the cursor, so this suppresses the
	// duplicates without weakening at-least-once delivery.
	stale := map[int]bool{}
	for _, ev := range st.Replay() {
		if r.deliveredBefore(ev) {
			stale[ev.Seq] = true
			continue
		}
		if err := r.emit(ev); err != nil {
			return Result{ExitCode: ExitRuntimeError, Reason: err.Error()}, err, true
		}
	}
	if len(stale) > 0 {
		// Dropped rather than merely skipped: an entry replayed and
		// suppressed on every restart would keep the state file growing
		// for the life of the run.
		if err := st.Discard(stale); err != nil {
			return Result{ExitCode: ExitRuntimeError, Reason: err.Error()}, err, true
		}
		r.emitDiag(event.Log(r.clk.Now(), fmt.Sprintf(
			"resume: %d retained event(s) were already delivered under --emit new "+
				"and were not replayed; the delivery cursor accounts for them",
			len(stale))))
	}
	return Result{}, nil, false
}

// deliveredBefore reports whether a persisted outbox entry describes an item
// the run's own delivery cursor says it already emitted.
func (r *runner) deliveredBefore(ev event.Event) bool {
	if ev.Event != event.KindMatch || ev.ItemKey == "" {
		// Only an item-wise match can be matched against a cursor. An
		// event from a condition that tracks no items replays as it
		// always has.
		return false
	}
	for i, c := range r.opts.Conditions {
		if c.displayName() != ev.Condition {
			continue
		}
		return r.trackers[i].delivered(ev.ItemKey, ev.Cursor)
	}
	return false
}

func (r *runner) onTimeout() (Result, error) {
	if r.opts.Resumable {
		return Result{
			ExitCode: ExitResumableTimeout,
			Reason:   "timeout (state kept, resumable)",
			Matches:  r.matches,
		}, nil
	}
	if st := r.opts.State; st != nil {
		if err := st.Remove(); err != nil {
			r.emitDiag(event.Errorf(r.clk.Now(), err))
		}
	}
	return Result{ExitCode: ExitTimeout, Reason: "timeout", Matches: r.matches}, nil
}

// candidate is an observation that passed its condition's matchers, together
// with whatever they extracted from it.
type candidate struct {
	obs       source.Observation
	extracted map[string]string
}

// verdict pairs one item with the candidate it produced, nil when the
// matchers declined it. Keeping the declined items in the list is what lets
// the cursor move past them: an item the matchers looked at and rejected is
// not new any more.
type verdict struct {
	it   item
	cand *candidate
}

// collect turns one condition's delivered observations into the items its
// matchers will see, applying the new-only filter.
//
// The second result reports that this poll established the baseline, and so
// must not be emitted at all: the first successful poll of a polled source
// fixes the position rather than replaying whatever history the source happens
// to return.
func (r *runner) collect(tr *tracker, name string, trap *jsonTrap, batch []source.Observation) ([]item, bool, error) {
	if tr == nil {
		out := make([]item, 0, len(batch))
		for _, obs := range batch {
			out = append(out, item{obs: obs})
		}
		return out, false, nil
	}

	var items []item
	for _, obs := range batch {
		split, err := tr.split(obs)
		if err != nil {
			// A body that will not decode is the same mistake
			// whether it was the item splitter or a matcher that
			// found it, so it gets the same once-loud, then-fatal
			// treatment. See notjson.go.
			var nj *match.NotJSON
			if errors.As(err, &nj) {
				msg, fatal := trap.observe(name, nj)
				if msg != "" {
					ev := event.Log(r.clk.Now(), msg)
					ev.Condition = name
					r.emitDiag(ev)
				}
				if fatal != nil {
					return nil, false, fatal
				}
				continue
			}
			// Any other split failure is a non-decision about that
			// observation, reported like a matcher's: the run
			// carries on and the next poll tries again.
			r.emitDiag(event.Errorf(r.clk.Now(), fmt.Errorf("condition %q: %w", name, err)))
			continue
		}
		items = append(items, split...)
	}
	if tr.cursorMissing(items) {
		r.emitDiag(event.Errorf(r.clk.Now(), fmt.Errorf(
			"condition %q: cursor %q produced no value for an item; an item with no cursor "+
				"orders below every item that has one, so it will not be reported as new",
			name, tr.cfg.Cursor.Expr())))
	}
	if !tr.cfg.newOnly() {
		return tr.annotate(items), false, nil
	}
	if !tr.baselined() {
		// The baseline is the point before which nothing is claimed to
		// be known, so it is not counted either: the first occurrence
		// of anything is its first *reported* occurrence.
		n, err := tr.baseline(items)
		if err != nil {
			return nil, true, err
		}
		r.emitDiag(r.baselineEvent(name, n, tr.cur.Value))
		return nil, true, nil
	}
	return tr.annotate(tr.selectNew(items)), false, nil
}

// baselineEvent is the log line a first poll produces: it says how much
// history was deliberately skipped, which is the one thing a caller cannot
// otherwise tell apart from "the source had nothing to say".
func (r *runner) baselineEvent(name string, items int, cursor string) event.Event {
	ev := event.Log(r.clk.Now(), fmt.Sprintf(
		"condition %q: baseline: %d item(s) already present, not reported; "+
			"only items newer than this are", name, items))
	ev.Condition = name
	ev.Cursor = cursor
	ev.Extracted = map[string]string{MetaBaselineItems: itoa(items)}
	return ev
}

// handleBatch evaluates one condition's observations and reports whether the
// run is satisfied. An unbatched observation arrives here as a batch of one
// with batched false, which emits exactly what it did before debouncing
// existed; a batch delivered from a closed throttle-collect window arrives
// with batched true, which adds the batch metadata.
//
// The whole batch is evaluated before anything is emitted, so every match
// event in it can carry the batch's final size, and the run's satisfaction is
// checked only once the batch has been written: a batch is delivered as a
// unit, so Count may be overshot by at most one batch.
func (r *runner) handleBatch(idx int, batch []source.Observation, batched bool, fired []bool) (bool, error) {
	cond := r.opts.Conditions[idx]
	name := cond.displayName()
	tr := r.trackers[idx]

	items, baselined, err := r.collect(tr, name, r.traps[idx], batch)
	if err != nil || baselined {
		return false, err
	}

	// Every item is evaluated before anything is emitted, so each match
	// event can carry the batch's final size.
	verdicts := make([]verdict, 0, len(items))
	total := 0
	for _, it := range items {
		c, err := r.evaluate(cond, name, r.traps[idx], it.obs)
		if err != nil {
			return false, err
		}
		if c != nil {
			total++
		}
		verdicts = append(verdicts, verdict{it: it, cand: c})
	}
	if total == 0 {
		// Nothing to report, but a poll whose items were examined has
		// still moved on: what the matchers declined is not new.
		return false, r.advance(tr, verdicts)
	}

	if batched {
		r.batches++
	}
	emitted := 0
	for _, v := range verdicts {
		if v.cand != nil {
			c := *v.cand
			if batched {
				c.extracted = setMeta(c.extracted, MetaBatchSize, itoa(total))
				c.extracted = setMeta(c.extracted, MetaBatchIndex, itoa(emitted))
				c.extracted = setMeta(c.extracted, MetaBatchID, itoa(r.batches))
			}
			if v.it.dups > 0 {
				c.extracted = setMeta(c.extracted, MetaDupsCollapsed, itoa(v.it.dups))
			}
			// The sliding window is told about every match, and
			// reports whether this one completed the threshold. A
			// run with no minimum count has no window, and every
			// match completes a threshold of one.
			now := r.clk.Now()
			count, reached := r.win.record(now)
			if reached && r.win != nil {
				c.extracted = setMeta(c.extracted, MetaCount, itoa(count))
				c.extracted = setMeta(c.extracted, MetaWindow, r.opts.Window.String())
			}
			// Record the dedupe key before printing, for the same
			// reason the state store checkpoints before printing:
			// the window must never claim an event was not emitted
			// when it was.
			r.dedup.record(c.obs, now)
			if err := r.emitMatch(name, c.obs, c.extracted, v.it); err != nil {
				return false, err
			}
			r.matches++
			// Any match resets an absence window, whether or not it
			// was enough to satisfy a minimum count: something did
			// arrive, so this is not a silence.
			r.noteMatch(now)
			// In absence mode the awaited event is the silence, so
			// an observed match never satisfies the run: it is
			// reported — a heartbeat is worth seeing — and it resets
			// the window, but only the window expiring ends the wait.
			if reached && !r.opts.Absent {
				r.fires++
			}
			emitted++
			fired[idx] = true
		}
		// The cursor moves only once this item's own match event has
		// been checkpointed and written, and only ever behind the
		// items already dealt with: that is what makes a `wait` that
		// exits here, or a `watch` killed here, resume at the first
		// item it did not deliver.
		if err := r.advanceOne(tr, v.it); err != nil {
			return false, err
		}
	}

	if r.fires < r.want {
		return false, nil
	}
	if r.mode == ModeAll {
		for _, f := range fired {
			if !f {
				return false, nil
			}
		}
	}
	return true, nil
}

// evaluate applies the dedupe gates and the condition's matchers to one
// observation, returning nil when it must not be emitted.
func (r *runner) evaluate(cond Condition, name string, trap *jsonTrap, obs source.Observation) (*candidate, error) {
	// Across runs: the state store remembers identified observations
	// permanently, so a resumed run never re-delivers one.
	if st := r.opts.State; st != nil && obs.ID != "" {
		if !st.MarkSeen(obs.Source, obs.ID) {
			return nil, nil
		}
	}
	// Within this run: the sliding window collapses a source that
	// restates the same item, and forgets it once the window passes.
	if r.dedup.suppressed(obs, r.clk.Now()) {
		return nil, nil
	}

	extracted := map[string]string{}
	decodedOne := false
	for _, m := range cond.Matchers {
		v, err := m.Match(obs)
		if err != nil {
			// A body no JSON matcher can decode is reported by the
			// trap rather than as a bare matcher error: once,
			// loudly, with the cause named, and fatally when the
			// condition provably cannot ever match. See notjson.go.
			var nj *match.NotJSON
			if errors.As(err, &nj) {
				msg, fatal := trap.observe(name, nj)
				if msg != "" {
					ev := event.Log(r.clk.Now(), msg)
					ev.Condition = name
					r.emitDiag(ev)
				}
				return nil, fatal
			}
			r.emitDiag(event.Errorf(r.clk.Now(), fmt.Errorf("condition %q: matcher: %w", name, err)))
			return nil, nil
		}
		decodedOne = true
		if !v.Matched {
			r.noteDecoded(trap, decodedOne)
			return nil, nil
		}
		// In the narrowest payload mode the matchers still decide, but
		// nothing they read out of the observation travels: the event
		// reports the fact of a match and the engine's own metadata,
		// and no attacker-authored text at all.
		if r.payloadMode() == PayloadNone {
			continue
		}
		for k, val := range v.Extracted {
			extracted[k] = val
		}
	}
	r.noteDecoded(trap, decodedOne)
	return &candidate{obs: obs, extracted: extracted}, nil
}

// noteDecoded clears a condition's non-JSON streak once one of its matchers
// has decided about a body, which is proof the body decoded. A condition with
// no matchers at all decides nothing and clears nothing.
func (r *runner) noteDecoded(trap *jsonTrap, decoded bool) {
	if trap != nil && decoded {
		trap.decoded()
	}
}

// advance moves a condition's cursor past every item in verdicts, for the
// case where none of them matched.
func (r *runner) advance(tr *tracker, verdicts []verdict) error {
	for _, v := range verdicts {
		if err := r.advanceOne(tr, v.it); err != nil {
			return err
		}
	}
	return nil
}

// advanceOne records that one item has been dealt with. It is a no-op for a
// condition that is neither tracking what is new nor counting recurrences,
// which keeps the cost of the default mode at one nil check.
func (r *runner) advanceOne(tr *tracker, it item) error {
	if tr == nil {
		return nil
	}
	return tr.commit(it)
}

// setMeta writes an engine-owned key into an extracted map, creating the map
// when the matchers produced none.
func setMeta(m map[string]string, key, value string) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	m[key] = value
	return m
}

func (r *runner) emitMatch(name string, obs source.Observation, extracted map[string]string, it item) error {
	ev := event.New(event.KindMatch, r.clk.Now())
	ev.Condition = name
	ev.Source = obs.Source
	ev.Target = obs.Target
	ev.Matched = map[string]string{name: "true"}
	ev.ItemKey = it.key
	ev.Cursor = it.cursor
	if it.fp != "" {
		extracted = setMeta(extracted, MetaFingerprint, it.fp)
		extracted = setMeta(extracted, MetaSeenCount, itoa(it.seen))
		if it.firstSeen != "" {
			extracted = setMeta(extracted, MetaFirstSeen, it.firstSeen)
		}
	}
	if len(extracted) > 0 {
		ev.Extracted = extracted
	}
	// The classification travels with the event, so a consumer can branch
	// on it without a table of source kinds of its own.
	ev.Untrusted = source.Untrusted(obs.Source)
	if r.payloadMode() == PayloadFull {
		ev.Payload = event.EncodePayload(obs.Body)
	}

	if st := r.opts.State; st != nil {
		// Checkpoint before printing: a crash here replays, it does not
		// drop.
		checkpointed, err := st.Checkpoint(ev)
		if err != nil {
			return fmt.Errorf("checkpoint match: %w", err)
		}
		r.seq = checkpointed.Seq
		return r.emit(checkpointed)
	}
	r.seq++
	ev.Seq = r.seq
	return r.emit(ev)
}

// supervise runs one condition's source, restarting it after retryable
// failures and reporting fatal ones on errCh.
func (r *runner) supervise(ctx context.Context, idx int, c Condition, obsCh chan<- observed, errCh chan<- error) {
	name := c.displayName()
	attempt := 0

	for {
		if ctx.Err() != nil {
			return
		}
		err := r.runOnce(ctx, idx, c, obsCh)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			// A clean return means the source is finished. Nothing
			// more will arrive from it; leave the loop so the run
			// can still be satisfied by another condition or time
			// out.
			return
		case source.IsFatal(err):
			select {
			case errCh <- fmt.Errorf("condition %q: %w", name, err):
			case <-ctx.Done():
			}
			return
		}

		attempt++
		delay := r.opts.Backoff.Delay(attempt)
		r.emitDiag(r.retryEvent(name, attempt, delay, err))
		if serr := clock.Sleep(ctx, r.clk, delay); serr != nil {
			return
		}
	}
}

// retryEvent describes a retryable source failure and the backoff that
// follows it. The message stays human-readable; the structured fields
// ([MetaAttempt], [MetaRetryIn], [MetaRetryInMS]) let an agent act on it.
func (r *runner) retryEvent(name string, attempt int, delay time.Duration, err error) event.Event {
	ev := event.Errorf(r.clk.Now(), fmt.Errorf(
		"condition %q failed (attempt %d), retrying in %s: %w", name, attempt, delay, err))
	ev.Condition = name
	ev.Extracted = map[string]string{
		MetaAttempt:   itoa(attempt),
		MetaRetryIn:   delay.String(),
		MetaRetryInMS: itoa(int(delay.Milliseconds())),
	}
	return ev
}

// runOnce starts the source once, forwarding its observations until it stops.
func (r *runner) runOnce(ctx context.Context, idx int, c Condition, obsCh chan<- observed) error {
	local := make(chan source.Observation)
	forwarded := make(chan struct{})

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		defer close(forwarded)
		for {
			select {
			case <-runCtx.Done():
				return
			case obs, ok := <-local:
				if !ok {
					return
				}
				select {
				case obsCh <- observed{cond: idx, obs: obs}:
				case <-runCtx.Done():
					return
				}
			}
		}
	}()

	err := c.Source.Run(runCtx, local)
	cancel()
	<-forwarded

	if err != nil && errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func (r *runner) conditionList() string {
	names := make([]string, 0, len(r.opts.Conditions))
	for _, c := range r.opts.Conditions {
		names = append(names, c.displayName())
	}
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ","
		}
		out += n
	}
	return out
}
