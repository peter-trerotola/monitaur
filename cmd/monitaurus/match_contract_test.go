package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// The `match` contract: one NDJSON verdict on stdout, and an exit code that is
// the answer. Every test here drives the real binary with a piped sample,
// because that is how a caller uses it — `curl … | monitaurus match --jq …` —
// and the exit code is a property of the process, not of a function.

// verdict is the single line `match` writes.
type verdict struct {
	Matched   bool              `json:"matched"`
	Extracted map[string]string `json:"extracted"`
	Error     string            `json:"error"`
}

// matchCLI runs `monitaurus match` with sample on stdin and parses the
// verdict. It asserts the shape of the output — exactly one line, valid JSON —
// for every case, since a second line or a bare word on stdout would break
// any consumer regardless of what the verdict said.
func matchCLI(t *testing.T, sample string, args ...string) (verdict, result) {
	t.Helper()
	cmd := cli(t, append([]string{"match"}, args...)...)
	cmd.Stdin = strings.NewReader(sample)
	res := waitFor(t, cmd)

	lines := nonEmptyLines(res.stdout)
	if len(lines) != 1 {
		t.Fatalf("stdout carried %d lines, want exactly one verdict\nstdout:\n%s\nstderr:\n%s",
			len(lines), res.stdout, res.stderr)
	}
	var v verdict
	if err := json.Unmarshal([]byte(lines[0]), &v); err != nil {
		t.Fatalf("the verdict is not JSON: %v\nline: %s", err, lines[0])
	}
	return v, res
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestMatchExitsZeroOnAMatchedSample(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		sample string
		args   []string
	}{
		{
			name:   "jq over a JSON sample",
			sample: `{"state":"done","version":"1.4.2"}`,
			args:   []string{"--jq", `.state == "done"`},
		},
		{
			name:   "regex over text",
			sample: "boot ok\nERROR connection pool exhausted\n",
			args:   []string{"--regex", "ERROR|panic"},
		},
		{
			name:   "a CSS selector over HTML",
			sample: `<html><body><div class="status">healthy</div></body></html>`,
			args:   []string{"--css", "div.status"},
		},
		{
			name:   "jsonpath over a JSON sample",
			sample: `{"runs":[{"conclusion":"success"}]}`,
			args:   []string{"--jsonpath", "$.runs[0].conclusion"},
		},
		{
			name:   "a glob over the target",
			sample: "",
			args:   []string{"--glob", "**/*.log", "--target", "/var/log/app/app.log"},
		},
		{
			name:   "a status from --meta",
			sample: `{"status":"healthy"}`,
			args:   []string{"--status", "2xx", "--meta", "status=200"},
		},
		{
			name:   "an exit code from --meta",
			sample: "",
			args:   []string{"--status", "0", "--meta", "exit_code=0"},
		},
		{
			name:   "no matcher at all matches anything",
			sample: "whatever",
			args:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, res := matchCLI(t, tc.sample, tc.args...)
			if res.code != 0 {
				t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s",
					res.code, res.stdout, res.stderr)
			}
			if !v.Matched {
				t.Errorf("matched = false, want true (%s)", res.stdout)
			}
			if v.Error != "" {
				t.Errorf("the verdict carries an error: %s", v.Error)
			}
		})
	}
}

func TestMatchExitsOneWhenTheSampleDoesNotMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		sample string
		args   []string
	}{
		{"jq says false", `{"state":"running"}`, []string{"--jq", `.state == "done"`}},
		{"the regex is absent", "all quiet\n", []string{"--regex", "ERROR"}},
		{"the status is wrong", "", []string{"--status", "2xx", "--meta", "status=503"}},
		{"the glob does not fit", "", []string{"--glob", "**/*.log", "--target", "/etc/hosts"}},
		{"one of two matchers fails", `{"state":"done"}`, []string{"--jq", `.state == "done"`, "--regex", "nowhere"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, res := matchCLI(t, tc.sample, tc.args...)
			if res.code != 1 {
				t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s",
					res.code, res.stdout, res.stderr)
			}
			if v.Matched {
				t.Error("matched = true on a sample that should not match")
			}
			// "No" is a complete answer; there is nothing to extract
			// from an observation that was not matched.
			if len(v.Extracted) != 0 {
				t.Errorf("a non-match carries extracted fields: %v", v.Extracted)
			}
		})
	}
}

