package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hookCLI runs the real binary with stdin fed from input and an explicit
// XDG_STATE_HOME, so the wait registry lands where the test can see it. The
// hook contract is about a process reading stdin and answering on stdout, so
// it is worth exercising through the binary rather than the command tree.
func hookCLI(t *testing.T, stateHome, input string, args ...string) result {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+stateHome, "MONTITAUR_HOOK_SESSION=")
	cmd.Stdin = strings.NewReader(input)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", cmd.Args, err)
	}
	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	return res
}

// TestHookContract walks the whole hook lifecycle through the real binary: an
// agent registers a wait, the Stop hook refuses to let the turn end, the
// agent acknowledges, and the Stop hook lets go.
func TestHookContract(t *testing.T) {
	home := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const stopReq = `{"hook_event_name":"Stop","session_id":"contract","transcript_path":"/t.jsonl","stop_hook_active":false}`

	// Nothing registered: the stop is allowed, silently.
	res := hookCLI(t, home, stopReq, "hook", "stop")
	assertAllow(t, res)

	// Register a wait, which must land under XDG_STATE_HOME.
	res = hookCLI(t, home, "", "hook", "register", "--run-id", "run-ci", "--note", "ci on main", "--deadline", "30m")
	if res.code != 0 {
		t.Fatalf("register exited %d\nstderr: %s", res.code, res.stderr)
	}
	regPath := filepath.Join(home, "montitaur", "hooks", "default.json")
	if _, err := os.Stat(regPath); err != nil {
		t.Fatalf("registry not at %s: %v", regPath, err)
	}

	// The Stop hook now blocks, naming the run.
	res = hookCLI(t, home, stopReq, "hook", "stop")
	if res.code != 0 {
		t.Fatalf("a blocking stop must still exit 0, got %d\nstderr: %s", res.code, res.stderr)
	}
	if res.stderr != "" {
		t.Errorf("stderr = %q, want nothing", res.stderr)
	}
	var stop struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &stop); err != nil {
		t.Fatalf("stdout %q is not a hook response: %v", res.stdout, err)
	}
	if stop.Decision != "block" {
		t.Errorf("decision = %q, want block", stop.Decision)
	}
	for _, want := range []string{"run-ci", "ci on main"} {
		if !strings.Contains(stop.Reason, want) {
			t.Errorf("reason %q does not contain %q", stop.Reason, want)
		}
	}

	// A second Stop with stop_hook_active set must never block again.
	res = hookCLI(t, home, strings.Replace(stopReq, `"stop_hook_active":false`, `"stop_hook_active":true`, 1), "hook", "stop")
	assertAllow(t, res)

	// list reports the outstanding wait as JSON.
	res = hookCLI(t, home, "", "hook", "list")
	if res.code != 0 {
		t.Fatalf("list exited %d\nstderr: %s", res.code, res.stderr)
	}
	if !strings.Contains(res.stdout, `"run_id": "run-ci"`) {
		t.Errorf("list output does not name the wait:\n%s", res.stdout)
	}

	// Acknowledge it, and the stop is allowed again.
	res = hookCLI(t, home, "", "hook", "ack", "--run-id", "run-ci")
	if res.code != 0 {
		t.Fatalf("ack exited %d\nstderr: %s", res.code, res.stderr)
	}
	res = hookCLI(t, home, stopReq, "hook", "stop")
	assertAllow(t, res)
}

func TestHookPreToolUseContract(t *testing.T) {
	home := t.TempDir()
	tests := []struct {
		name     string
		command  string
		wantDeny bool
	}{
		{"a while-sleep-curl loop", "while true; do sleep 5; curl x; done", true},
		{"an until-sleep loop", "until gh pr checks; do sleep 10; done", true},
		{"a bare sleep", "sleep 5", false},
		{"a test run", "go test ./...", false},
		{"montitaur itself", "montitaur wait exec --cmd 'gh pr checks' --regex pass", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := json.Marshal(map[string]any{
				"hook_event_name": "PreToolUse",
				"session_id":      "contract",
				"tool_name":       "Bash",
				"tool_input":      map[string]string{"command": tc.command},
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			res := hookCLI(t, home, string(req), "hook", "pretooluse")
			if res.code != 0 {
				t.Fatalf("exit code = %d, want 0\nstderr: %s", res.code, res.stderr)
			}
			if res.stderr != "" {
				t.Errorf("stderr = %q, want nothing", res.stderr)
			}
			if !tc.wantDeny {
				if strings.TrimSpace(res.stdout) != "" {
					t.Fatalf("allowing must print nothing, got %q", res.stdout)
				}
				return
			}
			var out struct {
				HookSpecificOutput struct {
					HookEventName            string `json:"hookEventName"`
					PermissionDecision       string `json:"permissionDecision"`
					PermissionDecisionReason string `json:"permissionDecisionReason"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
				t.Fatalf("stdout %q is not a hook response: %v", res.stdout, err)
			}
			h := out.HookSpecificOutput
			if h.HookEventName != "PreToolUse" || h.PermissionDecision != "deny" {
				t.Errorf("response = %s, want a PreToolUse deny", res.stdout)
			}
			if !strings.Contains(h.PermissionDecisionReason, "montitaur wait") {
				t.Errorf("reason %q does not point at montitaur wait", h.PermissionDecisionReason)
			}
		})
	}
}

// TestHookFailsOpenOnGarbage is the property that matters most: whatever a
// runtime sends, a hook exits 0 and says nothing it did not mean to say.
func TestHookFailsOpenOnGarbage(t *testing.T) {
	home := t.TempDir()
	inputs := []string{
		"",
		"\n",
		"not json",
		`{"hook_event_name":`,
		`[]`,
		`null`,
		`{"hook_event_name":"Stop","session_id":"../../escape","stop_hook_active":false}`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":42}`,
	}
	for _, sub := range []string{"stop", "pretooluse"} {
		for _, in := range inputs {
			res := hookCLI(t, home, in, "hook", sub)
			if res.code != 0 {
				t.Errorf("hook %s with input %q exited %d, want 0\nstderr: %s", sub, in, res.code, res.stderr)
			}
			if strings.TrimSpace(res.stdout) != "" {
				t.Errorf("hook %s with input %q printed %q, want nothing", sub, in, res.stdout)
			}
			if res.stderr != "" {
				t.Errorf("hook %s with input %q wrote %q to stderr, want nothing", sub, in, res.stderr)
			}
		}
	}
}

func assertAllow(t *testing.T, res result) {
	t.Helper()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr: %s", res.code, res.stderr)
	}
	if strings.TrimSpace(res.stdout) != "" {
		t.Fatalf("allowing must print nothing, got %q", res.stdout)
	}
	if res.stderr != "" {
		t.Errorf("stderr = %q, want nothing", res.stderr)
	}
}
