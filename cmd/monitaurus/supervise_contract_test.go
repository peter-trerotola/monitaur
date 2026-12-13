package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// superviseHome creates one isolated state home shared by a wait and the poke,
// ps or resume invocations that supervise it. The directory is created under
// os.MkdirTemp rather than t.TempDir because a unix socket path is length-capped
// (~104 bytes on macOS) and t.TempDir paths can exceed it.
func superviseHome(t *testing.T) (home string, run func(args ...string) result, start func(args ...string) (*exec.Cmd, *strings.Builder, *strings.Builder)) {
	t.Helper()
	home, err := os.MkdirTemp("", "msup")
	if err != nil {
		t.Fatalf("mktemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })

	run = func(args ...string) result {
		cmd := exec.Command(binPath, args...)
		cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+home)
		return waitFor(t, cmd)
	}
	start = func(args ...string) (*exec.Cmd, *strings.Builder, *strings.Builder) {
		cmd := exec.Command(binPath, args...)
		cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+home)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %v: %v", cmd.Args, err)
		}
		return cmd, &out, &errb
	}
	return home, run, start
}

// awaitLive polls `ps --json` until the run id answers as live, or fails.
func awaitLive(t *testing.T, run func(args ...string) result, runID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		res := run("ps", "--json")
		if res.code == 0 && strings.Contains(res.stdout, `"run_id":"`+runID+`"`) &&
			strings.Contains(res.stdout, `"live":true`) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("run %q never came up live", runID)
}

// TestSupervisionLifecycle walks the whole v2.3 surface against one real wait:
// ps sees it live, poke --check forces the match, and the run exits 0.
func TestSupervisionLifecycle(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("supervision speaks over a unix socket")
	}

	// A server that is unhappy on the first poll and happy ever after: with
	// a 10m interval, only an immediate poll can see the second answer.
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		ready := calls >= 2
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ready {
			fmt.Fprint(w, `{"status":"starting"}`)
			return
		}
		fmt.Fprint(w, `{"status":"healthy"}`)
	}))
	defer srv.Close()

	_, run, start := superviseHome(t)
	cmd, out, errb := start("wait", "http", "--url", srv.URL,
		"--jq", `.status == "healthy"`,
		"--interval", "10m", "--timeout", "30s",
		"--run-id", "lifecycle", "--resumable")

	awaitLive(t, run, "lifecycle")

	// ps: the table names the run, its source and its state.
	table := run("ps")
	if table.code != 0 {
		t.Fatalf("ps exited %d\nstderr:\n%s", table.code, table.stderr)
	}
	for _, want := range []string{"lifecycle", "http", "waiting"} {
		if !strings.Contains(table.stdout, want) {
			t.Errorf("ps output does not mention %q:\n%s", want, table.stdout)
		}
	}

	// poke --check: the second poll happens now, not in ten minutes.
	poked := run("poke", "lifecycle", "--check")
	if poked.code != 0 {
		t.Fatalf("poke --check exited %d\nstdout:\n%s\nstderr:\n%s", poked.code, poked.stdout, poked.stderr)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(poked.stdout)), &line); err != nil {
		t.Fatalf("poke output is not one JSON line: %v\n%s", err, poked.stdout)
	}
	if line["event"] != "poke" || line["ok"] != true || line["op"] != "check" {
		t.Errorf("poke line = %v", line)
	}

	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if res.code != 0 {
		t.Fatalf("the poked wait exited %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if _, ok := find(events(t, res.stdout), "match"); !ok {
		t.Error("the poked wait never matched")
	}
}

