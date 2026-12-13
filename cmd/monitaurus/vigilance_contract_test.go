package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The v2.2 surface, end to end through the real binary: the two push sources
// and the two window modes. These are contract tests rather than unit tests —
// what they pin is the thing a caller sees, which is an exit code and a line
// of NDJSON.

// boundAddrRE reads the address out of the log line the webhook source
// announces, which is how `--listen 127.0.0.1:0` is usable at all.
var boundAddrRE = regexp.MustCompile(`^webhook: listening on (127\.0\.0\.1:\d+)(/\S*)$`)

// awaitBoundAddr scans a running webhook wait's diagnostic stream for the
// announced address, so the test posts to the port the kernel picked instead
// of guessing one and racing another test for it.
func awaitBoundAddr(t *testing.T, r io.Reader, sink *strings.Builder) (string, string) {
	t.Helper()
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		sink.WriteString(line)
		sink.WriteString("\n")
		// The announcement is an event like any other, so the address
		// is read out of the decoded message rather than off the raw
		// line: a JSON line's trailing punctuation is not part of a
		// path.
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		msg, _ := ev["message"].(string)
		if m := boundAddrRE.FindStringSubmatch(msg); m != nil {
			if ev["event"] != "log" {
				t.Errorf("the bound-address announcement is a %v event, want a log", ev["event"])
			}
			// Drain the rest in the background so the process is
			// never blocked on a full pipe.
			go func() {
				for sc.Scan() {
					sink.WriteString(sc.Text())
					sink.WriteString("\n")
				}
			}()
			return m[1], m[2]
		}
	}
	t.Fatalf("the webhook source never announced a bound address; diagnostics:\n%s", sink.String())
	return "", ""
}

// TestWebhookPostIsMatchedAndTheBoundPortIsAnnounced is the push source's
// whole contract in one run: a port of zero is announced, a POST to the path
// is matched with its body as the payload, and the wait exits 0.
func TestWebhookPostIsMatchedAndTheBoundPortIsAnnounced(t *testing.T) {
	t.Parallel()
	cmd := cli(t, "wait", "webhook", "--listen", "127.0.0.1:0", "--path", "/hook",
		"--jq", ".ok == true", "--timeout", "30s")
	var out, errb strings.Builder
	cmd.Stdout = &out
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	addr, path := awaitBoundAddr(t, stderr, &errb)
	if path != "/hook" {
		t.Errorf("announced path %q, want %q", path, "/hook")
	}

	resp, err := http.Post("http://"+addr+path, "application/json", strings.NewReader(`{"ok":true}`))
	if err != nil {
		t.Fatalf("post to the webhook: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the webhook answered %d, want 200: a sender must not be left waiting", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}

	evs := events(t, res.stdout)
	m, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event:\n%s", res.stdout)
	}
	if m["source"] != "webhook" {
		t.Errorf("source = %v, want webhook", m["source"])
	}
	payload, _ := m["payload"].(map[string]any)
	if payload["ok"] != true {
		t.Errorf("payload = %v, want the posted body", m["payload"])
	}
}