// TestMatchNegateFlipsTheVerdict covers both directions with the same sample
// and the same pattern, so the test cannot pass by accident.
func TestMatchNegateFlipsTheVerdict(t *testing.T) {
	t.Parallel()
	const sample = `{"state":"running"}`
	const expr = `.state == "done"`

	if _, res := matchCLI(t, sample, "--jq", expr); res.code != 1 {
		t.Fatalf("without --negate: exit %d, want 1", res.code)
	}
	v, res := matchCLI(t, sample, "--jq", expr, "--negate")
	if res.code != 0 {
		t.Fatalf("with --negate: exit %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	if !v.Matched {
		t.Error("--negate did not flip the verdict")
	}
}

func TestMatchReportsExtractedFields(t *testing.T) {
	t.Parallel()
	v, res := matchCLI(t,
		`{"deploy":{"id":"d-4821","version":"1.4.2"}}`,
		"--jq", `.deploy.id != null`,
		"--extract", "id=.deploy.id",
		"--extract", "version=.deploy.version",
	)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	want := map[string]string{"id": "d-4821", "version": "1.4.2"}
	for k, v2 := range want {
		if got := v.Extracted[k]; got != v2 {
			t.Errorf("extracted[%q] = %q, want %q (all: %v)", k, got, v2, v.Extracted)
		}
	}
}

// TestMatchOmitsExtractedWhenEmpty pins the one optional field: a verdict with
// nothing extracted must not carry an empty object, so a consumer can test for
// the key's presence.
func TestMatchOmitsExtractedWhenEmpty(t *testing.T) {
	t.Parallel()
	_, res := matchCLI(t, "ERROR here", "--regex", "ERROR")
	if strings.Contains(res.stdout, "extracted") {
		t.Errorf("a verdict with nothing extracted still carries the key:\n%s", res.stdout)
	}
}

func TestMatchReadsASampleFromAFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sample.json")
	writeFile(t, path, `{"state":"done"}`)

	// Stdin is deliberately left attached and contradictory: --input must
	// win rather than merge.
	cmd := cli(t, "match", "--input", path, "--jq", `.state == "done"`)
	cmd.Stdin = strings.NewReader(`{"state":"running"}`)
	res := waitFor(t, cmd)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
}

func TestMatchUsesAConfigConditionsMatcherSet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "ci.yaml")
	writeFile(t, path, `conditions:
  checks-green:
    source: exec
    cmd: gh pr checks 42 --json state
    jq: 'all(.[]; .state == "SUCCESS")'
    extract:
      first: '.[0].state'
  log-broke:
    source: file
    path: ./build.log
    regex: '(?i)\bFAILED\b'
`)

	t.Run("the condition that matches", func(t *testing.T) {
		v, res := matchCLI(t, `[{"state":"SUCCESS"},{"state":"SUCCESS"}]`,
			"-c", path, "--name", "checks-green")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
		}
		if v.Extracted["first"] != "SUCCESS" {
			t.Errorf("extracted = %v, want first=SUCCESS", v.Extracted)
		}
	})

	t.Run("the same sample against the other condition", func(t *testing.T) {
		_, res := matchCLI(t, `[{"state":"SUCCESS"}]`, "-c", path, "--name", "log-broke")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout:\n%s", res.code, res.stdout)
		}
	})

	t.Run("a condition that does not exist", func(t *testing.T) {
		res := runMatchCLI(t, "", "-c", path, "--name", "nope")
		if res.code != 2 {
			t.Fatalf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
		}
		// The message has to name the conditions there are, or the
		// caller's next guess is as blind as the first.
		for _, want := range []string{"checks-green", "log-broke"} {
			if !strings.Contains(res.stderr, want) {
				t.Errorf("stderr does not list the condition %q:\n%s", want, res.stderr)
			}
		}
	})

	t.Run("-c without --name", func(t *testing.T) {
		if res := runMatchCLI(t, "", "-c", path); res.code != 2 {
			t.Fatalf("exit code = %d, want 2\nstderr:\n%s", res.code, res.stderr)
		}
	})

	t.Run("-c mixed with a matcher flag", func(t *testing.T) {
		res := runMatchCLI(t, "x", "-c", path, "--name", "checks-green", "--regex", "x")
		if res.code != 2 {
			t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
		}
	})
}

