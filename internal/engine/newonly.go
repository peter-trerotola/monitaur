package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/peter-trerotola/monitaurus/internal/event/state"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// EmitMode selects which of a condition's items are reported.
type EmitMode string

const (
	// EmitAll reports every observation the matchers accept. It is the
	// default and the behaviour every release before item streaming had.
	EmitAll EmitMode = "all"
	// EmitNew reports only items the run has not delivered before: the
	// first successful poll establishes a baseline and emits nothing, and
	// every later poll emits one match per genuinely new item.
	EmitNew EmitMode = "new"
)

// EmitModes returns the values [EmitMode] may take, in help order.
func EmitModes() []EmitMode { return []EmitMode{EmitAll, EmitNew} }

// Stream turns a polled source's snapshot into a stream of items, and
// optionally reports only the ones that are new.
//
// A polled source re-reads the same thing every tick: `tools/call` on a chat
// server returns the last twenty messages, `gh run list` returns the last
// runs. Without this, "tell me about new messages" is the caller's problem,
// solved by a hand-rolled dedupe wrapper around monitaurus. With it, the
// problem is stated declaratively:
//
//   - Items splits one payload into the things worth matching separately.
//     When nil, the payload is one item, which is what every source did
//     before.
//   - Key identifies an item. Two polls that produce the same key produced
//     the same item. When nil, the item's own content is its identity.
//   - Cursor extracts an orderable high-water mark — a timestamp, a sequence
//     number, an id that ascends. It is what makes the state bounded: items
//     below the mark are gone for good and need not be remembered.
//   - Emit selects whether every item is reported or only the new ones.
//
// The zero Stream is inert: a condition carrying it behaves exactly as a
// condition with no Stream at all.
type Stream struct {
	// Items splits an observation's payload into items. Nil means the whole
	// payload is a single item.
	Items *match.Program
	// Key extracts an item's identity. Nil means the item's rendered
	// content is its identity.
	Key *match.Program
	// Cursor extracts an item's orderable position. Nil means there is no
	// cursor, and identity alone decides what is new.
	Cursor *match.Program
	// Emit selects which items are reported. Empty means [EmitAll].
	Emit EmitMode

	// Annotate turns on recurrence counting: every reported item gains a
	// fingerprint, the number of times that fingerprint has been reported
	// and the cursor value of its first occurrence. It never suppresses
	// anything; see [recurrence].
	Annotate bool
	// Fingerprint extracts the value recurrences are counted by. Nil with
	// Annotate set counts by the item's key — or, when there is no key
	// expression either, by the whole item payload.
	Fingerprint *match.Program
	// FingerprintCap bounds how many distinct fingerprints are remembered.
	// Zero means [DefaultFingerprintCap].
	FingerprintCap int
}

// active reports whether this Stream does anything at all.
func (s Stream) active() bool {
	return s.Items != nil || s.Key != nil || s.Cursor != nil || s.Emit == EmitNew || s.Annotate
}

// newOnly reports whether only unseen items are reported.
func (s Stream) newOnly() bool { return s.Emit == EmitNew }

// validate reports a Stream that cannot be carried out.
func (s Stream) validate() error {
	switch s.Emit {
	case "", EmitAll, EmitNew:
		return nil
	default:
		return fmt.Errorf("unknown emit mode %q", s.Emit)
	}
}

// item is one unit of a split payload, together with the identity and
// position its programs extracted from it.
type item struct {
	// obs is the observation the matchers see: the parent observation with
	// the item's own body in place of the payload's.
	obs source.Observation
	// key identifies the item.
	key string
	// cursor is the item's position, empty when the condition declares no
	// cursor expression or the expression found nothing.
	cursor string
	// hasCursor distinguishes "no cursor value" from "the empty string",
	// so that a cursor expression matching nothing is reported once rather
	// than silently ordering every item identically.
	hasCursor bool
	// order is the item's position within its poll, which breaks ties
	// between items sharing a cursor value so delivery is reproducible.
	order int
	// dups is how many same-key siblings this item stood in for within its
	// own poll; see [collapseByKey].
	dups int

	// val is the item's decoded value, kept so that recurrence annotation
	// can read a field out of it and write its own fields back in. hasVal
	// is false for an item whose payload is not JSON.
	val    any
	hasVal bool
	// fp, seen and firstSeen are the recurrence annotation, set only when
	// the condition turns it on. seen counts from one.
	fp        string
	seen      int
	firstSeen string
}

