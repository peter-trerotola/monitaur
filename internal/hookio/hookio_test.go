package hookio_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/hookio"
)

// now is a fixed instant, so a deadline in a table is unambiguous.
var now = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func wait(runID string, acked bool, deadline time.Time) hookio.WaitRecord {
	return hookio.WaitRecord{
		RunID:     runID,
		Note:      "pr checks on " + runID,
		StartedAt: now.Add(-time.Minute),
		Deadline:  deadline,
		Acked:     acked,
	}
}

func TestDecideAt(t *testing.T) {
	future := now.Add(10 * time.Minute)
	past := now.Add(-10 * time.Minute)

	tests := []struct {
		name      string
		stop      hookio.StopInput
		waits     []hookio.WaitRecord
		wantBlock bool
		// wantIn are substrings the reason must carry.
		wantIn []string
	}{
		{
			name:      "unacked wait with an unexpired deadline blocks",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     []hookio.WaitRecord{wait("run-7", false, future)},
			wantBlock: true,
			wantIn:    []string{"run-7", "montitaur hook ack --run-id run-7", "10m0s"},
		},
		{
			name:      "unacked wait with no deadline blocks",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     []hookio.WaitRecord{wait("run-8", false, time.Time{})},
			wantBlock: true,
			wantIn:    []string{"run-8"},
		},
		{
			name:      "an acked wait allows",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     []hookio.WaitRecord{wait("run-7", true, future)},
			wantBlock: false,
		},
		{
			name:      "an expired deadline allows",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     []hookio.WaitRecord{wait("run-7", false, past)},
			wantBlock: false,
		},
		{
			name:      "a deadline exactly now allows",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     []hookio.WaitRecord{wait("run-7", false, now)},
			wantBlock: false,
		},
		{
			name:      "stop_hook_active never blocks twice",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1", StopHookActive: true},
			waits:     []hookio.WaitRecord{wait("run-7", false, future)},
			wantBlock: false,
		},
		{
			name:      "no waits allows",
			stop:      hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits:     nil,
			wantBlock: false,
		},
		{
			name: "one outstanding among many blocks and names only it",
			stop: hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
			waits: []hookio.WaitRecord{
				wait("run-done", true, future),
				wait("run-stale", false, past),
				wait("run-live", false, future),
			},
			wantBlock: true,
			wantIn:    []string{"run-live"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hookio.DecideAt(tc.stop, tc.waits, now)
			if got.Blocked() != tc.wantBlock {
				t.Fatalf("blocked = %v, want %v (decision %q)", got.Blocked(), tc.wantBlock, got.Decision)
			}
			if !tc.wantBlock {
				if got.Decision != "" || got.Reason != "" {
					t.Errorf("allowing must be the zero output, got %+v", got)
				}
				return
			}
			if got.Decision != hookio.DecisionBlock {
				t.Errorf("decision = %q, want %q", got.Decision, hookio.DecisionBlock)
			}
			if got.Reason == "" {
				t.Error("a block must carry a reason")
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(got.Reason, want) {
					t.Errorf("reason %q does not contain %q", got.Reason, want)
				}
			}
		})
	}
}

func TestDecideUsesTheRealClock(t *testing.T) {
	out := hookio.Decide(
		hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
		[]hookio.WaitRecord{{RunID: "run-1", Deadline: time.Now().Add(time.Hour)}},
	)
	if !out.Blocked() {
		t.Error("a wait whose deadline is an hour away must block")
	}
	out = hookio.Decide(
		hookio.StopInput{HookEventName: hookio.EventStop, SessionID: "s1"},
		[]hookio.WaitRecord{{RunID: "run-1", Deadline: time.Now().Add(-time.Hour)}},
	)
	if out.Blocked() {
		t.Error("a wait whose deadline passed an hour ago must allow")
	}
}

// TestAllowingStopEncodesToAnEmptyObject pins the wire form: the protocol
// reads a missing decision as "no opinion", so the allow case must not spell
// out a decision at all.
func TestAllowingStopEncodesToAnEmptyObject(t *testing.T) {
	raw, err := json.Marshal(hookio.StopOutput{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "{}" {
		t.Errorf("allow encodes to %s, want {}", raw)
	}
}

func TestBlockingStopEncodesDecisionAndReason(t *testing.T) {
	raw, err := json.Marshal(hookio.StopOutput{Decision: hookio.DecisionBlock, Reason: "because"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]string
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back["decision"] != "block" || back["reason"] != "because" {
		t.Errorf("encoded to %s, want decision/reason", raw)
	}
}

func TestDecodeStop(t *testing.T) {
	const input = `{"hook_event_name":"Stop","session_id":"abc","transcript_path":"/t.jsonl","stop_hook_active":true}`
	in, err := hookio.DecodeStop(strings.NewReader(input))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if in.HookEventName != hookio.EventStop || in.SessionID != "abc" ||
		in.TranscriptPath != "/t.jsonl" || !in.StopHookActive {
		t.Errorf("decoded %+v, want every field carried through", in)
	}
}

func TestDecodeRejectsMalformedInput(t *testing.T) {
	for _, in := range []string{"", "   ", "not json", `{"session_id":`, `[]`} {
		if _, err := hookio.DecodeStop(strings.NewReader(in)); err == nil {
			t.Errorf("DecodeStop(%q) = nil error, want a failure the caller turns into an allow", in)
		}
		if _, err := hookio.DecodePreToolUse(strings.NewReader(in)); err == nil {
			t.Errorf("DecodePreToolUse(%q) = nil error, want a failure", in)
		}
	}
}

func TestBashCommand(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{
			name:  "a bash call carries its command",
			input: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`,
			want:  "go test ./...",
			ok:    true,
		},
		{
			name:  "another tool has no bash command",
			input: `{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":"/x"}}`,
			ok:    false,
		},
		{
			name:  "a bash call with no command is not guarded",
			input: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{}}`,
			ok:    false,
		},
		{
			name:  "an unexpected tool_input shape fails open",
			input: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":"while true; do sleep 1; done"}`,
			ok:    false,
		},
		{
			name:  "a missing tool_input fails open",
			input: `{"hook_event_name":"PreToolUse","tool_name":"Bash"}`,
			ok:    false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, err := hookio.DecodePreToolUse(strings.NewReader(tc.input))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			got, ok := in.BashCommand()
			if ok != tc.ok || got != tc.want {
				t.Errorf("BashCommand() = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestDenyEncodesTheProtocolShape(t *testing.T) {
	raw, err := json.Marshal(hookio.Deny("use montitaur wait"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	h := back.HookSpecificOutput
	if h.HookEventName != "PreToolUse" || h.PermissionDecision != "deny" ||
		h.PermissionDecisionReason != "use montitaur wait" {
		t.Errorf("encoded to %s, want the PreToolUse deny shape", raw)
	}
	if !hookio.Deny("x").Denied() {
		t.Error("Deny must report Denied")
	}
}

func TestAllowingPreToolUseEncodesToAnEmptyObject(t *testing.T) {
	var out hookio.PreToolUseOutput
	if out.Denied() {
		t.Error("the zero output must allow")
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "{}" {
		t.Errorf("allow encodes to %s, want {}", raw)
	}
}
