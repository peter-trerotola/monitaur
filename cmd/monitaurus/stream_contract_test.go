package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The item-streaming and prove flags, exercised through the real binary. The
// engine's own tests cover the semantics; these cover the contract a caller
// sees: that the flags exist, are routed to the right condition, are refused
// where they make no sense, and produce the documented fields and exit codes.

// script writes a growing-page script for the exec source: a shell script
// that prints a different page on each of its first calls, driven by a counter
// file. It is the cheapest honest stand-in for a polled source that
// accumulates.
func growingScript(t *testing.T, dir string, pages ...string) string {
	t.Helper()
	path := filepath.Join(dir, "poll.sh")
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\n")
	sb.WriteString("n=0\n")
	sb.WriteString("[ -f " + filepath.Join(dir, "n") + " ] && n=$(cat " + filepath.Join(dir, "n") + ")\n")
	sb.WriteString("echo $((n + 1)) > " + filepath.Join(dir, "n") + "\n")
	sb.WriteString("case $n in\n")
	for i, page := range pages {
		sb.WriteString(itoaContract(i) + ") cat <<'JSON'\n" + page + "\nJSON\n;;\n")
	}
	sb.WriteString("*) cat <<'JSON'\n" + pages[len(pages)-1] + "\nJSON\n;;\n")
	sb.WriteString("esac\n")
	if err := os.WriteFile(path, []byte(sb.String()), 0o700); err != nil { //nolint:gosec // a test fixture that must be executable
		t.Fatalf("write poll script: %v", err)
	}
	return path
}

func itoaContract(n int) string { return string(rune('0' + n)) }

// requireShell skips a test whose fixture is a `#!/bin/sh` script. Windows can
// execute neither it nor the `true` the simpler cases lean on, and the flag
// surface itself is covered there by the tests that never start a source.
func requireShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is a POSIX shell script")
	}
}

// TestEmitNewBaselinesThenReportsOnlyNewItems is the end-to-end shape of the
// whole feature, over the exec source: the first poll is a baseline reported
// on stderr, and the one new item is a match carrying item_key and cursor.
func TestEmitNewBaselinesThenReportsOnlyNewItems(t *testing.T) {
	t.Parallel()
	requireShell(t)
	dir := t.TempDir()
	script := growingScript(t, dir,
		`{"messages":[{"id":"m1","at":"2026-01-01T00:00:01Z"}]}`,
		`{"messages":[{"id":"m1","at":"2026-01-01T00:00:01Z"},{"id":"m2","at":"2026-01-01T00:00:02Z"}]}`,
	)

	res := runCLI(t, "wait", "exec", "--cmd", script,
		"--items", ".messages[]", "--key", ".id", "--cursor", ".at",
		"--emit", "new", "--interval", "200ms", "--timeout", "20s")

	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	match, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event:\n%s", res.stdout)
	}
	if got := match["item_key"]; got != "m2" {
		t.Errorf("item_key = %v, want m2: the baselined item must not be reported", got)
	}
	if got := match["cursor"]; got != "2026-01-01T00:00:02Z" {
		t.Errorf("cursor = %v, want the item's own", got)
	}
	// The payload is the item, not the page.
	payload, _ := json.Marshal(match["payload"])
	if strings.Contains(string(payload), "messages") {
		t.Errorf("payload is the whole page: %s", payload)
	}
	// The baseline is announced on stderr, so "skipped the backlog" is
	// never confused with "nothing happened".
	if !strings.Contains(res.stderr, `"baseline_items":"1"`) {
		t.Errorf("stderr does not report the baseline:\n%s", res.stderr)
	}
}

// TestEmitNewExcusesTheMatcherRequirement: with emit new, the item being new
// *is* the event, so a matcher is optional on a polling source.
func TestEmitNewExcusesTheMatcherRequirement(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "exec", "--cmd", "echo hi", "--emit", "new", "--timeout", "1ms")
	if res.code == 2 {
		t.Errorf("emit new still demanded a matcher:\n%s", res.stderr)
	}
}