// tracker holds one condition's item-streaming state.
//
// There is one tracker per condition, owned by the runner's single loop, so it
// needs no locking. Its durable half lives in the state store under the
// condition's name; without a store it lives for the process only, which is
// what a run with no --run-id gets.
type tracker struct {
	cfg  Stream
	name string
	st   *state.Store
	cur  state.Cursor
	keys map[string]struct{}
	rec  *recurrence
	// warned records that the missing-cursor diagnostic has been said.
	warned bool
}

// newTrackers builds one tracker per condition, loading any persisted cursor.
func newTrackers(opts Options) []*tracker {
	out := make([]*tracker, len(opts.Conditions))
	for i, c := range opts.Conditions {
		if !c.Stream.active() {
			continue
		}
		t := &tracker{
			cfg:  c.Stream,
			name: c.displayName(),
			st:   opts.State,
			keys: map[string]struct{}{},
		}
		if t.st != nil {
			if cur, ok := t.st.Cursor(t.name); ok {
				t.cur = cur
				for _, k := range cur.Keys {
					t.keys[k] = struct{}{}
				}
			}
		}
		if c.Stream.Annotate {
			t.rec = newRecurrence(c.Stream.FingerprintCap, t.cur.Fingerprints)
		}
		out[i] = t
	}
	return out
}

// split turns one observation into the items its matchers should see.
//
// An observation whose body is not JSON cannot be split, which is an error
// rather than a silent pass-through: a condition that asked for items and got
// text got something it did not expect, and saying so beats matching the whole
// body as if nothing had been configured.
func (t *tracker) split(obs source.Observation) ([]item, error) {
	// No expression needs the payload parsed, so none of it is: --emit new
	// over a command that prints a line of text is tracked by the content
	// of that line, and never has to be JSON.
	if t.cfg.Items == nil && t.cfg.Key == nil && t.cfg.Cursor == nil {
		it := item{obs: obs, key: contentKey(obs.Body)}
		if t.cfg.Annotate {
			// Annotation wants the value, so that its fields can be
			// written back into an object. A body that is not JSON
			// is annotated on the event only.
			if v, err := match.Decode(obs.Body); err == nil {
				it.val, it.hasVal = v, true
			}
		}
		return []item{it}, nil
	}

	decoded, err := match.Decode(obs.Body)
	if err != nil {
		return nil, err
	}
	values := []any{decoded}
	if t.cfg.Items != nil {
		out, iErr := t.cfg.Items.Outputs(decoded)
		if iErr != nil {
			return nil, iErr
		}
		values = out
	}

	items := make([]item, 0, len(values))
	for i, v := range values {
		it := item{obs: obs, order: i, val: v, hasVal: true}
		if t.cfg.Items != nil {
			// Only a split payload replaces the body; a condition
			// that merely names a key or a cursor still matches
			// against exactly the bytes the source delivered.
			it.obs.Body = match.Encode(v)
		}
		key, err := t.identity(v, it.obs.Body)
		if err != nil {
			return nil, err
		}
		it.key = key
		if t.cfg.Cursor != nil {
			s, ok, cErr := t.cfg.Cursor.String(v)
			if cErr != nil {
				return nil, cErr
			}
			it.cursor, it.hasCursor = s, ok
		}
		items = append(items, it)
	}
	return items, nil
}

// identity returns an item's key: what the key program said, or a digest of
// the item's own bytes when there is no key program. Content identity is the
// right default — two polls that produced identical bytes produced the same
// item — and it keeps --emit new usable without a --key to write.
func (t *tracker) identity(v any, body []byte) (string, error) {
	if t.cfg.Key == nil {
		return contentKey(body), nil
	}
	s, ok, err := t.cfg.Key.String(v)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("key %q produced no value for an item; every item needs an identity",
			t.cfg.Key.Expr())
	}
	return s, nil
}

// cursorMissing reports whether any of these items has no cursor value even
// though the condition declares a cursor expression, and arranges to say so
// only once per run. Such an item orders below every item that has one, so it
// would be dropped after the baseline: a misspelled --cursor must be visible
// rather than quietly swallowing the stream.
func (t *tracker) cursorMissing(items []item) bool {
	if t.cfg.Cursor == nil || t.warned {
		return false
	}
	for _, it := range items {
		if !it.hasCursor {
			t.warned = true
			return true
		}
	}
	return false
}

