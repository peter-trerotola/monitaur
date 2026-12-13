package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/config"
	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/secret"
	"github.com/peter-trerotola/monitaurus/internal/source"
	"github.com/peter-trerotola/monitaurus/internal/source/ghsrc"
	"github.com/peter-trerotola/monitaurus/internal/source/grpcsrc"
)

// binPath is the real monitaurus binary, built once for the whole package.
// The exit-code contract is about a process, not a function, so every test
// here runs the command end to end and reads its streams and status the way a
// shell script would.
var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "monitaurus-bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}
	binPath = filepath.Join(dir, "monitaurus")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// result is one completed invocation.
type result struct {
	stdout string
	stderr string
	code   int
}

// cli builds an invocation with an isolated state directory, so that a test
// that persists run state cannot see or disturb another's.
func cli(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+stateHome(t))
	return cmd
}

// stateHome returns this test's private state root, created on first use.
func stateHome(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create state home: %v", err)
	}
	return dir
}

// waitFor runs cmd to completion and reports its streams and exit code.
func waitFor(t *testing.T, cmd *exec.Cmd) result {
	t.Helper()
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

// reap waits for a command that is already running, so a test can interact
// with the process — append to its input, signal it — while it waits.
func reap(t *testing.T, cmd *exec.Cmd) result {
	t.Helper()
	err := cmd.Wait()
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatalf("run %v: %v", cmd.Args, err)
	}
	return result{code: code}
}

func runCLI(t *testing.T, args ...string) result {
	t.Helper()
	return waitFor(t, cli(t, args...))
}

// events parses every line of the event stream, failing if any line is not a
// JSON object with the required discriminator and timestamp. Asserting on
// every line is the point: a stray non-JSON line on stdout breaks every
// consumer, so no test may ignore one.
func events(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			t.Fatalf("line %d of the event stream is blank", n)
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("line %d is not JSON: %v\nline: %s", n, err, line)
		}
		if _, ok := ev["event"].(string); !ok {
			t.Fatalf("line %d has no event discriminator: %s", n, line)
		}
		ts, ok := ev["ts"].(string)
		if !ok {
			t.Fatalf("line %d has no timestamp: %s", n, line)
		}
		if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
			t.Fatalf("line %d has an unparseable timestamp %q: %v", n, ts, err)
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read event stream: %v", err)
	}
	return out
}

// lastDone returns the run's done event, which every run must emit last.
func lastDone(t *testing.T, evs []map[string]any) map[string]any {
	t.Helper()
	if len(evs) == 0 {
		t.Fatal("the event stream is empty; every run emits at least open and done")
	}
	done := evs[len(evs)-1]
	if done["event"] != "done" {
		t.Fatalf("the last event is %v, want done", done["event"])
	}
	return done
}

func kindsOf(evs []map[string]any) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev["event"].(string))
	}
	return out
}

func find(evs []map[string]any, kind string) (map[string]any, bool) {
	for _, ev := range evs {
		if ev["event"] == kind {
			return ev, true
		}
	}
	return nil, false
}

// writeFile creates a file with content, failing the test if it cannot.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// --- exit 0 ----------------------------------------------------------------

// TestExitZeroOnAppendedMatch is the headline case: something happens in the
// outside world while monitaurus is already waiting.
func TestExitZeroOnAppendedMatch(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, log, "")

	cmd := cli(t, "wait", "file", "--path", log, "--regex", "DEPLOY OK", "--timeout", "20s")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Append only once the watcher is up. The source starts at
	// end-of-file, so an append is the only thing it can see.
	go appendLines(log, "DEPLOY OK")

	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	match, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event in %v", kindsOf(evs))
	}
	if match["source"] != "file" {
		t.Errorf("match.source = %v, want file", match["source"])
	}
	if match["target"] != log {
		t.Errorf("match.target = %v, want %s", match["target"], log)
	}
	if match["seq"] == nil {
		t.Error("a match event must carry a sequence number")
	}
	if got := lastDone(t, evs)["exit_code"]; got != float64(0) {
		t.Errorf("done.exit_code = %v, want 0", got)
	}
	if res.stderr != "" {
		t.Errorf("stderr must stay empty on a clean run, got %q", res.stderr)
	}
}

// TestExitZeroFromConfigFile walks the -c path end to end, so that the flag
// path and the file path are both covered by the contract. The condition's
// name comes from the document, which is what a multi-condition run reports.
func TestExitZeroFromConfigFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "app.log")
	writeFile(t, log, "")

	cfg := filepath.Join(dir, "monitaurus.yaml")
	writeFile(t, cfg, "version: 1\n"+
		"defaults:\n  timeout: 20s\n  interval: 100ms\n"+
		"conditions:\n  ready:\n    source: file\n    path: "+log+"\n    regex: \"ready: true\"\n")

	cmd := cli(t, "wait", "-c", cfg)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	go appendLines(log, "ready: true")

	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	for _, kind := range []string{"open", "match"} {
		ev, ok := find(evs, kind)
		if !ok {
			t.Fatalf("no %s event in %v", kind, kindsOf(evs))
		}
		if ev["condition"] != "ready" {
			t.Errorf("%s.condition = %v, want the name from the document", kind, ev["condition"])
		}
	}
	if got := lastDone(t, evs)["exit_code"]; got != float64(0) {
		t.Errorf("done.exit_code = %v, want 0", got)
	}
}

