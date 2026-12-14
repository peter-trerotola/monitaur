package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/montitaur/internal/hookio"
)

// runHook drives the command tree with stdin wired up, and reports stdout,
// stderr and the exit code the process would have used. A hook's contract is
// exactly these three things.
func runHook(t *testing.T, stdin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errb strings.Builder
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errb.String(), exitCodeFor(err)
}

// hookDir is a private registry directory for one test.
func hookDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "hooks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return dir
}

func TestHookStopGolden(t *testing.T) {
	future := time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339Nano)
	past := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339Nano)

	tests := []struct {
		name string
		// registry is the session file's contents, or empty for none.
		registry  string
		stdin     string
		wantBlock bool
		wantIn    []string
	}{
		{
			name:      "an unacked wait blocks and names the run",
			registry:  `{"version":1,"session_id":"sess","waits":[{"run_id":"run-42","note":"pr checks","started_at":"2026-03-01T12:00:00Z","deadline":"` + future + `","acked":false}]}`,
			stdin:     `{"hook_event_name":"Stop","session_id":"sess","transcript_path":"/t.jsonl","stop_hook_active":false}`,
			wantBlock: true,
			wantIn:    []string{"run-42", "pr checks"},
		},
		{
			name:      "an unacked wait with no deadline blocks",
			registry:  `{"version":1,"session_id":"sess","waits":[{"run_id":"run-43","started_at":"2026-03-01T12:00:00Z","acked":false}]}`,
			stdin:     `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
			wantBlock: true,
			wantIn:    []string{"run-43"},
		},
		{
			name:     "an acked wait allows",
			registry: `{"version":1,"session_id":"sess","waits":[{"run_id":"run-42","deadline":"` + future + `","acked":true}]}`,
			stdin:    `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
		},
		{
			name:     "an expired wait allows",
			registry: `{"version":1,"session_id":"sess","waits":[{"run_id":"run-42","deadline":"` + past + `","acked":false}]}`,
			stdin:    `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
		},
		{
			name:     "stop_hook_active allows even with an outstanding wait",
			registry: `{"version":1,"session_id":"sess","waits":[{"run_id":"run-42","deadline":"` + future + `","acked":false}]}`,
			stdin:    `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":true}`,
		},
		{
			name:  "no registry allows",
			stdin: `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
		},
		{
			name:     "a corrupt registry fails open",
			registry: `{this is not json`,
			stdin:    `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
		},
		{
			name:     "a future schema version fails open",
			registry: `{"version":99,"waits":[{"run_id":"run-42","acked":false}]}`,
			stdin:    `{"hook_event_name":"Stop","session_id":"sess","stop_hook_active":false}`,
		},
		{
			name:     "malformed stdin fails open",
			registry: `{"version":1,"waits":[{"run_id":"run-42","acked":false}]}`,
			stdin:    `not json at all`,
		},
		{
			name:     "empty stdin fails open",
			registry: `{"version":1,"waits":[{"run_id":"run-42","acked":false}]}`,
			stdin:    ``,
		},
		{
			name:     "a request for another event is ignored",
			registry: `{"version":1,"waits":[{"run_id":"run-42","acked":false}]}`,
			stdin:    `{"hook_event_name":"PreToolUse","session_id":"sess"}`,
		},
		{
			name:     "a request with no session id consults no registry",
			registry: `{"version":1,"waits":[{"run_id":"run-42","acked":false}]}`,
			stdin:    `{"hook_event_name":"Stop","stop_hook_active":false}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := hookDir(t)
			if tc.registry != "" {
				if err := os.WriteFile(filepath.Join(dir, "sess.json"), []byte(tc.registry), 0o600); err != nil {
					t.Fatalf("write registry: %v", err)
				}
			}
			stdout, stderr, code := runHook(t, tc.stdin, "hook", "stop", "--state-dir", dir)

			// Failing open is the whole point: a hook never exits
			// non-zero and never writes to stderr, because either
			// would surface in the user's session.
			if code != 0 {
				t.Errorf("exit code = %d, want 0\nstderr: %s", code, stderr)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want nothing", stderr)
			}
			if !tc.wantBlock {
				if strings.TrimSpace(stdout) != "" {
					t.Fatalf("allowing must print nothing, got %q", stdout)
				}
				return
			}
			var out hookio.StopOutput
			if err := json.Unmarshal([]byte(stdout), &out); err != nil {
				t.Fatalf("stdout %q is not a hook response: %v", stdout, err)
			}
			if out.Decision != "block" {
				t.Errorf("decision = %q, want block", out.Decision)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(out.Reason, want) {
					t.Errorf("reason %q does not contain %q", out.Reason, want)
				}
			}
		})
	}
}

// TestHookStopReadsTheSharedRegistry covers the path an agent actually takes:
// it registers through a shell, where no session id is available, and the
// Stop hook still has to see the wait.
func TestHookStopReadsTheSharedRegistry(t *testing.T) {
	dir := hookDir(t)
	if _, _, code := runHook(t, "", "hook", "register", "--state-dir", dir,
		"--run-id", "run-shared", "--note", "deploy", "--deadline", "30m"); code != 0 {
		t.Fatalf("register exited %d", code)
	}
	stdout, _, code := runHook(t,
		`{"hook_event_name":"Stop","session_id":"other-session","stop_hook_active":false}`,
		"hook", "stop", "--state-dir", dir)
	if code != 0 {
		t.Fatalf("stop exited %d", code)
	}
	if !strings.Contains(stdout, "run-shared") {
		t.Errorf("stop output %q does not mention the shared wait", stdout)
	}

	if _, _, code := runHook(t, "", "hook", "ack", "--state-dir", dir, "--run-id", "run-shared"); code != 0 {
		t.Fatalf("ack exited %d", code)
	}
	stdout, _, code = runHook(t,
		`{"hook_event_name":"Stop","session_id":"other-session","stop_hook_active":false}`,
		"hook", "stop", "--state-dir", dir)
	if code != 0 {
		t.Fatalf("stop exited %d", code)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("after ack, stop printed %q, want an allow", stdout)
	}
}

func TestHookPreToolUseGolden(t *testing.T) {
	tests := []struct {
		name     string
		stdin    string
		wantDeny bool
	}{
		{
			name:     "a while-sleep-curl loop is denied",
			stdin:    `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"while true; do sleep 5; curl x; done"}}`,
			wantDeny: true,
		},
		{
			name:     "an until-sleep loop is denied",
			stdin:    `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"until gh pr checks; do sleep 10; done"}}`,
			wantDeny: true,
		},
		{
			name:  "a bare sleep is allowed",
			stdin: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"sleep 5"}}`,
		},
		{
			name:  "a test run is allowed",
			stdin: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`,
		},
		{
			name:  "montitaur itself is allowed",
			stdin: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"montitaur wait http --url http://x --status 200"}}`,
		},
		{
			name:  "another tool is allowed",
			stdin: `{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":"/x"}}`,
		},
		{
			name:  "malformed stdin fails open",
			stdin: `{{{`,
		},
		{
			name:  "empty stdin fails open",
			stdin: ``,
		},
		{
			name:  "a Stop request on the wrong hook is ignored",
			stdin: `{"hook_event_name":"Stop","session_id":"sess"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runHook(t, tc.stdin, "hook", "pretooluse")
			if code != 0 {
				t.Errorf("exit code = %d, want 0\nstderr: %s", code, stderr)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want nothing", stderr)
			}
			if !tc.wantDeny {
				if strings.TrimSpace(stdout) != "" {
					t.Fatalf("allowing must print nothing, got %q", stdout)
				}
				return
			}
			var out hookio.PreToolUseOutput
			if err := json.Unmarshal([]byte(stdout), &out); err != nil {
				t.Fatalf("stdout %q is not a hook response: %v", stdout, err)
			}
			if !out.Denied() {
				t.Fatalf("response %q does not deny", stdout)
			}
			if out.HookSpecificOutput.HookEventName != "PreToolUse" {
				t.Errorf("hookEventName = %q, want PreToolUse", out.HookSpecificOutput.HookEventName)
			}
			reason := out.HookSpecificOutput.PermissionDecisionReason
			if !strings.Contains(reason, "montitaur wait") {
				t.Errorf("reason %q does not point at montitaur wait", reason)
			}
		})
	}
}

func TestHookRegisterAckListRoundTrip(t *testing.T) {
	dir := hookDir(t)

	stdout, _, code := runHook(t, "", "hook", "list", "--state-dir", dir, "--session-id", "s1")
	if code != 0 {
		t.Fatalf("list exited %d", code)
	}
	var listed struct {
		SessionID string              `json:"session_id"`
		Waits     []hookio.WaitRecord `json:"waits"`
	}
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("list output %q is not JSON: %v", stdout, err)
	}
	if listed.SessionID != "s1" || len(listed.Waits) != 0 {
		t.Errorf("empty list = %+v, want session s1 and no waits", listed)
	}

	if _, _, code := runHook(t, "", "hook", "register", "--state-dir", dir, "--session-id", "s1",
		"--run-id", "run-1", "--note", "rollout of api", "--deadline", "30m"); code != 0 {
		t.Fatalf("register exited %d", code)
	}

	stdout, _, _ = runHook(t, "", "hook", "list", "--state-dir", dir, "--session-id", "s1")
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("list output %q is not JSON: %v", stdout, err)
	}
	if len(listed.Waits) != 1 {
		t.Fatalf("listed %d waits, want 1", len(listed.Waits))
	}
	w := listed.Waits[0]
	if w.RunID != "run-1" || w.Note != "rollout of api" || w.Acked {
		t.Errorf("wait = %+v, want an unacked run-1 with its note", w)
	}
	if w.Deadline.IsZero() || w.Deadline.Before(time.Now().Add(25*time.Minute)) {
		t.Errorf("deadline = %v, want roughly 30m out", w.Deadline)
	}

	stdout, _, code = runHook(t, "", "hook", "ack", "--state-dir", dir, "--session-id", "s1", "--run-id", "run-1")
	if code != 0 {
		t.Fatalf("ack exited %d", code)
	}
	if !strings.Contains(stdout, "run-1") {
		t.Errorf("ack output = %q, want it to name the run", stdout)
	}

	stdout, _, _ = runHook(t, "", "hook", "list", "--state-dir", dir, "--session-id", "s1")
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("list output %q is not JSON: %v", stdout, err)
	}
	if len(listed.Waits) != 1 || !listed.Waits[0].Acked {
		t.Errorf("after ack: %+v, want the wait acked", listed.Waits)
	}
}

func TestHookAckOfAnUnknownRunSucceeds(t *testing.T) {
	dir := hookDir(t)
	stdout, _, code := runHook(t, "", "hook", "ack", "--state-dir", dir, "--session-id", "s1", "--run-id", "ghost")
	if code != 0 {
		t.Errorf("exit code = %d, want 0: acking an unknown run must not fail the agent's shell", code)
	}
	if !strings.Contains(stdout, "ghost") {
		t.Errorf("output = %q, want it to say the run is unknown", stdout)
	}
}

func TestHookRegisterRejectsABadDeadline(t *testing.T) {
	dir := hookDir(t)
	for _, bad := range []string{"soon", "-5m", "0"} {
		_, _, code := runHook(t, "", "hook", "register", "--state-dir", dir,
			"--session-id", "s1", "--run-id", "run-1", "--deadline", bad)
		if code != exitUsage {
			t.Errorf("--deadline %q exited %d, want %d", bad, code, exitUsage)
		}
	}
}

func TestHookRegisterRequiresARunID(t *testing.T) {
	dir := hookDir(t)
	_, _, code := runHook(t, "", "hook", "register", "--state-dir", dir, "--session-id", "s1")
	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
}

func TestHookSessionIsResolvedFromTheEnvironment(t *testing.T) {
	dir := hookDir(t)
	t.Setenv("MONTITAUR_HOOK_SESSION", "from-env")
	if _, _, code := runHook(t, "", "hook", "register", "--state-dir", dir, "--run-id", "run-env"); code != 0 {
		t.Fatalf("register exited %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "from-env.json")); err != nil {
		t.Errorf("registry was not written for the environment's session: %v", err)
	}
}

func TestHookWithNoSubcommandIsAUsageError(t *testing.T) {
	_, err := execute(t, "hook")
	if err == nil {
		t.Fatal("bare `hook` must be a usage error")
	}
	if got := exitCodeFor(err); got != exitUsage {
		t.Errorf("exit code = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(err.Error(), "subcommand") {
		t.Errorf("error = %q, want it to ask for a subcommand", err)
	}
}

func TestHookSubcommandsExist(t *testing.T) {
	var hook *cobra.Command
	for _, c := range newRootCmd().Commands() {
		if c.Name() == "hook" {
			hook = c
		}
	}
	if hook == nil {
		t.Fatal("the hook subcommand is missing")
	}
	want := map[string]bool{"stop": false, "pretooluse": false, "register": false, "ack": false, "list": false}
	for _, c := range hook.Commands() {
		if _, declared := want[c.Name()]; declared {
			want[c.Name()] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("hook subcommand %q is missing", name)
		}
	}
}