// baselined reports whether the first poll has already been accounted for.
func (t *tracker) baselined() bool { return t.cur.Baselined }

// delivered reports whether the stored position already accounts for an item
// with this identity and cursor value — that is, whether this item was emitted
// before the run stopped.
//
// It answers for a *persisted outbox entry* the same question [tracker.selectNew]
// answers for a freshly polled item, by the same two rules and in the same
// order, so that "already delivered" means one thing in this package. The
// position is a sound record to ask: it advances only after an event has been
// checkpointed *and* written, so an item it covers reached the consumer, while
// an item checkpointed in the crash window the outbox exists for sits at or
// above the mark with its key unrecorded, and is correctly reported as not yet
// delivered.
//
// A condition that is not tracking what is new, or has not baselined, has no
// such record and never suppresses a replay.
func (t *tracker) delivered(itemKey, cursor string) bool {
	if t == nil || !t.cfg.newOnly() || !t.baselined() {
		return false
	}
	if _, seen := t.keys[itemKey]; seen {
		return true
	}
	return compareCursors(cursor, t.cur.Value) < 0
}

// baseline records the position of a first poll without emitting any of it.
// It returns how many items were skipped, for the log line that says so.
func (t *tracker) baseline(items []item) (int, error) {
	t.cur.Baselined = true
	t.cur.Value = ""
	t.keys = map[string]struct{}{}

	for _, it := range items {
		if compareCursors(it.cursor, t.cur.Value) > 0 {
			t.cur.Value = it.cursor
		}
	}
	for _, it := range items {
		if compareCursors(it.cursor, t.cur.Value) == 0 {
			t.keys[it.key] = struct{}{}
		}
	}
	return len(items), t.persist()
}

// selectNew filters a poll's items down to the ones not yet delivered and
// returns them in cursor order.
//
// Two rules decide what is new, and the first of them wins:
//
//   - Identity. An item whose key is in the boundary set has been delivered
//     already and is never delivered again, whatever cursor it now carries.
//     Key beats cursor on purpose: a tool that restates the same item with a
//     drifting — even a *later* — timestamp is common, and "I already sent
//     this one" is the more trustworthy of the two statements.
//   - Position. Anything below the high-water mark is history, and was
//     deliberately forgotten when the mark passed it.
//
// Ordering matters as much as filtering: items come back ascending, and the
// cursor advances behind each one as it is emitted, so a `wait` that exits on
// this poll — or a `watch` killed halfway through it — resumes at the first
// item it did not deliver rather than past it.
func (t *tracker) selectNew(items []item) []item {
	out := make([]item, 0, len(items))
	for _, it := range items {
		if _, seen := t.keys[it.key]; seen {
			continue
		}
		if compareCursors(it.cursor, t.cur.Value) < 0 {
			continue
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if c := compareCursors(out[i].cursor, out[j].cursor); c != 0 {
			return c < 0
		}
		return out[i].order < out[j].order
	})
	return collapseByKey(out)
}

// collapseByKey reduces a poll's new items to one per key, keeping the last —
// which, the list being sorted ascending, is the newest — and recording how
// many it stood in for.
//
// With `--key .id` this is a no-op, ids being unique. With a content key such
// as `--key .text` it is the point: ten identical messages in one poll are one
// thing that happened, reported once, with dups_collapsed saying ten. The
// suppressed siblings need no bookkeeping of their own — they share the kept
// item's key, so the boundary set covers them from the next poll on.
func collapseByKey(items []item) []item {
	if len(items) < 2 {
		return items
	}
	last := make(map[string]int, len(items))
	count := make(map[string]int, len(items))
	for i, it := range items {
		last[it.key] = i
		count[it.key]++
	}
	out := make([]item, 0, len(last))
	for i, it := range items {
		if last[it.key] != i {
			continue
		}
		it.dups = count[it.key] - 1
		out = append(out, it)
	}
	return out
}

// annotate records one occurrence of each item's fingerprint and writes the
// resulting counts onto the items.
//
// It runs after the new-only filter and before the matchers: after, so that an
// item suppressed as already-delivered is not counted as a fresh occurrence of
// itself; before, so that a matcher can select on the count. Every item the
// matchers are offered is counted, whether they accept it or not, which is
// what keeps a count true when a filter is narrowing the stream.
func (t *tracker) annotate(items []item) []item {
	if !t.cfg.Annotate {
		return items
	}
	for i := range items {
		it := &items[i]
		it.fp = fingerprintOf(t.basis(*it))
		it.seen, it.firstSeen = t.rec.observe(it.fp, it.cursor)
		t.inject(it)
	}
	return items
}

