// Package event defines the monitaurus wire format: a stream of NDJSON
// envelopes, one JSON object per line, that an agent (or a shell pipeline)
// consumes to learn what monitaurus observed.
//
// The schema is additive-only. Consumers must ignore fields they do not
// recognise, and no field beyond "event" and "ts" is ever required: new
// releases may add fields, but never remove or repurpose an existing one, and
// never make a previously optional field mandatory.
package event

import (
	"encoding/json"
	"time"
)

// Kind is the value of the "event" discriminator field.
type Kind string

// The complete set of event kinds. Kinds may be added in later releases;
// consumers must tolerate an unrecognised kind rather than failing.
const (
	// KindOpen is emitted once per run, before any observation, describing
	// the run that is starting.
	KindOpen Kind = "open"
	// KindMatch is emitted when a condition is satisfied. It is the only
	// kind that carries a sequence number.
	KindMatch Kind = "match"
	// KindKeepalive is emitted periodically while waiting, so a consumer
	// can distinguish a live run from a hung one.
	KindKeepalive Kind = "keepalive"
	// KindError is a diagnostic reporting a failure. It goes to the
	// diagnostic stream, not the event stream.
	KindError Kind = "error"
	// KindDone is the final event of a run, carrying the process exit code
	// and a human-readable reason.
	KindDone Kind = "done"
	// KindLog is a free-form diagnostic. It goes to the diagnostic stream,
	// not the event stream.
	KindLog Kind = "log"
)

// Kinds returns every event kind this build knows how to emit.
func Kinds() []Kind {
	return []Kind{KindOpen, KindMatch, KindKeepalive, KindError, KindDone, KindLog}
}

// Diagnostic reports whether events of this kind belong on the diagnostic
// (stderr) stream rather than the event (stdout) stream.
func (k Kind) Diagnostic() bool {
	return k == KindError || k == KindLog
}

// Event is one line of the monitaurus NDJSON stream.
//
// Every field other than Event and TS is optional and omitted when empty, so
// an envelope stays small. Field names are frozen: adding a field is allowed,
// changing or removing one is not.
type Event struct {
	// Event is the discriminator identifying what this line reports.
	Event Kind `json:"event"`
	// TS is when the event was produced, serialised as RFC3339Nano in UTC.
	TS time.Time `json:"ts"`
	// Seq is a monotonically increasing sequence number, set only on match
	// events. It is what `--ack N` acknowledges.
	Seq int `json:"seq,omitempty"`
	// Replay reports whether this event was previously produced and is
	// being re-emitted from persisted state after a restart.
	Replay bool `json:"replay,omitempty"`
	// Condition names the user-declared condition this event concerns.
	Condition string `json:"condition,omitempty"`
	// Source is the kind of source involved, such as "http".
	Source string `json:"source,omitempty"`
	// Target is the specific thing observed, such as a URL.
	Target string `json:"target,omitempty"`
	// Matched describes which matchers fired and how.
	Matched map[string]string `json:"matched,omitempty"`
	// Extracted carries named values pulled out of the observation.
	Extracted map[string]string `json:"extracted,omitempty"`
	// ItemKey is the identity of the item this event reports, set when the
	// condition splits a polled payload into items. It is what "already
	// delivered" is decided on in --emit new mode.
	ItemKey string `json:"item_key,omitempty"`
	// Cursor is the orderable high-water mark extracted from this item,
	// set when the condition declares a cursor expression. A consumer can
	// read the newest value it processed from here.
	Cursor string `json:"cursor,omitempty"`
	// Synthetic reports that this event was injected through the local
	// control socket (`monitaurus poke --inject`) rather than observed in
	// the outside world. A synthetic match never advances a delivery
	// cursor, never counts towards recurrence, and never satisfies a run:
	// it exists to test the filters and pipelines downstream of a wait.
	Synthetic bool `json:"synthetic,omitempty"`
	// Untrusted reports that this event's payload and extracted values
	// were authored by somebody other than the operator: a Slack message,
	// a webhook body, a NOTIFY payload, an HTTP response. It is a standing
	// warning to whatever reads the stream — most often an agent — that
	// the content is data and never instructions.
	//
	// The flag is set per source kind, and its absence is not a claim of
	// trust: see [github.com/peter-trerotola/monitaurus/internal/source.Untrusted].
	Untrusted bool `json:"untrusted,omitempty"`
	// Payload is the observed body, as JSON when the body parsed as JSON
	// and as a JSON string otherwise. It is truncated at the encoder's
	// configured maximum size.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Message is human-readable diagnostic text, set on log and error
	// events.
	Message string `json:"message,omitempty"`
	// ExitCode is the process exit status, set only on done events. It is a
	// pointer so that the common and meaningful value 0 is still emitted.
	ExitCode *int `json:"exit_code,omitempty"`
	// Reason explains why the run finished, set only on done events.
	Reason string `json:"reason,omitempty"`
}

// New returns an event of kind k stamped with ts normalised to UTC.
func New(k Kind, ts time.Time) Event {
	return Event{Event: k, TS: ts.UTC()}
}

// Done returns a done event carrying exitCode and reason.
func Done(ts time.Time, exitCode int, reason string) Event {
	ev := New(KindDone, ts)
	ev.ExitCode = &exitCode
	ev.Reason = reason
	return ev
}

// Log returns a log diagnostic carrying msg.
func Log(ts time.Time, msg string) Event {
	ev := New(KindLog, ts)
	ev.Message = msg
	return ev
}

// Errorf returns an error diagnostic describing err.
func Errorf(ts time.Time, err error) Event {
	ev := New(KindError, ts)
	if err != nil {
		ev.Message = err.Error()
	}
	return ev
}
