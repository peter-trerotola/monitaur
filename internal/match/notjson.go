package match

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode"
)

// NotJSON reports a body that a JSON-shaped matcher could not decode, and so
// could not reach any decision about.
//
// It is a type rather than a formatted string because the engine needs to act
// on it, not merely print it: the single most expensive failure in the field
// was a `--jq` matcher pointed at a command that printed a raw string, which
// produced one decode error per tick and then a timeout. A timeout looks
// exactly like "the event never happened", so the monitor was silent rather
// than healthy for as long as it ran. Carrying the first offending byte and
// its offset lets that diagnosis be stated once, precisely, instead of being
// inferred from a wall of repeated errors.
type NotJSON struct {
	// What names the thing that wanted JSON, as it should read at the
	// start of a sentence: "jq matcher", "--items expression".
	What string
	// Body is the undecodable body, retained so the diagnostic can quote
	// its first byte. It is not printed in full: a body is third-party
	// data and may be large.
	Body []byte
	// Err is the underlying decode failure, kept for callers that want the
	// encoding/json detail.
	Err error
}

// Error implements error. It leads with the first offending byte, because
// that is the detail that identifies the mistake: a body beginning with a
// letter or a quote is almost always a raw scalar where an object was meant.
func (e *NotJSON) Error() string {
	return fmt.Sprintf("%s: body is not JSON (%s)", e.What, e.where())
}

// Unwrap exposes the decode failure to errors.Is and errors.As.
func (e *NotJSON) Unwrap() error { return e.Err }

// Empty reports a body with no bytes at all, which is a different mistake
// from a body with the wrong shape: a command that printed nothing, rather
// than one that printed the wrong thing.
func (e *NotJSON) Empty() bool { return len(e.Body) == 0 }

// where describes the first byte and its offset, or says the body was empty.
// The offset is always zero today — encoding/json rejects a raw scalar at its
// first byte — but it is reported rather than assumed so that a body which
// starts out well and goes wrong later is described truthfully.
func (e *NotJSON) where() string {
	if e.Empty() {
		return "the body is empty"
	}
	off := 0
	var se *json.SyntaxError
	if errors.As(e.Err, &se) && se.Offset > 0 {
		off = int(se.Offset) - 1
	}
	if off >= len(e.Body) {
		off = len(e.Body) - 1
	}
	return fmt.Sprintf("first byte %s at offset %d", quoteByte(e.Body[off]), off)
}

// quoteByte renders a byte the way a person reads it: as a quoted character
// when it is printable, and as an escape when it is not, so that a leading
// newline or a UTF-8 BOM is visible rather than invisible.
func quoteByte(b byte) string {
	if r := rune(b); b < 0x80 && unicode.IsPrint(r) {
		return "'" + string(r) + "'"
	}
	return strconv.QuoteRune(rune(b))
}

// RequiresJSON reports that a matcher can only ever decide about a JSON body.
//
// The engine asks this to tell two situations apart. When every matcher on a
// condition requires JSON and the source keeps producing something else, the
// condition can never match and waiting for it is waiting for nothing, which
// is worth failing over. When only some matchers do, the others may still
// decide, and an undecodable body is a non-decision the run can carry on past.
type RequiresJSON interface {
	// RequiresJSON reports whether a non-JSON body makes this matcher
	// permanently unable to decide.
	RequiresJSON() bool
}

// RequiresJSON implements [RequiresJSON]: a jq program is evaluated against a
// decoded body and has nothing to evaluate without one.
func (m *JQMatcher) RequiresJSON() bool { return true }

// RequiresJSON implements [RequiresJSON]: a JSONPath expression likewise
// addresses a decoded body.
func (m *JSONPathMatcher) RequiresJSON() bool { return true }

// AllRequireJSON reports whether every matcher in ms can only decide about a
// JSON body. An empty list reports false: no matcher is not the same claim as
// every matcher.
func AllRequireJSON(ms []Matcher) bool {
	if len(ms) == 0 {
		return false
	}
	for _, m := range ms {
		rj, ok := m.(RequiresJSON)
		if !ok || !rj.RequiresJSON() {
			return false
		}
	}
	return true
}