// TestPokeStopThenResume covers the stop/ps/resume half: a poked stop exits 75
// with state kept, ps reports the run resumable, and resume re-arms the exact
// recorded invocation to completion.
func TestPokeStopThenResume(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("supervision speaks over a unix socket")
	}
	home, run, start := superviseHome(t)
	log := filepath.Join(home, "app.log")
	writeFile(t, log, "boot ok\n")

	cmd, out, errb := start("wait", "file", "--path", log, "--from-start",
		"--regex", "READY", "--run-id", "boot", "--resumable", "--timeout", "30s")
	awaitLive(t, run, "boot")

	// Inject first: a synthetic match appears on the wire but neither
	// satisfies the wait nor advances anything.
	injected := run("poke", "boot", "--inject", `{"msg":"READY"}`)
	if injected.code != 0 {
		t.Fatalf("poke --inject exited %d\nstderr:\n%s", injected.code, injected.stderr)
	}

	stopped := run("poke", "boot", "--stop")
	if stopped.code != 0 {
		t.Fatalf("poke --stop exited %d\nstderr:\n%s", stopped.code, stopped.stderr)
	}
	res := reap(t, cmd)
	res.stdout = out.String()
	res.stderr = errb.String()
	if res.code != 75 {
		t.Fatalf("a poked stop must exit 75, got %d\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	syn, ok := find(evs, "match")
	if !ok || syn["synthetic"] != true {
		t.Errorf("the injected event is missing or unmarked: %v", syn)
	}
	done := lastDone(t, evs)
	if done["exit_code"] != float64(75) {
		t.Errorf("done.exit_code = %v, want 75", done["exit_code"])
	}

	// ps: no longer live, but resumable.
	table := run("ps")
	if !strings.Contains(table.stdout, "resumable") {
		t.Errorf("ps does not report the stopped run as resumable:\n%s", table.stdout)
	}

	// --dry-run prints the recorded argv and runs nothing.
	dry := run("resume", "boot", "--dry-run")
	if dry.code != 0 {
		t.Fatalf("resume --dry-run exited %d\nstderr:\n%s", dry.code, dry.stderr)
	}
	for _, want := range []string{`"event":"resume"`, `"dry_run":true`, "--regex", "READY"} {
		if !strings.Contains(dry.stdout, want) {
			t.Errorf("dry-run output does not contain %q:\n%s", want, dry.stdout)
		}
	}

	// The event arrives while nothing is running; the resumed wait, started
	// from its recorded argv, picks it up and exits 0.
	appendLine(t, log, "READY\n")
	resumed := run("resume", "boot")
	if resumed.code != 0 {
		t.Fatalf("resume exited %d\nstdout:\n%s\nstderr:\n%s", resumed.code, resumed.stdout, resumed.stderr)
	}
	if !strings.Contains(resumed.stdout, `"event":"match"`) {
		t.Errorf("the resumed wait reported no match:\n%s", resumed.stdout)
	}

	// resume --all with nothing left: after a match the run record for a
	// resumable run is kept (its state is), so --all re-arms it and it
	// matches again from the log's start.
	again := run("resume", "--all", "--dry-run")
	if again.code != 0 {
		t.Fatalf("resume --all --dry-run exited %d\nstderr:\n%s", again.code, again.stderr)
	}
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(line); err != nil {
		t.Fatalf("append: %v", err)
	}
}

// TestPokeUsageErrors pins the poke flag contract: exactly one action, and a
// destructive reset demands confirmation.
func TestPokeUsageErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"no action", []string{"poke", "x"}},
		{"two actions", []string{"poke", "x", "--check", "--stop"}},
		{"reset without confirmation", []string{"poke", "x", "--reset"}},
		{"condition without inject", []string{"poke", "x", "--check", "--condition", "c"}},
		{"inject that is not JSON", []string{"poke", "x", "--inject", "not json"}},
		{"no run id", []string{"poke"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runCLI(t, tc.args...)
			if res.code != 2 {
				t.Errorf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
			}
		})
	}
}

// TestPokeWithNobodyListening is a runtime failure, not a usage one: the
// command was fine, the run is just not there.
func TestPokeWithNobodyListening(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "poke", "no-such-run", "--check")
	if res.code != 1 {
		t.Errorf("exit code = %d, want 1\nstderr:\n%s", res.code, res.stderr)
	}
	if res.stderr == "" {
		t.Error("the failure must be explained on stderr")
	}
}

// TestResumeRefusals pins the safety rails: a record with a literal secret, a
// record readable by others, and a record that is not a wait are all refused
// with exit 2 and a message that says why.
func TestResumeRefusals(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions do not apply on windows")
	}

	write := func(t *testing.T, home, id string, argv []string, perm os.FileMode) {
		t.Helper()
		dir := filepath.Join(home, "monitaurus")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		raw, err := json.Marshal(map[string]any{
			"version": 1, "run_id": id, "argv": argv, "started_at": time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".run.json"), raw, perm); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	tests := []struct {
		name string
		id   string
		argv []string
		perm os.FileMode
		want string
	}{
		{
			name: "literal token",
			id:   "leaky",
			argv: []string{"monitaurus", "wait", "http", "--url", "http://x", "--token", "ghp_literal"},
			perm: 0o600,
			want: "literal",
		},
		{
			name: "wide permissions",
			id:   "exposed",
			argv: []string{"monitaurus", "wait", "file", "--path", "/tmp/x"},
			perm: 0o644,
			want: "wider than 0600",
		},
		{
			name: "not a wait",
			id:   "weird",
			argv: []string{"monitaurus", "skill", "install"},
			perm: 0o600,
			want: "not a wait",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, run, _ := superviseHome(t)
			write(t, home, tc.id, tc.argv, tc.perm)
			res := run("resume", tc.id)
			if res.code != 2 {
				t.Errorf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
			}
			if !strings.Contains(res.stderr, tc.want) {
				t.Errorf("stderr does not mention %q:\n%s", tc.want, res.stderr)
			}
		})
	}

	t.Run("usage shapes", func(t *testing.T) {
		t.Parallel()
		if res := runCLI(t, "resume"); res.code != 2 {
			t.Errorf("bare resume = %d, want 2", res.code)
		}
		if res := runCLI(t, "resume", "--all", "some-id"); res.code != 2 {
			t.Errorf("resume --all with an id = %d, want 2", res.code)
		}
		if res := runCLI(t, "resume", "absent-run"); res.code != 2 {
			t.Errorf("resume of an unknown id = %d, want 2", res.code)
		}
	})
}

// TestPSOnAnEmptyStateDirIsQuietAndZero keeps `ps` scriptable: nothing
// supervised is an empty answer, not an error.
func TestPSOnAnEmptyStateDirIsQuietAndZero(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "ps", "--json")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	if strings.TrimSpace(res.stdout) != "" {
		t.Errorf("an empty state dir must list nothing, got:\n%s", res.stdout)
	}
}