// appendLines writes line to path repeatedly, giving the watcher time to come
// up first and then to see at least one append. Errors are ignored: the
// assertions on the command's output are what fail the test.
func appendLines(path, line string) {
	time.Sleep(300 * time.Millisecond)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	for range 25 {
		if _, err := f.WriteString(line + "\n"); err != nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// --- exit 2 ----------------------------------------------------------------

func TestExitTwoUsageErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	badSource := filepath.Join(dir, "bad-source.yaml")
	writeFile(t, badSource, "version: 1\nconditions:\n  oops:\n    source: teleporter\n    url: http://x\n")

	badRegex := filepath.Join(dir, "bad-regex.yaml")
	writeFile(t, badRegex, "version: 1\nconditions:\n  oops:\n    source: file\n    path: /tmp/x\n    regex: \"(\"\n")

	badSyntax := filepath.Join(dir, "bad-syntax.yaml")
	writeFile(t, badSyntax, "version: 1\nconditions: [this is not a mapping]\n")

	tests := []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"wait", "file", "--path", "/tmp/x", "--bogus"}},
		{"unknown shorthand", []string{"wait", "file", "-Z"}},
		{"unknown source subcommand", []string{"wait", "teleporter"}},
		{"no source and no config", []string{"wait"}},
		{"source with no target", []string{"wait", "file"}},
		{"bad duration", []string{"wait", "file", "--path", "/tmp/x", "--timeout", "soon"}},
		{"any and all together", []string{"wait", "file", "--path", "/tmp/x", "--any", "--all"}},
		{"malformed extract", []string{"wait", "file", "--path", "/tmp/x", "--extract", "nope"}},
		{"malformed header", []string{"wait", "http", "--url", "http://x", "--regex", "y", "--header", "nocolon"}},
		{"unresolvable secret", []string{"wait", "http", "--url", "http://x", "--regex", "y", "--token", "env:MONITAURUS_NO_SUCH_VAR"}},
		{"invalid config: unknown source", []string{"wait", "-c", badSource}},
		{"invalid config: uncompilable matcher", []string{"wait", "-c", badRegex}},
		{"invalid config: malformed document", []string{"wait", "-c", badSyntax}},
		{"invalid config: missing file", []string{"wait", "-c", filepath.Join(dir, "absent.yaml")}},
		{"config and source subcommand together", []string{"wait", "file", "--path", "/tmp/x", "-c", badRegex}},
		{"check with no file", []string{"check"}},
		{"check on an invalid file", []string{"check", "-c", badSource}},
		{"hook with no subcommand", []string{"hook"}},
		{"serve with an unsupported transport", []string{"serve", "--transport", "http"}},
		// The vigilance surface: every combination that cannot mean
		// anything is a usage error, not a run that quietly does
		// something else.
		{"absence and a minimum count together", []string{"wait", "file", "--path", "/tmp/x", "--regex", "E", "--absent", "--min-count", "3", "--window", "1m"}},
		{"absence with no window", []string{"wait", "file", "--path", "/tmp/x", "--regex", "E", "--absent"}},
		{"a minimum count with no window", []string{"wait", "file", "--path", "/tmp/x", "--regex", "E", "--min-count", "3"}},
		{"a window describing neither", []string{"wait", "file", "--path", "/tmp/x", "--regex", "E", "--window", "1m"}},
		// The pg source: a DSN is a password, so only a reference will
		// do, and a database is either listened to or polled.
		{"a literal pg dsn", []string{"wait", "pg", "--dsn", "postgres://u:pw@localhost/db", "--listen", "ci"}},
		{"pg listening and polling at once", []string{"wait", "pg", "--dsn", "literal:postgres://localhost/db", "--listen", "ci", "--query", "select 1"}},
		{"pg observing nothing", []string{"wait", "pg", "--dsn", "literal:postgres://localhost/db"}},
		// A signature header with nothing to check against is a
		// webhook that silently verifies nothing.
		{"a webhook signature header with no secret", []string{"wait", "webhook", "--listen", "127.0.0.1:0", "--hmac-header", "X-Sig"}},
		{"a webhook path that is not a path", []string{"wait", "webhook", "--listen", "127.0.0.1:0", "--path", "hook"}},
		{"an unbindable webhook address", []string{"wait", "webhook", "--listen", "not-an-address"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runCLI(t, tc.args...)
			if res.code != 2 {
				t.Errorf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s",
					res.code, res.stdout, res.stderr)
			}
			if res.stderr == "" {
				t.Error("a usage error must say what is wrong on stderr")
			}
			// Nothing was observed, so nothing may appear on the
			// event stream.
			if strings.Contains(res.stdout, `"event":"match"`) {
				t.Errorf("a usage error must not emit match events, got:\n%s", res.stdout)
			}
		})
	}
}

// TestUsageErrorsAreOneLine keeps the diagnostic terse enough for a shell
// script to log, rather than dumping the whole help text.
func TestUsageErrorsAreOneLine(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "file", "--path", "/tmp/x", "--timeout", "soon")
	if got := strings.Count(strings.TrimRight(res.stderr, "\n"), "\n"); got != 0 {
		t.Errorf("stderr has %d extra lines, want a single line:\n%s", got, res.stderr)
	}
	if !strings.HasPrefix(res.stderr, "monitaurus: ") {
		t.Errorf("stderr = %q, want it prefixed with the program name", res.stderr)
	}
	if strings.Contains(res.stderr, "Available Commands") {
		t.Error("a runtime usage error must not print the full help text")
	}
}

// --- exit 3 ----------------------------------------------------------------