func TestMatchExitsTwoOnABadInvocation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		args     []string
		wantText string
	}{
		{"an uncompilable regex", []string{"--regex", "a(b"}, "regex"},
		{"an uncompilable jq program", []string{"--jq", ".foo |"}, "jq"},
		{"an invalid CSS selector", []string{"--css", "div[["}, "css"},
		{"an invalid JSONPath", []string{"--jsonpath", "$[["}, "jsonpath"},
		{"a nonsense status expectation", []string{"--status", "banana"}, "status"},
		{"a malformed --extract", []string{"--jq", ".", "--extract", "noequals"}, "extract"},
		{"a malformed --meta", []string{"--regex", "x", "--meta", "status"}, "meta"},
		{"an unreadable --input", []string{"--input", "/nonexistent/sample.json"}, "sample"},
		{"--name without -c", []string{"--name", "whatever"}, "-c"},
		{"an unknown flag", []string{"--bogus"}, "unknown flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runMatchCLI(t, "sample", tc.args...)
			if res.code != 2 {
				t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s",
					res.code, res.stdout, res.stderr)
			}
			// A compile failure must say which pattern is at fault;
			// exit 2 alone leaves the caller guessing.
			if !strings.Contains(res.stderr, tc.wantText) {
				t.Errorf("stderr does not mention %q:\n%s", tc.wantText, res.stderr)
			}
			if strings.TrimSpace(res.stdout) != "" {
				t.Errorf("a rejected invocation wrote to stdout:\n%s", res.stdout)
			}
		})
	}
}

// TestMatchReportsAMatcherRuntimeError covers the third verdict shape: the
// matchers compiled, but one of them could not reach a decision about this
// sample. The verdict still goes to stdout, so a consumer parsing the line
// learns why, and the human-facing half goes to stderr.
func TestMatchReportsAMatcherRuntimeError(t *testing.T) {
	t.Parallel()
	v, res := matchCLI(t, "this is not JSON at all", "--jq", ".state")
	if res.code == 0 {
		t.Fatalf("exit code = 0, want a failure\nstdout:\n%s", res.stdout)
	}
	if v.Matched {
		t.Error("matched = true despite a matcher error")
	}
	if v.Error == "" {
		t.Errorf("the verdict carries no error:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "matcher") {
		t.Errorf("stderr carries no diagnostic:\n%s", res.stderr)
	}
}

// runMatchCLI runs `monitaurus match` without insisting the output parse, for
// the cases where there is deliberately no verdict.
func runMatchCLI(t *testing.T, sample string, args ...string) result {
	t.Helper()
	cmd := cli(t, append([]string{"match"}, args...)...)
	cmd.Stdin = strings.NewReader(sample)
	return waitFor(t, cmd)
}

// The item-stream half of the contract. A sample shaped like the one a real
// user captured: a wrapped page of documents, each with an id and an ascending
// timestamp, which is what --items/--key/--cursor are for.
const itemSample = `{"documents":[
  {"id":"m1","update_time":"2026-12-13T00:00:01Z","text":"deploy started"},
  {"id":"m2","update_time":"2026-12-13T00:00:02Z","text":"deploy failed: pool exhausted"},
  {"id":"m3","update_time":"2026-12-13T00:00:03Z","text":"deploy started"}
]}`

// itemVerdict is a verdict about one item of a split sample. It is a separate
// struct from [verdict] so that a test can assert the item fields are absent
// from an unsplit invocation simply by using the other one.
type itemVerdict struct {
	Item      *int              `json:"item"`
	Key       string            `json:"key"`
	Cursor    string            `json:"cursor"`
	Dups      int               `json:"dups_collapsed"`
	State     string            `json:"state"`
	Note      string            `json:"note"`
	Matched   bool              `json:"matched"`
	Extracted map[string]string `json:"extracted"`
	Error     string            `json:"error"`
}

// matchItemsCLI runs `monitaurus match` over a split sample and parses every
// line. Unlike [matchCLI] it asserts no line count: how many verdicts a split
// sample produces is the thing under test.
func matchItemsCLI(t *testing.T, sample string, args ...string) ([]itemVerdict, result) {
	t.Helper()
	cmd := cli(t, append([]string{"match"}, args...)...)
	cmd.Stdin = strings.NewReader(sample)
	res := waitFor(t, cmd)

	var out []itemVerdict
	for _, line := range nonEmptyLines(res.stdout) {
		var v itemVerdict
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("a verdict is not JSON: %v\nline: %s", err, line)
		}
		out = append(out, v)
	}
	return out, res
}