// TestWebhookRejectsAMismatchedSignatureInsteadOfMatching is the security
// half: a body whose signature does not verify is a diagnostic and a 401, and
// the wait is still waiting afterwards — a forged delivery must never be able
// to end somebody's wait.
func TestWebhookRejectsAMismatchedSignatureInsteadOfMatching(t *testing.T) {
	t.Parallel()
	cmd := cli(t, "wait", "webhook", "--listen", "127.0.0.1:0",
		"--hmac-secret", "literal:s3cret", "--timeout", "8s")
	var out, errb strings.Builder
	cmd.Stdout = &out
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	addr, path := awaitBoundAddr(t, stderr, &errb)
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(`{"ok":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post to the webhook: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a forged signature was answered %d, want 401", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// Nothing matched, so the wait runs out its timeout: exit 124.
	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if res.code != 124 {
		t.Fatalf("exit code = %d, want 124: a forged delivery must not satisfy a wait\nstdout:\n%s\nstderr:\n%s",
			res.code, res.stdout, res.stderr)
	}
	if strings.Contains(res.stdout, `"event":"match"`) {
		t.Errorf("a forged delivery produced a match event:\n%s", res.stdout)
	}
	if strings.Contains(res.stdout+res.stderr, "s3cret") {
		t.Error("the shared secret appeared in the output")
	}
	if !strings.Contains(res.stderr, "signature") {
		t.Errorf("nothing on the diagnostic stream says a signature was rejected:\n%s", res.stderr)
	}
}

// TestAbsenceExitsZeroWhenNothingMatches is the dead man's switch through the
// CLI: the silence is the awaited event, so `wait` succeeds on it.
func TestAbsenceExitsZeroWhenNothingMatches(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "heartbeat.log")
	writeFile(t, path, "")

	res := runCLI(t, "wait", "file", "--path", path, "--regex", "beat",
		"--absent", "--window", "1s", "--timeout", "30s")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}

	evs := events(t, res.stdout)
	m, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event:\n%s", res.stdout)
	}
	extracted, _ := m["extracted"].(map[string]any)
	if extracted["absence"] != "true" {
		t.Errorf("extracted = %v, want absence:true", extracted)
	}
	if extracted["window"] != "1s" {
		t.Errorf("extracted.window = %v, want 1s", extracted["window"])
	}
	if extracted["last_match"] != "null" {
		t.Errorf("extracted.last_match = %v, want \"null\": nothing ever matched", extracted["last_match"])
	}
	done := lastDone(t, evs)
	if done["reason"] != "absent" {
		t.Errorf("done reason = %v, want absent", done["reason"])
	}
}

// TestAHeartbeatKeepsTheAbsenceFromFiring is the other side of it: a line that
// arrives inside the window resets it, so the wait times out instead of
// declaring a silence that did not happen.
func TestAHeartbeatKeepsTheAbsenceFromFiring(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "heartbeat.log")
	writeFile(t, path, "")

	// The margins are deliberately wide. This test is about the reset
	// happening at all, not about its precision — the precise arithmetic is
	// pinned deterministically by the engine's fake-clock test — so the
	// window is an order of magnitude longer than the beat cadence. A
	// loaded CI runner can stall a process for a second or two; it would
	// have to stall for ten to make this fail.
	cmd := cli(t, "wait", "file", "--path", path, "--regex", "beat",
		"--absent", "--window", "10s", "--timeout", "12s")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Beat steadily for longer than one window, so the only way the run
	// can report an absence is by ignoring the beats.
	stop := time.After(11500 * time.Millisecond)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
beating:
	for {
		select {
		case <-stop:
			break beating
		case <-ticker.C:
			appendLines(path, "beat")
		}
	}

	res := reap(t, cmd)
	res.stdout, res.stderr = out.String(), errb.String()
	if strings.Contains(res.stdout, `"absence":"true"`) {
		t.Errorf("an absence fired while the heartbeat was arriving:\n%s", res.stdout)
	}
	if res.code != 124 {
		t.Errorf("exit code = %d, want 124 (the timeout, not an absence)\nstdout:\n%s", res.code, res.stdout)
	}
}

// TestMinCountFiresOnTheNthMatchInsideTheWindow is the rate mode through the
// CLI: the matches below the threshold are reported, and the one that
// completes the count carries the aggregate and ends the wait.
func TestMinCountFiresOnTheNthMatchInsideTheWindow(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "errors.log")
	writeFile(t, path, "ERROR one\nERROR two\nERROR three\n")

	res := runCLI(t, "wait", "file", "--path", path, "--from-start", "--regex", "ERROR",
		"--min-count", "3", "--window", "10m", "--timeout", "20s")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}

	var matches []map[string]any
	for _, ev := range events(t, res.stdout) {
		if ev["event"] == "match" {
			matches = append(matches, ev)
		}
	}
	if len(matches) != 3 {
		t.Fatalf("got %d match events, want 3\nstdout:\n%s", len(matches), res.stdout)
	}
	for i, m := range matches[:2] {
		if ex, _ := m["extracted"].(map[string]any); ex["count"] != nil {
			t.Errorf("match %d carries a count before the threshold was reached: %v", i, ex)
		}
	}
	ex, _ := matches[2]["extracted"].(map[string]any)
	if ex["count"] != "3" {
		t.Errorf("extracted.count = %v, want \"3\"", ex["count"])
	}
	if ex["window"] != "10m0s" {
		t.Errorf("extracted.window = %v, want \"10m0s\"", ex["window"])
	}
}

// TestPGListenRefusesALiteralDSNBeforeDialing proves the credential rule is
// enforced where it must be — before anything connects — so a password in a
// command line is a usage error rather than a working configuration.
func TestPGListenRefusesALiteralDSNBeforeDialing(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "pg", "--dsn", "postgres://user:hunter2@localhost/db", "--listen", "deploys")
	if res.code != 2 {
		t.Fatalf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "by reference only") {
		t.Errorf("the error does not explain the rule:\n%s", res.stderr)
	}
	if strings.Contains(res.stdout+res.stderr, "hunter2") {
		t.Error("the refused DSN's password was echoed back")
	}
}

// TestPGListenStartsAndRetriesWithoutADatabase pins what a push source does
// when the thing it pushes from is not there: a connection failure is
// retryable, so the run reports the retry on the diagnostic stream and keeps
// trying rather than dying — which is what makes a database restart survivable.
func TestPGListenStartsAndRetriesWithoutADatabase(t *testing.T) {
	t.Parallel()
	// Port 1 is not a PostgreSQL server on any machine this runs on. The
	// variable is set on the child's environment rather than with
	// t.Setenv, which a parallel test may not use.
	cmd := cli(t, "wait", "pg", "--dsn", "env:MONITAURUS_TEST_DSN", "--listen", "deploys", "--timeout", "3s")
	cmd.Env = append(cmd.Env, "MONITAURUS_TEST_DSN=postgres://postgres@127.0.0.1:1/postgres")
	res := waitFor(t, cmd)

	if res.code != 124 {
		t.Fatalf("exit code = %d, want 124 (still trying when the timeout landed)\nstdout:\n%s\nstderr:\n%s",
			res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "retrying in") {
		t.Errorf("nothing on the diagnostic stream reports a retry:\n%s", res.stderr)
	}
	if strings.Contains(res.stdout, `"event":"match"`) {
		t.Errorf("a source that never connected produced a match:\n%s", res.stdout)
	}
}

// TestSkillDocumentsTheVigilanceModes keeps the agent guide honest about the
// surface it is a guide to: an agent that cannot find --absent or --min-count
// in the skill will go back to writing a polling loop.
func TestSkillDocumentsTheVigilanceModes(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "skill")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0", res.code)
	}
	for _, want := range []string{"--absent", "--min-count", "--window", "wait webhook", "wait pg"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("the agent guide never mentions %q", want)
		}
	}
}

// TestReadmeSourceTableCoversThePushSources is the documentation's half of the
// source registry: a source the binary has and the README does not is a source
// nobody will find.
func TestReadmeSourceTableCoversThePushSources(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	for _, name := range []string{"pg", "webhook"} {
		if !strings.Contains(string(raw), "| `"+name+"` |") {
			t.Errorf("the README's source table has no row for %q", name)
		}
	}
}

// postJSON posts a body and insists on the immediate 200 the webhook source
// promises, so a test never mistakes a slow reply for a rejected one.
func postJSON(t *testing.T, url, body string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post to %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the webhook answered %d, want 200", resp.StatusCode)
	}
}