// TestExitThreeOnFatalSource covers the fatal-source code twice over: a path
// no watcher can be established on, and a binary that cannot be started.
// Both are failures no amount of retrying can fix, which is what 3 means.
func TestExitThreeOnFatalSource(t *testing.T) {
	t.Parallel()

	t.Run("unwatchable path", func(t *testing.T) {
		t.Parallel()
		absent := filepath.Join(t.TempDir(), "no-such-dir", "app.log")
		res := runCLI(t, "wait", "file", "--path", absent, "--regex", "x", "--timeout", "20s")
		assertFatal(t, res, "default")
	})

	t.Run("unstartable command", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		missing := filepath.Join(dir, "no-such-binary")
		cfg := filepath.Join(dir, "fatal.yaml")
		// A multi-element cmd is argv, executed directly, so there is
		// no shell to turn a missing binary into an ordinary non-zero
		// exit the engine would retry.
		//
		// The path goes in single quotes: a Windows temp path is full
		// of backslashes, and a double-quoted YAML scalar would read
		// them as escapes ("\U" and friends) instead of as a path.
		writeFile(t, cfg, "version: 1\n"+
			"defaults:\n  timeout: 20s\n  interval: 100ms\n"+
			"conditions:\n  boom:\n    source: exec\n    cmd: ['"+yamlSingleQuote(missing)+"', '--go']\n    regex: anything\n")

		assertFatal(t, runCLI(t, "wait", "-c", cfg), "boom")
	})
}

// yamlSingleQuote escapes a value for a single-quoted YAML scalar, where the
// only special character is the quote itself.
func yamlSingleQuote(v string) string { return strings.ReplaceAll(v, "'", "''") }