// TestMatchEvaluatesTheMatchersOncePerItem is the core of item parity: the
// matchers decide about each item separately, and the verdict says which item
// they accepted. A filter proved against the whole page proves nothing about
// the items a run will actually hand the matchers.
func TestMatchEvaluatesTheMatchersOncePerItem(t *testing.T) {
	t.Parallel()
	vs, res := matchItemsCLI(t, itemSample,
		"--items", ".documents[]",
		"--jq", `.text | test("failed")`,
		"--extract", "id=.id",
	)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0 (one item matches)\nstdout:\n%s\nstderr:\n%s",
			res.code, res.stdout, res.stderr)
	}
	if len(vs) != 3 {
		t.Fatalf("got %d verdicts, want one per item\nstdout:\n%s", len(vs), res.stdout)
	}
	for i, v := range vs {
		if v.Item == nil || *v.Item != i {
			t.Errorf("verdict %d does not report its own item index: %+v", i, v)
		}
		if want := i == 1; v.Matched != want {
			t.Errorf("item %d: matched = %v, want %v", i, v.Matched, want)
		}
	}
	// The matched item must say which item it was, or "one of them matched"
	// is not actionable.
	if vs[1].Extracted["id"] != "m2" {
		t.Errorf("the matched item extracted %v, want id=m2", vs[1].Extracted)
	}
}

// TestMatchKeyCollapsesDuplicatesWithinOneSample pins what a --key can do to a
// single sample: two items with the same identity are one item, reported once,
// with the collapsed count surfaced the way the engine surfaces it.
func TestMatchKeyCollapsesDuplicatesWithinOneSample(t *testing.T) {
	t.Parallel()
	// .text repeats across m1 and m3, so a content-shaped key collapses
	// them; the discriminating key below must not.
	vs, res := matchItemsCLI(t, itemSample,
		"--items", ".documents[]",
		"--key", ".text",
		"--jq", `.text != ""`,
	)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	if len(vs) != 2 {
		t.Fatalf("got %d verdicts, want 2 after collapsing a duplicate\nstdout:\n%s", len(vs), res.stdout)
	}
	var collapsed int
	for _, v := range vs {
		collapsed += v.Dups
	}
	if collapsed != 1 {
		t.Errorf("dups_collapsed totals %d, want 1\nstdout:\n%s", collapsed, res.stdout)
	}

	t.Run("a discriminating key collapses nothing", func(t *testing.T) {
		vs, res := matchItemsCLI(t, itemSample,
			"--items", ".documents[]",
			"--key", `.id + "@" + .update_time`,
			"--jq", `.text != ""`,
		)
		if len(vs) != 3 {
			t.Fatalf("got %d verdicts, want 3\nstdout:\n%s", len(vs), res.stdout)
		}
		for _, v := range vs {
			if v.Dups != 0 {
				t.Errorf("a unique key still collapsed something: %+v", v)
			}
			if v.Key == "" {
				t.Errorf("a verdict does not report the key it was deduped by: %+v", v)
			}
		}
	})
}

// TestMatchEmitNewSaysItHoldsNoState covers the honest-stateless contract: the
// flag is accepted, nothing is dropped, the exit code is still matcher truth,
// and the difference between this answer and a live first poll is stated where
// it cannot be missed.
func TestMatchEmitNewSaysItHoldsNoState(t *testing.T) {
	t.Parallel()
	vs, res := matchItemsCLI(t, itemSample,
		"--items", ".documents[]",
		"--key", `.id + "@" + .update_time`,
		"--cursor", ".update_time",
		"--emit", "new",
		"--jq", `.text | test("deploy")`,
	)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0: the note is not an error\nstderr:\n%s", res.code, res.stderr)
	}
	if len(vs) != 3 {
		t.Fatalf("got %d verdicts, want 3: nothing may be silently dropped\nstdout:\n%s", len(vs), res.stdout)
	}
	for i, v := range vs {
		if v.State != "new" {
			t.Errorf("item %d: state = %q, want \"new\" with no stored cursor", i, v.State)
		}
	}
	// The note has to say the three things a caller would otherwise get
	// wrong: why everything is new, what a live first poll does instead, and
	// which flag simulates a resumed run.
	for _, want := range []string{"no delivery state", "BASELINES", "emits nothing", "--cursor-from"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("the stateless note does not mention %q:\n%s", want, res.stderr)
		}
	}
	// It is a note, not a verdict: stdout stays parseable.
	if strings.Contains(res.stdout, "NOTE") {
		t.Errorf("the note leaked onto stdout:\n%s", res.stdout)
	}

	t.Run("a non-matching sample still exits 1", func(t *testing.T) {
		_, res := matchItemsCLI(t, itemSample,
			"--items", ".documents[]", "--cursor", ".update_time", "--emit", "new",
			"--jq", `.text | test("nowhere")`,
		)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
		}
	})
}

