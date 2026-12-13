package main

import (
	"fmt"
	"sort"

	"github.com/peter-trerotola/monitaurus/internal/config"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// emitNew is the --emit value that asks for only the items a run has not
// delivered before. It is spelled out here rather than imported from the engine
// because `match` starts no engine; [config.EmitModes] remains the authority on
// what the flag may say.
const emitNew = "new"

// matchStream is the item-streaming half of a `match` invocation: the same
// --items/--key/--cursor/--emit description a condition carries, compiled, plus
// the stored high-water mark --cursor-from asks us to pretend we resumed from.
//
// It exists because a filter that is only ever proved against a whole payload
// is not proved at all once the run splits that payload: the matchers then see
// one item at a time, and an expression written for the page — `.documents[0].id`
// — matches the page and nothing else. Compiling the same four expressions here
// means the sample is cut up exactly the way the run will cut it.
type matchStream struct {
	items  *match.Program
	key    *match.Program
	cursor *match.Program
	// newOnly records --emit new. It changes what is reported, not what
	// matches: ordering becomes cursor order, and each item is labelled new
	// or already-delivered.
	newOnly bool
	// from is the --cursor-from value, and fromSet distinguishes "resume at
	// the empty mark" from "no resumed run was described" — the first is a
	// position every item is beyond, the second means there is no position
	// at all and the stateless note has to be said.
	from    string
	fromSet bool
}

// active reports whether this invocation describes a stream. An invocation that
// does not is handled by the single-verdict path that every release before this
// one had, byte for byte.
func (s matchStream) active() bool {
	return s.items != nil || s.key != nil || s.cursor != nil || s.newOnly
}

// compileStream compiles the stream description a condition carries, having
// already validated the parts a sample cannot supply.
//
// The expressions are compiled through [match.CompileProgram], the same call
// the engine makes, so an expression this command accepts is one the run will
// accept and an expression it rejects is rejected with the same words.
func compileStream(c config.Condition, mo *matchOpts) (matchStream, error) {
	s := matchStream{from: mo.cursorFrom, fromSet: mo.cursorFrom != ""}

	switch c.Emit {
	case "", "all":
	case emitNew:
		s.newOnly = true
	default:
		return matchStream{}, fmt.Errorf("--emit %q: want one of %v", c.Emit, config.EmitModes)
	}
	if s.fromSet {
		// --cursor-from is a simulation of stored state, and stored state
		// is only consulted by a new-only filter ordered by a cursor.
		// Without either, the value would be accepted and then ignored,
		// which is the failure mode this command exists to prevent.
		if !s.newOnly {
			return matchStream{}, fmt.Errorf("--cursor-from simulates a resumed --emit new run; add --emit new, or drop --cursor-from")
		}
		if c.Cursor == "" {
			return matchStream{}, fmt.Errorf("--cursor-from compares items against a high-water mark, so it needs --cursor <expr> to say where an item's mark is read from")
		}
	}

	for _, p := range []struct {
		what string
		expr string
		dst  **match.Program
	}{
		{"items", c.Items, &s.items},
		{"key", c.Key, &s.key},
		{"cursor", c.Cursor, &s.cursor},
	} {
		if p.expr == "" {
			continue
		}
		prog, err := match.CompileProgram(p.what, p.expr)
		if err != nil {
			return matchStream{}, err
		}
		*p.dst = prog
	}
	return s, nil
}

// sampleItem is one unit of a split sample, together with everything the
// verdict for it reports. It is the command-side shadow of the engine's item:
// the same four facts — body, identity, position, how many siblings it stood in
// for — carried by a struct that answers about a sample instead of a poll.
type sampleItem struct {
	// index is the item's position in the sample as it was written, which is
	// what the verdict reports so a caller can point at the offending entry
	// in the file they are holding.
	index int
	// obs is the observation the matchers see: the sample's observation with
	// this item's body in place of the whole payload's.
	obs source.Observation
	// key is what --key said this item's identity is, empty when no --key
	// was given. The engine falls back to a digest of the item's content
	// there; a verdict reports nothing instead, because a sha256 in every
	// line would be noise and nothing in a single sample is deduped by it.
	key string
	// cursor is the item's position, and hasCursor distinguishes "no value"
	// from "the empty string" so a --cursor that found nothing can be said
	// out loud rather than silently ordering every item identically.
	cursor    string
	hasCursor bool
	// dups is how many same-key siblings this item stood in for, mirroring
	// the engine's dups_collapsed.
	dups int
	// delivered records that a resumed run would already have sent this
	// item, so it is reported and then excluded from the verdict.
	delivered bool
}

// splitSample cuts the sample into the items the matchers will see.
//
// A sample that is not JSON is refused rather than matched whole: an
// invocation that named --items asked for a page and was handed something that
// is not one, and proving a filter against the wrong shape is worse than being
// told the sample is wrong. This is stricter than --prove, which tries both
// shapes because it is guarding a run rather than answering a question.
func splitSample(s matchStream, obs source.Observation) ([]sampleItem, error) {
	decoded, err := match.Decode(obs.Body)
	if err != nil {
		return nil, fmt.Errorf("the sample cannot be split into items: %w", err)
	}
	values := []any{decoded}
	if s.items != nil {
		out, iErr := s.items.Outputs(decoded)
		if iErr != nil {
			return nil, iErr
		}
		values = out
	}

	items := make([]sampleItem, 0, len(values))
	for i, v := range values {
		it := sampleItem{index: i, obs: obs}
		if s.items != nil {
			// Only a split sample replaces the body; an invocation that
			// merely names a key or a cursor still matches against
			// exactly the bytes the caller captured.
			it.obs.Body = match.Encode(v)
		}
		if s.key != nil {
			k, ok, kErr := s.key.String(v)
			if kErr != nil {
				return nil, kErr
			}
			if !ok {
				return nil, fmt.Errorf("key %q produced no value for item %d; every item needs an identity",
					s.key.Expr(), i)
			}
			it.key = k
		}
		if s.cursor != nil {
			c, ok, cErr := s.cursor.String(v)
			if cErr != nil {
				return nil, cErr
			}
			it.cursor, it.hasCursor = c, ok
		}
		items = append(items, it)
	}
	return items, nil
}

// arrange puts the items in the order they would be reported and marks the ones
// a resumed run would already have sent.
//
// Only --emit new reorders: the live new-only filter hands items over in cursor
// order so that a run killed halfway through a poll resumes at the first item it
// did not deliver, and a rehearsal that reported them in payload order would
// disagree with it. With --emit all the sample's own order is kept, because that
// is the order the run will match them in.
func (s matchStream) arrange(items []sampleItem) []sampleItem {
	if s.newOnly {
		sort.SliceStable(items, func(i, j int) bool {
			if c := match.CompareCursors(items[i].cursor, items[j].cursor); c != 0 {
				return c < 0
			}
			return items[i].index < items[j].index
		})
	}
	if s.key != nil {
		items = collapseSampleKeys(items)
	}
	if s.newOnly && s.fromSet {
		for i := range items {
			// At the mark counts as delivered: the stored mark names the
			// newest item the run has already sent. A live run tells
			// same-cursor siblings apart by the keys it recorded
			// alongside the mark, which a sample held offline cannot
			// know, so --cursor-from reports the whole tie as history.
			items[i].delivered = match.CompareCursors(items[i].cursor, s.from) <= 0
		}
	}
	return items
}

// collapseSampleKeys reduces the sample to one item per key, keeping the last
// and recording how many it stood in for.
//
// This is what a --key can be shown to do inside a single sample, and it is
// worth showing: with `--key '.id + "@" + .update_time'` it is a no-op and the
// counts prove the key is discriminating, while with a content-shaped key such
// as `--key .text` ten identical entries collapse into one item reporting
// dups_collapsed ten — exactly the engine's meaning for that field. What a key
// cannot do here is suppress an item seen on an *earlier* poll; that needs
// delivery state, which is what --cursor-from simulates.
func collapseSampleKeys(items []sampleItem) []sampleItem {
	if len(items) < 2 {
		return items
	}
	last := make(map[string]int, len(items))
	count := make(map[string]int, len(items))
	for i, it := range items {
		last[it.key] = i
		count[it.key]++
	}
	out := make([]sampleItem, 0, len(last))
	for i, it := range items {
		if last[it.key] != i {
			continue
		}
		it.dups = count[it.key] - 1
		out = append(out, it)
	}
	return out
}

// statelessEmitNewNote is said whenever --emit new is used without a simulated
// mark.
//
// Accepting the flag and quietly calling every item new would be a lie worth
// the whole feature's credibility: a first live poll reports *nothing*, so a
// caller who proved "three new items" here and armed the run would watch it sit
// silent and conclude the filter was broken. Refusing the flag would be no
// better, since --emit new is exactly what people want to rehearse. So the
// verdicts are produced, the exit code stays matcher truth, and the difference
// between this answer and a live one is stated where it cannot be missed.
const statelessEmitNewNote = `monitaurus: match --emit new: NOTE: every item below is reported "new".
       ` + "`match`" + ` holds no delivery state, so there is no stored cursor for an
       item to be behind. A live run does something different with this very
       sample: its first poll BASELINES the sample and emits nothing at all,
       and only items that appear after it are reported.
       To prove a resumed new-only filter, say where it resumed from:
         monitaurus match --items … --cursor … --emit new --cursor-from <mark>
       Items at or behind <mark> are then reported already-delivered, and
       items beyond it new — which is what the next live poll would emit.`

// itemVerdicts evaluates the matchers once per item and returns one verdict per
// item, plus whether the invocation matched.
//
// "Matched" means at least one item that a run would actually deliver was
// accepted. An item marked already-delivered is evaluated and reported, so the
// caller can see the matchers' opinion of it, but it cannot carry the verdict:
// a resumed run never offers it to a consumer, and an exit code that said
// otherwise would promise a match that will not arrive.
func itemVerdicts(matchers []match.Matcher, s matchStream, items []sampleItem) ([]verdictLine, bool) {
	lines := make([]verdictLine, 0, len(items))
	var matched bool
	for _, it := range items {
		line, ok := evaluateSample(matchers, it.obs)
		idx := it.index
		line.Item = &idx
		line.Key = it.key
		line.Cursor = it.cursor
		line.Dups = it.dups
		if s.cursor != nil && !it.hasCursor {
			// A cursor expression that found nothing orders the item
			// below everything that did, so a misspelled --cursor would
			// otherwise read as "all history" and prove the opposite of
			// what the caller asked.
			line.Note = fmt.Sprintf("cursor %q produced no value for this item", s.cursor.Expr())
		}
		if s.newOnly {
			line.State = "new"
			if it.delivered {
				line.State = "already-delivered"
			}
		}
		lines = append(lines, line)
		if ok && !it.delivered {
			matched = true
		}
	}
	return lines, matched
}