// assertFatal checks one fatal-source outcome: exit 3, a done event naming
// the condition, and an explanation on stderr.
func assertFatal(t *testing.T, res result, condition string) {
	t.Helper()
	if res.code != 3 {
		t.Fatalf("exit code = %d, want 3\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	done := lastDone(t, events(t, res.stdout))
	if done["exit_code"] != float64(3) {
		t.Errorf("done.exit_code = %v, want 3", done["exit_code"])
	}
	if reason, _ := done["reason"].(string); !strings.Contains(reason, condition) {
		t.Errorf("done.reason = %q, want it to name the condition %q", reason, condition)
	}
	if res.stderr == "" {
		t.Error("a fatal source error must also be reported on stderr")
	}
}

// --- exit 124 --------------------------------------------------------------

func TestExitOneTwentyFourOnTimeout(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, log, "nothing interesting\n")

	res := runCLI(t, "wait", "file", "--path", log, "--regex", "NEVER", "--timeout", "400ms")
	if res.code != 124 {
		t.Fatalf("exit code = %d, want 124\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	if got := kindsOf(evs); len(got) != 2 || got[0] != "open" || got[1] != "done" {
		t.Errorf("event kinds = %v, want [open done]", got)
	}
	done := lastDone(t, evs)
	if done["exit_code"] != float64(124) {
		t.Errorf("done.exit_code = %v, want 124", done["exit_code"])
	}
	if done["reason"] != "timeout" {
		t.Errorf("done.reason = %v, want timeout", done["reason"])
	}
	if res.stderr != "" {
		t.Errorf("a timeout is an outcome, not a malfunction; stderr = %q", res.stderr)
	}
}

// TestKeepaliveWhileWaiting checks the keepalive flag reaches the engine: a
// consumer uses it to tell a live wait from a hung one.
func TestExitOneTwentyFourEmitsKeepalives(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, log, "")

	res := runCLI(t, "wait", "file", "--path", log, "--regex", "NEVER",
		"--timeout", "700ms", "--keepalive", "150ms")
	if res.code != 124 {
		t.Fatalf("exit code = %d, want 124", res.code)
	}
	evs := events(t, res.stdout)
	if _, ok := find(evs, "keepalive"); !ok {
		t.Errorf("no keepalive event in %v", kindsOf(evs))
	}
}

// --- exit 75 ---------------------------------------------------------------

// TestExitSeventyFiveKeepsState covers the resumable timeout: a run that
// matched once but needs two matches times out with its progress on disk.
func TestExitSeventyFiveKeepsState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "app.log")
	writeFile(t, log, "v=7 ready\n")

	home := filepath.Join(dir, "state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	runCLI := func(args ...string) result {
		cmd := exec.Command(binPath, args...)
		cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+home)
		return waitFor(t, cmd)
	}

	res := runCLI("wait", "file", "--path", log, "--from-start",
		"--regex", `v=(?P<n>\d+)`, "--count", "2",
		"--timeout", "700ms", "--resumable", "--run-id", "contract")
	if res.code != 75 {
		t.Fatalf("exit code = %d, want 75\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	first, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event in %v", kindsOf(evs))
	}
	if first["seq"] != float64(1) {
		t.Errorf("first match seq = %v, want 1", first["seq"])
	}
	done := lastDone(t, evs)
	if done["exit_code"] != float64(75) {
		t.Errorf("done.exit_code = %v, want 75", done["exit_code"])
	}

	statePath := filepath.Join(home, "monitaurus", "contract.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("a resumable timeout must leave state behind: %v", err)
	}
	var st struct {
		RunID   string `json:"run_id"`
		LastSeq int    `json:"last_seq"`
		Unacked []struct {
			Seq int `json:"seq"`
		} `json:"unacked"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("state file is not JSON: %v", err)
	}
	if st.RunID != "contract" {
		t.Errorf("state run_id = %q, want contract", st.RunID)
	}
	if st.LastSeq != 1 || len(st.Unacked) != 1 {
		t.Errorf("state = %+v, want one unacknowledged event", st)
	}

	// --- replay: resuming the same run id re-emits what was never
	// acknowledged, so a crashed consumer loses nothing.
	res = runCLI("wait", "file", "--path", log,
		"--regex", `v=(?P<n>\d+)`, "--count", "2",
		"--timeout", "400ms", "--resumable", "--run-id", "contract")
	if res.code != 75 {
		t.Fatalf("resume exit code = %d, want 75\nstdout:\n%s", res.code, res.stdout)
	}
	evs = events(t, res.stdout)
	replayed, ok := find(evs, "match")
	if !ok {
		t.Fatalf("the resumed run did not replay the unacknowledged match: %v", kindsOf(evs))
	}
	if replayed["replay"] != true {
		t.Errorf("replayed match has replay = %v, want true", replayed["replay"])
	}
	if replayed["seq"] != float64(1) {
		t.Errorf("replayed seq = %v, want 1", replayed["seq"])
	}

	// --- ack: acknowledging it drops it from the replay set.
	res = runCLI("wait", "file", "--path", log,
		"--regex", `v=(?P<n>\d+)`, "--count", "2",
		"--timeout", "400ms", "--resumable", "--run-id", "contract", "--ack", "1")
	if res.code != 75 {
		t.Fatalf("ack exit code = %d, want 75\nstdout:\n%s", res.code, res.stdout)
	}
	evs = events(t, res.stdout)
	if ev, ok := find(evs, "match"); ok {
		t.Errorf("an acknowledged event must not be replayed, got %v", ev)
	}
}

// --- exit 1 ----------------------------------------------------------------

// TestExitOneOnCheckpointFailure reaches the runtime-error code: the engine
// checkpoints a match before printing it, and a state directory it cannot
// write to turns a match into a runtime failure rather than a silent drop.
func TestExitOneOnCheckpointFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not deny writes the same way on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "app.log")
	writeFile(t, log, "hit\n")

	home := filepath.Join(dir, "state")
	stateDir := filepath.Join(home, "monitaurus")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(stateDir, "locked.json"), `{"version":1,"run_id":"locked"}`)
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	cmd := exec.Command(binPath, "wait", "file", "--path", log, "--from-start",
		"--regex", "hit", "--timeout", "10s", "--resumable", "--run-id", "locked")
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+home)
	res := waitFor(t, cmd)

	if res.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	done := lastDone(t, events(t, res.stdout))
	if done["exit_code"] != float64(1) {
		t.Errorf("done.exit_code = %v, want 1", done["exit_code"])
	}
	if res.stderr == "" {
		t.Error("a runtime failure must be explained on stderr")
	}
}

// --- extraction ------------------------------------------------------------

func TestExtractedFieldsArePresent(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, log, "build 4213 finished in 92s\n")

	res := runCLI(t, "wait", "file", "--path", log, "--from-start",
		"--regex", `build (?P<build>\d+) finished in (?P<secs>\d+)s`,
		"--extract", "number=build",
		"--extract", "duration=secs",
		"--timeout", "10s")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	match, ok := find(events(t, res.stdout), "match")
	if !ok {
		t.Fatal("no match event")
	}
	extracted, ok := match["extracted"].(map[string]any)
	if !ok {
		t.Fatalf("match has no extracted object: %v", match)
	}
	for name, want := range map[string]string{
		"number":   "4213",
		"duration": "92",
		"build":    "4213", // named capture groups come through on their own
	} {
		if got := extracted[name]; got != want {
			t.Errorf("extracted[%q] = %v, want %q", name, got, want)
		}
	}
}

// --- secrets ---------------------------------------------------------------

// TestSecretIsRedactedEverywhere is the one test that must never be allowed
// to pass by accident: a token the process resolved must not reach either
// stream, not even when the server echoes it straight back.
func TestSecretIsRedactedEverywhere(t *testing.T) {
	t.Parallel()
	const token = "sk-contract-do-not-leak-7f3a9c"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Echo the credential back, which is the worst case: a server
		// that leaks it into a body monitaurus then prints.
		fmt.Fprintf(w, `{"status":"ready","seen":%q}`, r.Header.Get("Authorization"))
	}))
	defer srv.Close()

	cmd := cli(t, "wait", "http", "--url", srv.URL,
		"--token", "env:MONITAURUS_CONTRACT_TOKEN",
		"--jq", `.status == "ready"`,
		"--status", "2xx",
		"--interval", "100ms", "--timeout", "10s")
	cmd.Env = append(cmd.Env, "MONITAURUS_CONTRACT_TOKEN="+token)

	res := waitFor(t, cmd)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if strings.Contains(res.stdout, token) {
		t.Error("the token leaked onto stdout")
	}
	if strings.Contains(res.stderr, token) {
		t.Error("the token leaked onto stderr")
	}

	match, ok := find(events(t, res.stdout), "match")
	if !ok {
		t.Fatal("no match event")
	}
	payload, ok := match["payload"].(map[string]any)
	if !ok {
		t.Fatalf("match payload is not an object: %v", match["payload"])
	}
	seen, _ := payload["seen"].(string)
	if seen == "" {
		t.Fatal("the server did not see an Authorization header, so nothing was redacted")
	}
	if strings.Contains(seen, token) {
		t.Errorf("the echoed credential was not redacted: %q", seen)
	}
	if !strings.Contains(seen, "redacted") {
		t.Errorf("echoed credential = %q, want a redaction placeholder", seen)
	}
}

// --- watch -----------------------------------------------------------------

// TestWatchStreamsThenStopsCleanly covers the whole watch contract: every
// match is reported as it happens, and a signal is a clean stop.
func TestWatchStreamsThenStopsCleanly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt cannot be delivered to a process on windows")
	}
	log := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, log, "")

	cmd := cli(t, "watch", "file", "--path", log, "--regex", "^tick")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	time.Sleep(400 * time.Millisecond)
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	for i := range 3 {
		if _, err := fmt.Fprintf(f, "tick %d\n", i); err != nil {
			t.Fatalf("append: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = f.Close()

	time.Sleep(300 * time.Millisecond)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal: %v", err)
	}
	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()

	if res.code != 0 {
		t.Fatalf("a signalled watch must exit 0, got %d\nstdout:\n%s\nstderr:\n%s",
			res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	matches := 0
	for _, ev := range evs {
		if ev["event"] == "match" {
			matches++
		}
	}
	if matches < 2 {
		t.Errorf("watch reported %d matches, want every tick it saw (>=2): %v", matches, kindsOf(evs))
	}
	done := lastDone(t, evs)
	if done["exit_code"] != float64(0) {
		t.Errorf("done.exit_code = %v, want 0", done["exit_code"])
	}
	if done["reason"] != "canceled" {
		t.Errorf("done.reason = %v, want canceled", done["reason"])
	}
}

// --- stream discipline -----------------------------------------------------

// TestDiagnosticsStayOffTheEventStream puts a retryable source failure in the
// middle of a run: its log line must go to stderr, leaving stdout parseable.
func TestDiagnosticsStayOffTheEventStream(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "retry.yaml")
	// A refused connection is retryable, so the engine logs it and keeps
	// going until the timeout.
	writeFile(t, cfg, "version: 1\n"+
		"defaults:\n  timeout: 1200ms\n  interval: 100ms\n"+
		"conditions:\n  dead:\n    source: http\n    url: http://127.0.0.1:1/\n    regex: anything\n")

	res := runCLI(t, "wait", "-c", cfg)
	if res.code != 124 {
		t.Fatalf("exit code = %d, want 124\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	// Every stdout line still parses, which is the whole point.
	for _, ev := range events(t, res.stdout) {
		switch ev["event"] {
		case "log", "error":
			t.Errorf("diagnostic event %v appeared on the event stream", ev["event"])
		}
	}
	if !strings.Contains(res.stderr, `"event":"log"`) && !strings.Contains(res.stderr, `"event":"error"`) {
		t.Errorf("want a retry diagnostic on stderr, got:\n%s", res.stderr)
	}

	// --quiet silences the diagnostics without touching the events.
	quiet := runCLI(t, "--quiet", "wait", "-c", cfg)
	if quiet.code != 124 {
		t.Fatalf("quiet exit code = %d, want 124", quiet.code)
	}
	if quiet.stderr != "" {
		t.Errorf("--quiet must silence non-event diagnostics, got:\n%s", quiet.stderr)
	}
	if _, ok := find(events(t, quiet.stdout), "done"); !ok {
		t.Error("--quiet must not silence the event stream")
	}
}

// --- check -----------------------------------------------------------------

func TestCheckCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	good := filepath.Join(dir, "good.yaml")
	writeFile(t, good, "version: 1\n"+
		"defaults:\n  timeout: 30s\n"+
		"conditions:\n"+
		"  logs:\n    source: file\n    path: /var/log/app.log\n    regex: ERROR\n"+
		"  health:\n    source: http\n    url: http://example.com/health\n    status: 2xx\n")

	res := runCLI(t, "check", "-c", good)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	if res.stderr != "" {
		t.Errorf("a valid file must report no problems, got %q", res.stderr)
	}

	bad := filepath.Join(dir, "bad.yaml")
	writeFile(t, bad, "version: 1\n"+
		"conditions:\n"+
		"  a:\n    source: file\n    path: /x\n    regex: \"(\"\n"+
		"  b:\n    source: file\n    path: /y\n    jsonpath: \"$[\"\n")

	res = runCLI(t, "check", "-c", bad)
	if res.code != 2 {
		t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	for _, want := range []string{"conditions.a", "conditions.b"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr does not mention %s; every problem is reported at once:\n%s", want, res.stderr)
		}
	}
	if res.stdout != "" {
		t.Errorf("check writes problems to stderr, not stdout; got %q", res.stdout)
	}
}

// --- sources ---------------------------------------------------------------

func TestSourcesListsCompiledInSources(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "sources")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	var doc struct {
		Sources []struct {
			Name  string `json:"name"`
			Short string `json:"short"`
			Flags []struct {
				Name string `json:"name"`
			} `json:"flags"`
		} `json:"sources"`
		SharedFlags []struct {
			Name string `json:"name"`
		} `json:"shared_flags"`
		Matchers []string `json:"matchers"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &doc); err != nil {
		t.Fatalf("sources output is not JSON: %v\n%s", err, res.stdout)
	}

	wantFlags := map[string][]string{
		"file":    {"path", "mode", "poll"},
		"exec":    {"cmd", "env-pass"},
		"http":    {"url", "method", "header", "token"},
		"sse":     {"url", "header", "token"},
		"ws":      {"url", "header", "token", "send", "ping-interval"},
		"grpc":    {"addr", "method", "mode", "request", "proto", "reflection", "tls", "insecure-skip-verify", "token"},
		"mcp":     {"tool", "args", "server-cmd", "url", "config-ref", "env", "header", "token"},
		"github":  {"repo", "event", "pr", "workflow", "transport", "token"},
		"pg":      {"dsn", "listen", "query"},
		"webhook": {"listen", "path", "hmac-secret", "hmac-header"},
	}
	got := map[string]map[string]bool{}
	for _, s := range doc.Sources {
		if s.Short == "" {
			t.Errorf("source %q has no description", s.Name)
		}
		got[s.Name] = map[string]bool{}
		for _, f := range s.Flags {
			got[s.Name][f.Name] = true
		}
	}
	for _, s := range doc.Sources {
		if _, declared := wantFlags[s.Name]; !declared {
			t.Errorf("the listing has an undeclared source %q; add it here", s.Name)
		}
	}
	for name, flags := range wantFlags {
		if got[name] == nil {
			t.Errorf("source %q is missing from the listing", name)
			continue
		}
		for _, f := range flags {
			if !got[name][f] {
				t.Errorf("source %q does not list the --%s flag", name, f)
			}
		}
	}

	shared := map[string]bool{}
	for _, f := range doc.SharedFlags {
		shared[f.Name] = true
	}
	for _, f := range []string{
		"interval", "timeout", "resumable", "run-id", "ack", "count", "debounce",
		"keepalive", "max-payload", "regex", "jq", "css", "jsonpath", "glob",
		"status", "negate", "extract", "config", "any", "all",
		"absent", "min-count", "window", "payload",
	} {
		if !shared[f] {
			t.Errorf("shared flag --%s is missing from the listing", f)
		}
	}
	if len(doc.Matchers) == 0 {
		t.Error("the listing names no matchers")
	}

	// A source every subcommand must actually have, not just advertise.
	for name := range wantFlags {
		if res := runCLI(t, "wait", name, "--help"); res.code != 0 {
			t.Errorf("wait %s --help exited %d", name, res.code)
		}
		if res := runCLI(t, "watch", name, "--help"); res.code != 0 {
			t.Errorf("watch %s --help exited %d", name, res.code)
		}
	}
}