// TestMatchCursorFromSimulatesAResumedRun is what makes a stateful new-only
// filter provable offline: items at or behind the stored mark are history, and
// only the ones beyond it would be delivered.
func TestMatchCursorFromSimulatesAResumedRun(t *testing.T) {
	t.Parallel()
	vs, res := matchItemsCLI(t, itemSample,
		"--items", ".documents[]",
		"--key", `.id + "@" + .update_time`,
		"--cursor", ".update_time",
		"--emit", "new",
		"--cursor-from", "2026-12-13T00:00:02Z",
		"--jq", `.text | test("deploy")`,
	)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	want := []string{"already-delivered", "already-delivered", "new"}
	if len(vs) != len(want) {
		t.Fatalf("got %d verdicts, want %d\nstdout:\n%s", len(vs), len(want), res.stdout)
	}
	for i, state := range want {
		if vs[i].State != state {
			t.Errorf("item %d (cursor %s): state = %q, want %q", i, vs[i].Cursor, vs[i].State, state)
		}
	}
	// A simulated mark that is ahead of everything leaves nothing to
	// deliver, which is a non-match however happily the matchers agreed.
	t.Run("a mark beyond every item delivers nothing", func(t *testing.T) {
		vs, res := matchItemsCLI(t, itemSample,
			"--items", ".documents[]", "--cursor", ".update_time", "--emit", "new",
			"--cursor-from", "2026-12-14T00:00:00Z", "--jq", `.text | test("deploy")`,
		)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1: every item is history\nstdout:\n%s", res.code, res.stdout)
		}
		for i, v := range vs {
			if v.State != "already-delivered" {
				t.Errorf("item %d: state = %q, want already-delivered", i, v.State)
			}
		}
	})

	// An integer cursor is the other obvious shape, and it must order
	// numerically: a mark of 9 leaves 10 to deliver, which a lexicographic
	// comparison would get backwards.
	t.Run("an integer cursor orders numerically", func(t *testing.T) {
		const seqSample = `{"documents":[{"id":"a","seq":9},{"id":"b","seq":10}]}`
		vs, res := matchItemsCLI(t, seqSample,
			"--items", ".documents[]", "--cursor", ".seq", "--emit", "new",
			"--cursor-from", "9", "--jq", ".id != null",
		)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0: seq 10 is beyond the mark\nstdout:\n%s", res.code, res.stdout)
		}
		if len(vs) != 2 {
			t.Fatalf("got %d verdicts, want 2\nstdout:\n%s", len(vs), res.stdout)
		}
		if vs[0].Cursor != "9" || vs[0].State != "already-delivered" {
			t.Errorf("seq 9 should be at the mark and so history: %+v", vs[0])
		}
		if vs[1].Cursor != "10" || vs[1].State != "new" {
			t.Errorf("seq 10 should be new; \"10\" < \"9\" only as text: %+v", vs[1])
		}
	})
}

// TestMatchCursorFromNeedsSomethingToCompareAgainst keeps the flag from being
// accepted where it would do nothing: a value that is silently ignored is the
// exact failure mode this command exists to catch.
func TestMatchCursorFromNeedsSomethingToCompareAgainst(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args []string
	}{
		{"without --emit new", []string{"--items", ".documents[]", "--cursor", ".update_time", "--cursor-from", "x"}},
		{"without --cursor", []string{"--items", ".documents[]", "--emit", "new", "--cursor-from", "x"}},
		{"an unknown --emit mode", []string{"--items", ".documents[]", "--emit", "newish"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runMatchCLI(t, itemSample, tc.args...)
			if res.code != 2 {
				t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
			}
		})
	}
}