// TestEmitNewRejectedOnADiscreteSource: a source whose observation is already
// the event has nothing to split, and says so rather than ignoring the flag.
func TestEmitNewRejectedOnADiscreteSource(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "file", "--path", t.TempDir(), "--emit", "new", "--timeout", "1s")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2", res.code)
	}
	if !strings.Contains(res.stderr, "emit") || !strings.Contains(res.stderr, "file") {
		t.Errorf("stderr does not name the flag and the source:\n%s", res.stderr)
	}
}

// TestEmitRejectsAnUnknownMode keeps the enum closed.
func TestEmitRejectsAnUnknownMode(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "exec", "--cmd", "true", "--jq", ".", "--emit", "newish", "--timeout", "1s")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2", res.code)
	}
	for _, want := range []string{"emit", "all", "new"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr does not mention %q:\n%s", want, res.stderr)
		}
	}
}

// TestStreamFlagsRejectABadExpression proves the jq programs are compiled
// before anything is observed, like every other matcher.
func TestStreamFlagsRejectABadExpression(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--items", "--key", "--cursor", "--fingerprint"} {
		res := runCLI(t, "wait", "exec", "--cmd", "true", "--jq", ".",
			flag, ".messages[", "--timeout", "1s")
		if res.code != 2 {
			t.Errorf("%s with a broken expression exited %d, want 2\n%s", flag, res.code, res.stderr)
		}
		if !strings.Contains(res.stderr, strings.TrimPrefix(flag, "--")) {
			t.Errorf("stderr does not name %s:\n%s", flag, res.stderr)
		}
	}
}

// TestFingerprintCountsRecurrencesAndFiresOnTheThird is the escalation
// contract: the same output, polled repeatedly, becomes a waitable event.
func TestFingerprintCountsRecurrencesAndFiresOnTheThird(t *testing.T) {
	t.Parallel()
	requireShell(t)
	// The same output every tick: the recurrence, not the content, is what
	// the wait is for.
	script := growingScript(t, t.TempDir(), `{"text":"disk full"}`)
	res := runCLI(t, "wait", "exec", "--cmd", script,
		"--fingerprint", ".text", "--jq", ".seen_count >= 3",
		"--interval", "200ms", "--timeout", "20s")

	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	match, ok := find(events(t, res.stdout), "match")
	if !ok {
		t.Fatalf("no match event:\n%s", res.stdout)
	}
	extracted, _ := match["extracted"].(map[string]any)
	if got := extracted["seen_count"]; got != "3" {
		t.Errorf("seen_count = %v, want \"3\"", got)
	}
	if extracted["fingerprint"] == nil {
		t.Errorf("no fingerprint on the match: %v", extracted)
	}
}

// TestFingerprintCapNeedsFingerprint: a cap with nothing to bound is a
// mistake worth naming.
func TestFingerprintCapNeedsFingerprint(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "exec", "--cmd", "true", "--jq", ".",
		"--fingerprint-cap", "5", "--timeout", "1s")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2", res.code)
	}
	if !strings.Contains(res.stderr, "fingerprint") {
		t.Errorf("stderr does not name the flag:\n%s", res.stderr)
	}
}

// --- --prove ---------------------------------------------------------------

// TestProveRefusesToStartOnAnUnmatchedSample is the mechanism's whole point:
// nothing is observed, and the exit code is a usage error.
func TestProveRefusesToStartOnAnUnmatchedSample(t *testing.T) {
	t.Parallel()
	sample := filepath.Join(t.TempDir(), "sample.json")
	writeFile(t, sample, `{"state":"running"}`)

	res := runCLI(t, "wait", "exec", "--cmd", "echo nothing",
		"--jq", `.state == "done"`, "--prove", sample, "--timeout", "30m")

	if res.code != 2 {
		t.Fatalf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
	}
	if res.stdout != "" {
		t.Errorf("a refused run wrote to stdout, so something was observed:\n%s", res.stdout)
	}
	for _, want := range []string{"--prove", "did not match", "monitaurus match"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, res.stderr)
		}
	}
}