// --- sse -------------------------------------------------------------------

// TestSSEStreamIsMatched covers the streaming source end to end, including
// that a token reaches the stream's request headers and is redacted on the
// way back out.
func TestSSEStreamIsMatched(t *testing.T) {
	t.Parallel()
	const token = "sse-contract-secret-91b2"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		auth := r.Header.Get("Authorization")
		for i := range 40 {
			fmt.Fprintf(w, "id: %d\ndata: {\"state\":\"running\",\"seen\":%q}\n\n", i, auth)
			fmt.Fprintf(w, "id: %d-done\ndata: {\"state\":\"finished\",\"seen\":%q}\n\n", i, auth)
			flusher.Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer srv.Close()

	cmd := cli(t, "wait", "sse", srv.URL,
		"--token", "env:MONITAURUS_SSE_TOKEN",
		"--jq", `.state == "finished"`,
		"--extract", "state=.state",
		"--timeout", "15s")
	cmd.Env = append(cmd.Env, "MONITAURUS_SSE_TOKEN="+token)

	res := waitFor(t, cmd)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	match, ok := find(events(t, res.stdout), "match")
	if !ok {
		t.Fatal("no match event")
	}
	if match["source"] != "sse" {
		t.Errorf("match.source = %v, want sse", match["source"])
	}
	if extracted, _ := match["extracted"].(map[string]any); extracted["state"] != "finished" {
		t.Errorf("extracted = %v, want state=finished", extracted)
	}
	if strings.Contains(res.stdout, token) || strings.Contains(res.stderr, token) {
		t.Error("the token leaked into the output of an sse run")
	}
}

// --- mcp -------------------------------------------------------------------

// writeMCPConfig writes an agent MCP configuration file and returns a
// --config-ref pointing at one of its servers.
func writeMCPConfig(t *testing.T, body, server string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".mcp.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}
	return path + "#" + server
}

// TestMCPSubcommandReachesTheSourceConstructor covers `monitaurus wait mcp
// --server-cmd ... --tool ... --jq ...` up to, but not including, the first
// connection: the flags become a validated condition, the condition becomes a
// matcher and a source, and the source is the mcp one. Everything past
// construction needs a server, so it belongs to the source's own tests.
func TestMCPSubcommandReachesTheSourceConstructor(t *testing.T) {
	t.Parallel()
	def, ok := lookupSource("mcp")
	if !ok {
		t.Fatal("the mcp source is not in the registry")
	}

	cases := []struct {
		name string
		opts *sourceOpts
		args []string
		want string
	}{
		{
			name: "a local stdio server",
			opts: &sourceOpts{tool: "list_issues", serverCmd: "npx -y linear-mcp-server"},
			want: "mcp:list_issues@npx -y linear-mcp-server",
		},
		{
			name: "the tool as the positional argument",
			opts: &sourceOpts{serverCmd: "mcp-grafana"},
			args: []string{"query_prometheus"},
			want: "mcp:query_prometheus@mcp-grafana",
		},
		{
			name: "a remote endpoint with a token",
			opts: &sourceOpts{
				tool:  "probe",
				url:   "https://mcp.internal.example.com/mcp",
				token: "literal:mcp-token-value",
			},
			want: "mcp:probe@https://mcp.internal.example.com/mcp",
		},
		{
			name: "tool arguments and an env credential",
			opts: &sourceOpts{
				tool:      "get_channel_history",
				serverCmd: "slack-mcp-server",
				toolArgs:  `{"channel_id":"C0123ABCD"}`,
				env:       []string{"SLACK_MCP_XOXP_TOKEN=literal:xoxp-not-a-real-token"},
			},
			want: "mcp:get_channel_history@slack-mcp-server",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rf := &runFlags{jq: ".ok"}
			in, err := flagInput(rf, def, tc.opts, tc.args)
			if err != nil {
				t.Fatalf("flagInput: %v", err)
			}
			f, err := config.FlagConfig(in)
			if err != nil {
				t.Fatalf("FlagConfig: %v", err)
			}
			cond, ok := f.Conditions["default"]
			if !ok {
				t.Fatalf("conditions = %v, want one named default", f.Conditions)
			}
			if cond.Source != "mcp" || cond.JQ != ".ok" {
				t.Errorf("condition = %+v", cond)
			}

			bc := &buildCtx{secrets: secret.NewStore(nil), opts: tc.opts}
			src, err := def.build(bc, cond)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if got := src.Identity(); got != tc.want {
				t.Errorf("Identity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMCPConfigRefNamesTheServerItFound proves the --config-ref path end to
// end through the command layer: a file an agent already has becomes a running
// source without the server being described twice.
func TestMCPConfigRefNamesTheServerItFound(t *testing.T) {
	t.Parallel()
	ref := writeMCPConfig(t, `{"mcpServers":{"linear":{"command":"npx","args":["-y","linear-mcp-server"],"env":{"LINEAR_API_KEY":"lin_api_literal_value_here"}}}}`, "linear")

	def, _ := lookupSource("mcp")
	opts := &sourceOpts{tool: "list_issues", configRef: ref}
	in, err := flagInput(&runFlags{jq: ".ok"}, def, opts, nil)
	if err != nil {
		t.Fatalf("flagInput: %v", err)
	}
	f, err := config.FlagConfig(in)
	if err != nil {
		t.Fatalf("FlagConfig: %v", err)
	}
	bc := &buildCtx{secrets: secret.NewStore(nil), opts: opts}
	src, err := def.build(bc, f.Conditions["default"])
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got, want := src.Identity(), "mcp:list_issues@linear"; got != want {
		t.Errorf("Identity() = %q, want %q", got, want)
	}

	// The key the file carried must be known to the redactor, or a
	// diagnostic could echo somebody else's credential into the stream.
	registered := map[string]bool{}
	bc.secrets.RegisterWithRedactor(func(_, secretValue string) { registered[secretValue] = true })
	if !registered["lin_api_literal_value_here"] {
		t.Error("the config file's API key was not registered for redaction")
	}
}

// TestMCPConfigRefRefusesARemoteConnector keeps the honest refusal in the
// command layer's contract: a claude.ai connector cannot be waited on, and
// saying so beats failing later with a transport error.
func TestMCPConfigRefRefusesARemoteConnector(t *testing.T) {
	t.Parallel()
	ref := writeMCPConfig(t, `{"mcpServers":{"linear":{"type":"http","url":"https://mcp.claude.ai/connectors/linear"}}}`, "linear")

	res := runCLI(t, "wait", "mcp", "--config-ref", ref, "--tool", "probe", "--jq", ".ok")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
	}
	for _, want := range []string{"remote connector", "OAuth"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr does not mention %q:\n%s", want, res.stderr)
		}
	}
}

// TestMCPNeedsExactlyOneServer pins the validation: naming no server, or
// naming two, is a usage error rather than a surprise at connect time.
func TestMCPNeedsExactlyOneServer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "no server",
			args: []string{"wait", "mcp", "--tool", "probe", "--jq", ".ok"},
			want: "one of server_cmd, url or config_ref",
		},
		{
			name: "two servers",
			args: []string{"wait", "mcp", "--tool", "probe", "--server-cmd", "x", "--url", "https://e.example.com/mcp", "--jq", ".ok"},
			want: "only one of server_cmd, url and config_ref",
		},
		{
			name: "no tool",
			args: []string{"wait", "mcp", "--server-cmd", "x", "--jq", ".ok"},
			want: "needs tool",
		},
		{
			name: "args are not an object",
			args: []string{"wait", "mcp", "--tool", "probe", "--server-cmd", "x", "--args", "[1]", "--jq", ".ok"},
			want: "want a JSON object",
		},
		{
			name: "a literal credential in --env",
			args: []string{"wait", "mcp", "--tool", "probe", "--server-cmd", "x", "--env", "SLACK_TOKEN=xoxb-1234567890-abcdefghijkl", "--jq", ".ok"},
			want: "credential reference",
		},
		{
			name: "a config ref with no server",
			args: []string{"wait", "mcp", "--tool", "probe", "--config-ref", "/tmp/.mcp.json", "--jq", ".ok"},
			want: "<file>#<server>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runCLI(t, tc.args...)
			if res.code != 2 {
				t.Errorf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
			}
			if !strings.Contains(res.stderr, tc.want) {
				t.Errorf("stderr does not mention %q:\n%s", tc.want, res.stderr)
			}
		})
	}
}