// TestMatchWithoutStreamFlagsIsUnchanged is the patch-release guard: an
// invocation that asks for none of the new flags must produce exactly the bytes
// it produced before they existed, because other tools parse this line.
func TestMatchWithoutStreamFlagsIsUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		sample string
		args   []string
		want   string
	}{
		{"a bare match", `{"state":"done"}`, []string{"--jq", `.state == "done"`}, `{"matched":true}`},
		{"a non-match", `{"state":"running"}`, []string{"--jq", `.state == "done"`}, `{"matched":false}`},
		{
			"a match with extracted fields",
			`{"deploy":{"id":"d-4821"}}`,
			[]string{"--jq", ".deploy.id != null", "--extract", "id=.deploy.id"},
			`{"matched":true,"extracted":{"id":"d-4821"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runMatchCLI(t, tc.sample, tc.args...)
			if got := strings.TrimRight(res.stdout, "\n"); got != tc.want {
				t.Errorf("stdout changed shape:\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

// TestMatchStreamFlagsMirrorWait is the anti-drift check for the item surface,
// for the same reason [TestMatchFlagsMirrorWait] exists: a filter is only
// proved if the thing proving it splits the payload the way the run will.
func TestMatchStreamFlagsMirrorWait(t *testing.T) {
	t.Parallel()
	root := newRootCmd()
	waitCmd, _, err := root.Find([]string{"wait"})
	if err != nil {
		t.Fatalf("find wait: %v", err)
	}
	matchCmd, _, err := root.Find([]string{"match"})
	if err != nil {
		t.Fatalf("find match: %v", err)
	}
	for _, name := range streamFlagNames {
		w := waitCmd.PersistentFlags().Lookup(name)
		if w == nil {
			t.Fatalf("wait has no --%s; streamFlagNames is stale", name)
		}
		m := matchCmd.Flags().Lookup(name)
		if m == nil {
			t.Errorf("match has no --%s", name)
			continue
		}
		if m.Usage != w.Usage {
			t.Errorf("--%s is documented differently:\n  match: %s\n  wait:  %s", name, m.Usage, w.Usage)
		}
	}
	// --cursor-from is match's alone: a run reads its mark from its own
	// state store, and letting a flag invent one would skip items that were
	// never delivered.
	if waitCmd.PersistentFlags().Lookup("cursor-from") != nil {
		t.Error("wait advertises --cursor-from, which would fabricate delivery state")
	}
	if matchCmd.Flags().Lookup("cursor-from") == nil {
		t.Error("match has no --cursor-from")
	}
}

// TestMatchFlagsMirrorWait is the anti-drift check: every matcher flag `wait`
// takes must exist on `match` with the same shape, because the whole promise
// of the command is that a proved filter pastes into a wait unchanged.
func TestMatchFlagsMirrorWait(t *testing.T) {
	t.Parallel()
	root := newRootCmd()
	waitCmd, _, err := root.Find([]string{"wait"})
	if err != nil {
		t.Fatalf("find wait: %v", err)
	}
	matchCmd, _, err := root.Find([]string{"match"})
	if err != nil {
		t.Fatalf("find match: %v", err)
	}
	for _, name := range matcherFlagNames {
		w := waitCmd.PersistentFlags().Lookup(name)
		if w == nil {
			t.Fatalf("wait has no --%s; matcherFlagNames is stale", name)
		}
		m := matchCmd.Flags().Lookup(name)
		if m == nil {
			t.Errorf("match has no --%s", name)
			continue
		}
		if m.Value.Type() != w.Value.Type() {
			t.Errorf("--%s is %s on match and %s on wait", name, m.Value.Type(), w.Value.Type())
		}
		if m.Usage != w.Usage {
			t.Errorf("--%s is documented differently:\n  match: %s\n  wait:  %s", name, m.Usage, w.Usage)
		}
	}
}

// TestMatchHasNoRunFlags keeps the surface honest in the other direction: a
// command that observes nothing must not advertise a timeout or an interval,
// which would imply it waits.
func TestMatchHasNoRunFlags(t *testing.T) {
	t.Parallel()
	matchCmd, _, err := newRootCmd().Find([]string{"match"})
	if err != nil {
		t.Fatalf("find match: %v", err)
	}
	for _, name := range []string{"timeout", "interval", "count", "debounce", "resumable", "any", "all"} {
		if matchCmd.Flags().Lookup(name) != nil {
			t.Errorf("match advertises --%s, but it never waits", name)
		}
	}
}
