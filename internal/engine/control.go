package engine

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// ControlRequest is one supervision command delivered to a running engine,
// bridged from the run's local control socket by the caller. The engine never
// opens a socket itself and never reads control from anywhere else —
// certainly not from a payload: observations are data, and this channel is
// the only instruction path into a run.
type ControlRequest struct {
	// Op is the action: "check", "stop", "reset", "inject" or "status".
	Op string
	// Condition optionally names the condition an inject targets. Empty
	// means the first condition.
	Condition string
	// Payload carries the synthetic body for an inject.
	Payload []byte
	// Reply receives exactly one answer. It must be buffered (capacity 1):
	// the engine sends without blocking and moves on.
	Reply chan<- ControlReply
}

// ControlReply is the engine's answer to one control request.
type ControlReply struct {
	// OK reports whether the action was carried out.
	OK bool
	// Message explains the outcome in one line.
	Message string
	// Data carries op-specific structured results.
	Data map[string]any
}

// reply answers a control request without ever blocking the run loop.
func (req ControlRequest) reply(r ControlReply) {
	if req.Reply == nil {
		return
	}
	select {
	case req.Reply <- r:
	default:
	}
}

// handleControl carries out one control request. The boolean reports that the
// run should stop (gracefully, state kept).
func (r *runner) handleControl(req ControlRequest) bool {
	switch req.Op {
	case "check":
		polled := 0
		for _, c := range r.opts.Conditions {
			if p, ok := c.Source.(source.Poker); ok {
				p.PollNow()
				polled++
			}
		}
		if polled == 0 {
			req.reply(ControlReply{OK: false, Message: "no condition polls; a streaming or push source has nothing to check early"})
			return false
		}
		r.emitDiag(event.Log(r.clk.Now(), fmt.Sprintf("poke: immediate poll triggered on %d condition(s)", polled)))
		req.reply(ControlReply{OK: true,
			Message: fmt.Sprintf("immediate poll triggered on %d condition(s)", polled),
			Data:    map[string]any{"polled": polled}})
		return false

	case "stop":
		req.reply(ControlReply{OK: true, Message: "stopping; state kept, resumable (exit 75)"})
		return true

	case "reset":
		n := 0
		for _, tr := range r.trackers {
			if tr == nil {
				continue
			}
			if err := tr.reset(); err != nil {
				req.reply(ControlReply{OK: false, Message: fmt.Sprintf("reset cursor: %v", err)})
				return false
			}
			n++
		}
		r.emitDiag(event.Log(r.clk.Now(), fmt.Sprintf("poke: cursor reset on %d condition(s); the next poll re-baselines", n)))
		req.reply(ControlReply{OK: true,
			Message: fmt.Sprintf("cursor reset on %d condition(s); the next poll re-baselines", n),
			Data:    map[string]any{"reset": n}})
		return false

	case "inject":
		r.handleInject(req)
		return false

	case "status":
		req.reply(ControlReply{OK: true, Data: r.statusSnapshot()})
		return false

	default:
		req.reply(ControlReply{OK: false, Message: fmt.Sprintf("unknown control op %q", req.Op)})
		return false
	}
}

// handleInject evaluates a synthetic payload against one condition's matchers
// and, when they accept it, emits a match event marked synthetic.
//
// A synthetic event deliberately touches none of the run's bookkeeping: no
// checkpoint, no sequence number, no dedupe record, no cursor advancement, no
// recurrence count, and it never satisfies the run. It exists so the filters
// and pipelines downstream of a wait can be tested against a payload of the
// operator's choosing without perturbing what the wait will later report.
func (r *runner) handleInject(req ControlRequest) {
	if len(req.Payload) == 0 || !json.Valid(req.Payload) {
		req.reply(ControlReply{OK: false, Message: "inject needs a JSON payload"})
		return
	}
	idx := 0
	if req.Condition != "" {
		idx = -1
		for i, c := range r.opts.Conditions {
			if c.displayName() == req.Condition {
				idx = i
				break
			}
		}
		if idx < 0 {
			req.reply(ControlReply{OK: false, Message: fmt.Sprintf("no condition named %q in this run", req.Condition)})
			return
		}
	}
	cond := r.opts.Conditions[idx]
	name := cond.displayName()

	obs := source.Observation{
		Source: "poke",
		Target: name,
		At:     r.clk.Now(),
		Body:   append([]byte(nil), req.Payload...),
	}

	extracted := map[string]string{}
	for _, m := range cond.Matchers {
		v, err := m.Match(obs)
		if err != nil {
			req.reply(ControlReply{OK: false, Message: fmt.Sprintf("matcher: %v", err), Data: map[string]any{"matched": false}})
			return
		}
		if !v.Matched {
			req.reply(ControlReply{OK: true,
				Message: fmt.Sprintf("the synthetic payload did not match condition %q; nothing was emitted", name),
				Data:    map[string]any{"matched": false}})
			return
		}
		if r.payloadMode() == PayloadNone {
			continue
		}
		for k, val := range v.Extracted {
			extracted[k] = val
		}
	}

	ev := event.New(event.KindMatch, r.clk.Now())
	ev.Condition = name
	ev.Source = obs.Source
	ev.Target = obs.Target
	ev.Matched = map[string]string{name: "true"}
	ev.Synthetic = true
	if len(extracted) > 0 {
		ev.Extracted = extracted
	}
	if r.payloadMode() == PayloadFull {
		ev.Payload = event.EncodePayload(obs.Body)
	}
	if err := r.emit(ev); err != nil {
		req.reply(ControlReply{OK: false, Message: fmt.Sprintf("emit synthetic event: %v", err), Data: map[string]any{"matched": true}})
		return
	}
	req.reply(ControlReply{OK: true,
		Message: fmt.Sprintf("synthetic match emitted on condition %q (cursor and counts untouched)", name),
		Data:    map[string]any{"matched": true}})
}

// statusSnapshot describes the run for `monitaurus ps`. Everything here is
// additive: a consumer must tolerate keys it does not recognise.
func (r *runner) statusSnapshot() map[string]any {
	out := map[string]any{
		"state":      "waiting",
		"mode":       string(r.mode),
		"conditions": r.conditionList(),
		"matches":    r.matches,
		"started_at": r.startedAt.UTC().Format(time.RFC3339Nano),
	}
	if !r.lastWrite.IsZero() {
		out["last_event"] = r.lastWrite.UTC().Format(time.RFC3339Nano)
	}
	if !r.deadline.IsZero() {
		out["deadline"] = r.deadline.UTC().Format(time.RFC3339Nano)
	}
	return out
}