// --- the retired slack source ----------------------------------------------

// TestRetiredSlackSourcePointsAtTheReplacement is the migration contract: an
// invocation written against v1 must not look like a typo. It exits 2 with a
// message that names the mcp source and shows a command to run instead.
func TestRetiredSlackSourcePointsAtTheReplacement(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"wait", "slack", "--channel", "deploys", "--token", "env:SLACK_BOT_TOKEN", "--regex", "shipped"},
		{"watch", "slack", "deploys"},
	} {
		res := runCLI(t, args...)
		if res.code != 2 {
			t.Errorf("%v: exit code = %d, want 2\nstderr:\n%s", args, res.code, res.stderr)
		}
		for _, want := range []string{"removed in v2", "mcp source", "monitaurus wait mcp"} {
			if !strings.Contains(res.stderr, want) {
				t.Errorf("%v: stderr does not mention %q:\n%s", args, want, res.stderr)
			}
		}
	}
}

// --- ws, grpc, github ------------------------------------------------------

// reachConstructor drives one source subcommand's flags the whole way a real
// invocation does — flagInput, FlagConfig, then the registry's build func —
// and reports the constructed source. Everything past construction needs the
// outside world, so it belongs to each source package's own tests.
func reachConstructor(t *testing.T, name string, rf *runFlags, opts *sourceOpts, args ...string) source.Source {
	t.Helper()
	def, ok := lookupSource(name)
	if !ok {
		t.Fatalf("the %s source is not in the registry", name)
	}
	in, err := flagInput(rf, def, opts, args)
	if err != nil {
		t.Fatalf("flagInput: %v", err)
	}
	f, err := config.FlagConfig(in)
	if err != nil {
		t.Fatalf("FlagConfig: %v", err)
	}
	cond, ok := f.Conditions["default"]
	if !ok {
		t.Fatalf("conditions = %v, want one named default", f.Conditions)
	}
	if cond.Source != name {
		t.Fatalf("condition source = %q, want %q", cond.Source, name)
	}
	src, err := def.build(&buildCtx{secrets: secret.NewStore(nil), opts: opts}, cond)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return src
}