// TestProveStartsWhenTheSampleMatches: a proven filter is armed as usual.
func TestProveStartsWhenTheSampleMatches(t *testing.T) {
	t.Parallel()
	requireShell(t)
	sample := filepath.Join(t.TempDir(), "sample.json")
	writeFile(t, sample, `{"state":"done"}`)

	script := growingScript(t, t.TempDir(), `{"state":"done"}`)
	res := runCLI(t, "wait", "exec", "--cmd", script,
		"--jq", `.state == "done"`, "--prove", sample,
		"--interval", "200ms", "--timeout", "20s")

	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if _, ok := find(events(t, res.stdout), "match"); !ok {
		t.Errorf("no match event:\n%s", res.stdout)
	}
}

// TestProveAcceptsAnItemShapedSample: a sample may be one item rather than the
// page it would arrive in, because that is what people save.
func TestProveAcceptsAnItemShapedSample(t *testing.T) {
	t.Parallel()
	sample := filepath.Join(t.TempDir(), "sample.json")
	writeFile(t, sample, `{"id":"m1","text":"ship it"}`)

	res := runCLI(t, "wait", "exec", "--cmd", "true",
		"--items", ".messages[]", "--key", ".id", "--emit", "new",
		"--jq", `.text | test("ship")`, "--prove", sample, "--timeout", "1ms")

	if res.code == 2 {
		t.Errorf("an item-shaped sample was refused:\n%s", res.stderr)
	}
}

// TestProveNeedsAMatcher: --prove with nothing to prove is a mistake, not a
// silent no-op.
func TestProveNeedsAMatcher(t *testing.T) {
	t.Parallel()
	sample := filepath.Join(t.TempDir(), "sample.json")
	writeFile(t, sample, `{}`)

	res := runCLI(t, "wait", "exec", "--cmd", "true", "--emit", "new",
		"--prove", sample, "--timeout", "1s")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2\n%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "nothing to prove") {
		t.Errorf("stderr does not explain itself:\n%s", res.stderr)
	}
}

// TestProveReportsAMissingSample: the usual file error, named as such.
func TestProveReportsAMissingSample(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "wait", "exec", "--cmd", "true", "--jq", ".",
		"--prove", filepath.Join(t.TempDir(), "absent.json"), "--timeout", "1s")
	if res.code != 2 {
		t.Errorf("exit code = %d, want 2", res.code)
	}
	if !strings.Contains(res.stderr, "--prove") {
		t.Errorf("stderr does not name the flag:\n%s", res.stderr)
	}
}

// TestProveNeedsANameForAMultiConditionRun: one sample cannot prove several
// filters, and guessing which one it is for would be worse than asking.
func TestProveNeedsANameForAMultiConditionRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "run.yaml")
	writeFile(t, cfgPath, `version: 1
conditions:
  one:
    source: exec
    cmd: true
    jq: .a
  two:
    source: exec
    cmd: true
    jq: .b
`)
	sample := filepath.Join(dir, "sample.json")
	writeFile(t, sample, `{"a":true}`)

	res := runCLI(t, "wait", "-c", cfgPath, "--prove", sample, "--timeout", "1s")
	if res.code != 2 {
		t.Fatalf("exit code = %d, want 2\n%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "--name") {
		t.Errorf("stderr does not suggest --name:\n%s", res.stderr)
	}

	// With --name it proves exactly that condition's filter.
	res = runCLI(t, "wait", "-c", cfgPath, "--prove", sample, "--name", "two", "--timeout", "1s")
	if res.code != 2 || !strings.Contains(res.stderr, `"two"`) {
		t.Errorf("--name two should have failed on condition two:\nexit %d\n%s", res.code, res.stderr)
	}
}
