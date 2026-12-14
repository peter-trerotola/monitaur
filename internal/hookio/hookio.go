// Package hookio implements the agent-hook transport: reading a hook request
// from stdin, writing a hook response to stdout, and the small amount of
// framing that sits between montitaur and an agent runtime's hook protocol.
//
// The protocol implemented here is Claude Code's. A hook receives one JSON
// object on stdin and answers with either an exit code or a JSON object on
// stdout. Two events are handled:
//
//   - Stop, which may block the agent from ending its turn while a
//     registered [WaitRecord] is still outstanding.
//   - PreToolUse, which may deny a Bash command that hand-rolls a polling
//     loop, pointing the agent at `montitaur wait` instead.
//
// Every decision in this package fails open: a request that cannot be parsed,
// a registry that cannot be read and any other internal problem all resolve
// to "allow". A hook that breaks is far worse than a hook that does nothing,
// because it breaks the user's session rather than one tool call.
package hookio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Hook event names, as the agent runtime spells them.
const (
	EventStop       = "Stop"
	EventPreToolUse = "PreToolUse"
)

// Decisions a hook may return.
const (
	// DecisionBlock keeps the agent from ending its turn.
	DecisionBlock = "block"
	// PermissionDeny refuses a tool call.
	PermissionDeny = "deny"
)

// StopInput is the Stop hook's request.
type StopInput struct {
	// HookEventName is always [EventStop] for this input.
	HookEventName string `json:"hook_event_name"`
	// SessionID identifies the agent session, and names the wait registry
	// file the Stop decision reads.
	SessionID string `json:"session_id"`
	// TranscriptPath is the session transcript's location.
	TranscriptPath string `json:"transcript_path"`
	// StopHookActive reports that the agent is already continuing because
	// of a previous Stop block. Blocking again would loop forever, so a
	// true value always allows.
	StopHookActive bool `json:"stop_hook_active"`
	// Cwd is the session's working directory, when the runtime sends it.
	Cwd string `json:"cwd,omitempty"`
}

// StopOutput is the Stop hook's answer. The zero value allows the stop: an
// empty decision is how the protocol spells "no opinion".
type StopOutput struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// Blocked reports whether this answer keeps the agent working.
func (o StopOutput) Blocked() bool { return o.Decision == DecisionBlock }

// PreToolUseInput is the PreToolUse hook's request. ToolInput is left raw
// because its shape depends on the tool; [PreToolUseInput.BashCommand]
// decodes the one shape this package cares about.
type PreToolUseInput struct {
	HookEventName string          `json:"hook_event_name"`
	SessionID     string          `json:"session_id"`
	ToolName      string          `json:"tool_name"`
	ToolInput     json.RawMessage `json:"tool_input"`
	Cwd           string          `json:"cwd,omitempty"`
}

// bashToolInput is the Bash tool's input shape.
type bashToolInput struct {
	Command string `json:"command"`
}

// BashCommand returns the command line of a Bash tool call. It reports false
// for any other tool, and for a Bash call whose input will not decode or
// carries no command — failing open rather than guessing.
func (in PreToolUseInput) BashCommand() (string, bool) {
	if in.ToolName != "Bash" || len(in.ToolInput) == 0 {
		return "", false
	}
	var bi bashToolInput
	if err := json.Unmarshal(in.ToolInput, &bi); err != nil {
		return "", false
	}
	if bi.Command == "" {
		return "", false
	}
	return bi.Command, true
}

// PreToolUseOutput is the PreToolUse hook's answer. The zero value allows the
// call; use [Deny] to build a refusal.
type PreToolUseOutput struct {
	HookSpecificOutput *PreToolUseSpecific `json:"hookSpecificOutput,omitempty"`
}

// PreToolUseSpecific is the event-scoped part of a PreToolUse answer.
type PreToolUseSpecific struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

// Deny builds a PreToolUse answer that refuses the call, explaining why.
func Deny(reason string) PreToolUseOutput {
	return PreToolUseOutput{HookSpecificOutput: &PreToolUseSpecific{
		HookEventName:            EventPreToolUse,
		PermissionDecision:       PermissionDeny,
		PermissionDecisionReason: reason,
	}}
}

// Denied reports whether this answer refuses the call.
func (o PreToolUseOutput) Denied() bool {
	return o.HookSpecificOutput != nil && o.HookSpecificOutput.PermissionDecision == PermissionDeny
}

// DecodeStop reads a Stop request from r. A decode failure is returned so the
// caller can log it, but the caller must still allow the stop.
func DecodeStop(r io.Reader) (StopInput, error) {
	var in StopInput
	if err := decode(r, &in); err != nil {
		return StopInput{}, err
	}
	return in, nil
}

// DecodePreToolUse reads a PreToolUse request from r.
func DecodePreToolUse(r io.Reader) (PreToolUseInput, error) {
	var in PreToolUseInput
	if err := decode(r, &in); err != nil {
		return PreToolUseInput{}, err
	}
	return in, nil
}

// maxRequest caps how much of stdin is read, so a runaway writer cannot make
// the hook grow without bound.
const maxRequest = 4 << 20

func decode(r io.Reader, v any) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxRequest))
	if err != nil {
		return fmt.Errorf("read hook request: %w", err)
	}
	if len(raw) == 0 {
		return errors.New("hook request is empty")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("parse hook request: %w", err)
	}
	return nil
}

// Decide answers a Stop request against the session's registered waits.
//
// The stop is blocked when some wait is unacknowledged and its deadline has
// not passed, and the agent is not already being kept alive by an earlier
// block. Everything else allows: no waits, every wait acknowledged, every
// deadline expired, or stop_hook_active already set.
func Decide(stop StopInput, waits []WaitRecord) StopOutput {
	return DecideAt(stop, waits, time.Now().UTC())
}

// DecideAt is [Decide] with the current time supplied, for tests and for a
// caller that already has a clock.
func DecideAt(stop StopInput, waits []WaitRecord, now time.Time) StopOutput {
	// Never block twice. The runtime sets this after it has already made
	// the agent continue once because of a Stop hook, and a second block
	// is how a hook turns into an infinite loop.
	if stop.StopHookActive {
		return StopOutput{}
	}

	var pending []WaitRecord
	for _, w := range waits {
		if w.Outstanding(now) {
			pending = append(pending, w)
		}
	}
	if len(pending) == 0 {
		return StopOutput{}
	}
	return StopOutput{Decision: DecisionBlock, Reason: blockReason(pending, now)}
}

// blockReason explains the block in a way that tells the agent what to do
// next: which run it is waiting on, and how to collect the answer.
func blockReason(pending []WaitRecord, now time.Time) string {
	msg := fmt.Sprintf("montitaur: %s still outstanding — do not end the turn yet.\n", plural(len(pending), "wait", "waits"))
	for _, w := range pending {
		msg += "  - run-id " + w.RunID
		if w.Note != "" {
			msg += ": " + w.Note
		}
		if !w.Deadline.IsZero() {
			msg += fmt.Sprintf(" (deadline in %s)", round(w.Deadline.Sub(now)))
		}
		msg += "\n"
	}
	msg += "Collect the result of the background `montitaur wait` run, then record it with\n" +
		"`montitaur hook ack --run-id " + pending[0].RunID + "` before stopping."
	return msg
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one + " is"
	}
	return fmt.Sprintf("%d %s are", n, many)
}

// round trims a duration to whole seconds, so a reason reads like "4m30s"
// rather than carrying nanoseconds.
func round(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d.Round(time.Second)
}