// TestWSSubcommandReachesTheSourceConstructor covers `monitaurus wait ws
// --url wss://… --send … --token …` up to the handshake.
func TestWSSubcommandReachesTheSourceConstructor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		opts *sourceOpts
		args []string
		want string
	}{
		{
			name: "url flag",
			opts: &sourceOpts{url: "wss://api.example.com/v1/stream"},
			want: "ws:wss://api.example.com/v1/stream",
		},
		{
			name: "url as the positional argument",
			opts: &sourceOpts{},
			args: []string{"ws://127.0.0.1:9/stream"},
			want: "ws:ws://127.0.0.1:9/stream",
		},
		{
			name: "subscribe frame, token and liveness cadence",
			opts: &sourceOpts{
				url:          "wss://api.example.com/v1/jobs",
				send:         `{"type":"subscribe","topic":"jobs/4821"}`,
				token:        "literal:ws-secret",
				pingInterval: "45s",
				headers:      []string{"X-Client: monitaurus"},
			},
			want: "ws:wss://api.example.com/v1/jobs",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := reachConstructor(t, "ws", &runFlags{}, tc.opts, tc.args...)
			if got := src.Identity(); got != tc.want {
				t.Errorf("Identity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGRPCSubcommandReachesTheSourceConstructor covers both ways a method is
// described — a descriptor file and server reflection — and both observation
// modes.
func TestGRPCSubcommandReachesTheSourceConstructor(t *testing.T) {
	t.Parallel()

	descriptor := filepath.Join(t.TempDir(), "api.pb")
	if err := os.WriteFile(descriptor, []byte("not read until Run"), 0o600); err != nil {
		t.Fatalf("write descriptor: %v", err)
	}

	cases := []struct {
		name string
		opts *sourceOpts
		args []string
		want string
	}{
		{
			name: "reflection and a server stream",
			opts: &sourceOpts{
				addr:       "api.example.com:443",
				method:     "example.deploy.v1.Deployments/WatchRollout",
				mode:       "stream",
				request:    `{"rollout_id":"r-4821"}`,
				reflection: true,
				useTLS:     true,
				token:      "literal:grpc-secret",
			},
			want: "grpc:api.example.com:443/example.deploy.v1.Deployments/WatchRollout",
		},
		{
			name: "descriptor file and a polled unary method",
			opts: &sourceOpts{
				method: "example.deploy.v1.Deployments/GetRollout",
				mode:   "poll",
				proto:  descriptor,
			},
			args: []string{"127.0.0.1:50051"},
			want: "grpc:127.0.0.1:50051/example.deploy.v1.Deployments/GetRollout",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := reachConstructor(t, "grpc", &runFlags{jq: `.state == "DONE"`}, tc.opts, tc.args...)
			if got := src.Identity(); got != tc.want {
				t.Errorf("Identity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGitHubSubcommandReachesTheSourceConstructor covers the per-PR events,
// which need --pr, and the repository-wide ones, which refuse it.
func TestGitHubSubcommandReachesTheSourceConstructor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		opts *sourceOpts
		args []string
		want string
	}{
		{
			name: "checks on a pull request",
			opts: &sourceOpts{repo: "acme/web", event: "checks", pr: 4821, transport: "rest", token: "literal:gh-secret"},
			want: "github:checks:acme/web#4821",
		},
		{
			name: "reviews, with the repo as the positional argument",
			opts: &sourceOpts{event: "review", pr: 4821},
			args: []string{"acme/web"},
			want: "github:review:acme/web#4821",
		},
		{
			name: "workflow runs, restricted to one workflow",
			opts: &sourceOpts{repo: "acme/web", event: "workflow-run", workflow: "ci.yml", transport: "gh"},
			want: "github:workflow-run:acme/web",
		},
		{
			name: "releases",
			opts: &sourceOpts{repo: "acme/web", event: "release"},
			want: "github:release:acme/web",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := reachConstructor(t, "github", &runFlags{}, tc.opts, tc.args...)
			if got := src.Identity(); got != tc.want {
				t.Errorf("Identity() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestConfigEnumsMatchTheSourcePackages guards the value lists internal/config
// validates against. That package may not import a source — resolution and the
// config surface stay independent — so the lists are duplicated there, and
// this is the test that keeps the duplicates honest.
// emitModeNames renders the engine's own emit modes, so the config enum and
// the engine cannot drift apart.
func emitModeNames() []string {
	out := make([]string, 0, len(engine.EmitModes()))
	for _, m := range engine.EmitModes() {
		out = append(out, string(m))
	}
	return out
}

func TestConfigEnumsMatchTheSourcePackages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		got  []string
		want []string
	}{
		{
			name: "grpc modes",
			got:  config.GRPCModes,
			want: []string{string(grpcsrc.ModeAuto), string(grpcsrc.ModeStream), string(grpcsrc.ModePoll)},
		},
		{
			name: "github events",
			got:  config.GitHubEvents,
			want: []string{
				string(ghsrc.EventChecks), string(ghsrc.EventReview), string(ghsrc.EventComment),
				string(ghsrc.EventWorkflowRun), string(ghsrc.EventRelease),
			},
		},
		{
			name: "github transports",
			got:  config.GitHubTransports,
			want: []string{string(ghsrc.TransportAuto), string(ghsrc.TransportGH), string(ghsrc.TransportREST)},
		},
		{
			name: "emit modes",
			got:  config.EmitModes,
			want: emitModeNames(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if strings.Join(tc.got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("config has %v, the source package has %v", tc.got, tc.want)
			}
		})
	}
}