// basis is the value a recurrence is counted by: what the fingerprint
// expression said, or the item's identity, or — when the condition names
// neither — the item's whole payload.
func (t *tracker) basis(it item) string {
	if t.cfg.Fingerprint != nil && it.hasVal {
		if s, ok, err := t.cfg.Fingerprint.String(it.val); err == nil && ok {
			return s
		}
		// A fingerprint expression that found nothing falls back to
		// identity rather than collapsing every such item into one
		// bucket.
	}
	if t.cfg.Key != nil {
		return it.key
	}
	return string(it.obs.Body)
}

// inject writes the annotation into the item's own payload, so that a matcher
// can read it with the language it already uses: `--jq 'select(.seen_count >=
// 5)'`. Only a JSON object can carry fields; anything else is annotated on the
// event alone. A payload that already had one of these field names loses it,
// which is the documented price of asking for the annotation.
func (t *tracker) inject(it *item) {
	if !it.hasVal {
		return
	}
	obj, ok := it.val.(map[string]any)
	if !ok {
		return
	}
	merged := make(map[string]any, len(obj)+3)
	for k, v := range obj {
		merged[k] = v
	}
	merged[MetaFingerprint] = it.fp
	merged[MetaSeenCount] = it.seen
	if it.firstSeen != "" {
		merged[MetaFirstSeen] = it.firstSeen
	}
	it.val = merged
	it.obs.Body = match.Encode(merged)
}

// commit records that one item has been dealt with: the cursor moves past it
// when the condition tracks what is new, and the recurrence counts are
// written. It is a no-op for a condition doing neither.
func (t *tracker) commit(it item) error {
	if t == nil {
		return nil
	}
	if !t.cfg.newOnly() {
		if !t.cfg.Annotate {
			return nil
		}
		return t.persist()
	}
	return t.advance(it)
}

// advance moves the position to include it, and persists.
//
// It is called once per item, after that item has been accounted for —
// delivered, or declined by the matchers — so the stored position never runs
// ahead of an item a consumer has not seen.
func (t *tracker) advance(it item) error {
	switch c := compareCursors(it.cursor, t.cur.Value); {
	case c > 0:
		t.cur.Value = it.cursor
		t.keys = map[string]struct{}{it.key: {}}
	case c == 0:
		t.keys[it.key] = struct{}{}
	default:
		// Already below the mark: nothing to record.
		return nil
	}
	return t.persist()
}

// reset forgets the condition's position entirely: the baseline, the boundary
// keys and the recurrence counts. The next poll re-baselines, exactly as a
// fresh run id would. It is deliberately destructive, which is why the CLI
// demands explicit confirmation before a poke can reach it.
func (t *tracker) reset() error {
	t.cur = state.Cursor{}
	t.keys = map[string]struct{}{}
	t.warned = false
	if t.rec != nil {
		t.rec = newRecurrence(t.cfg.FingerprintCap, nil)
	}
	return t.persist()
}

// persist writes the position to the state store, when there is one. A run
// without --run-id keeps it in memory for the life of the process, which is
// enough for a watch that is never restarted and is documented as the limit it
// is.
func (t *tracker) persist() error {
	t.cur.Keys = sortedKeys(t.keys)
	if t.rec != nil {
		t.cur.Fingerprints = t.rec.snapshot()
	}
	if t.st == nil {
		return nil
	}
	if err := t.st.SetCursor(t.name, t.cur); err != nil {
		return fmt.Errorf("checkpoint cursor: %w", err)
	}
	return nil
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// contentKey is an item's identity when the condition names no key
// expression: a digest of the item's own bytes, so that two polls producing
// identical content produce identical keys.
func contentKey(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// compareCursors orders two cursor values.
//
// The rules live in [match.CompareCursors], beside the programs that extract a
// cursor in the first place, so that this live filter and `monitaurus match
// --cursor-from` — which simulates it offline — cannot drift apart. This stays
// as a name because it is used on nearly every line of this file.
func compareCursors(a, b string) int { return match.CompareCursors(a, b) }
