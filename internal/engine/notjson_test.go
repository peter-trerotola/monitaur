package engine_test

import (
	"strings"
	"testing"

	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/match"
)

// These pin the second half of the reported defect: a `--jq` matcher pointed
// at a command that prints a raw string logged one decode error per tick and
// then timed out. A timeout is indistinguishable from "the event never
// happened", so a broken monitor looked like a quiet one. The trap must say
// what is wrong once, loudly and specifically, and must end the run when the
// mismatch is provably permanent.

// jqMatcher compiles one jq expression, which can only ever decide about JSON.
func jqMatcher(t *testing.T, expr string) match.Matcher {
	t.Helper()
	m, err := match.CompileJQ(match.JQSpec{Expr: expr})
	if err != nil {
		t.Fatalf("compile jq %q: %v", expr, err)
	}
	return m
}

// regexMatcher compiles one regex, which decides about any bytes at all and so
// does not require JSON.
func regexMatcher(t *testing.T, expr string) match.Matcher {
	t.Helper()
	m, err := match.CompileRegex(match.RegexSpec{Pattern: expr})
	if err != nil {
		t.Fatalf("compile regex %q: %v", expr, err)
	}
	return m
}

// rawString is what `gh pr view 340 --json headRefOid --jq .headRefOid`
// prints: a bare SHA, with no JSON around it.
const rawString = "ad941ee7c0de4c0b9e2f1a3b5c7d9e0f12345678"

// TestNonJSONBodyIsReportedOnceAndLoudly checks the first occurrence carries
// the whole diagnosis — the offending byte, the likely cause and the fix — and
// that the ticks after it add nothing, so a long run is not buried in repeats.
func TestNonJSONBodyIsReportedOnceAndLoudly(t *testing.T) {
	sr := &streamRun{
		stream: newStream(t, "", "", "", engine.EmitAll),
		bodies: []string{rawString, rawString, rawString},
		count:  maxTestCount,
		// A second matcher that does not need JSON keeps the run alive,
		// so the test observes the once-only behaviour rather than the
		// fatal exit.
		matchers: []match.Matcher{
			jqMatcher(t, `.headRefOid != "old"`),
			regexMatcher(t, "ad941ee7"),
		},
	}
	_, _, diags := sr.run(t)

	logs := only(diags, event.KindLog)
	if len(logs) != 1 {
		t.Fatalf("want exactly one non-JSON diagnostic for three bad bodies, got %d:\n%s",
			len(logs), sr.diag.String())
	}
	for _, want := range []string{
		"body is not JSON",
		"first byte 'a' at offset 0",
		"--cmd may print a raw string",
		"--jq cannot match until then",
		"gh pr view 1 --json headRefOid",
	} {
		if !strings.Contains(logs[0].Message, want) {
			t.Errorf("the diagnostic does not say %q:\n%s", want, logs[0].Message)
		}
	}
}

// TestAllJSONMatchersFailFatallyOnRepeatedNonJSON is the exit-fatal rule: when
// every matcher needs JSON and the source keeps producing something else, the
// condition cannot match, and continuing to wait only spends wall-clock time
// on an event that cannot be recognised.
func TestAllJSONMatchersFailFatallyOnRepeatedNonJSON(t *testing.T) {
	bodies := make([]string, engine.NonJSONFatalAfter)
	for i := range bodies {
		bodies[i] = rawString
	}
	sr := &streamRun{
		stream:   newStream(t, "", "", "", engine.EmitAll),
		bodies:   bodies,
		count:    maxTestCount,
		matchers: []match.Matcher{jqMatcher(t, `.headRefOid != "old"`)},
	}
	res, _, diags := sr.run(t)

	if res.ExitCode != engine.ExitSourceFatal {
		t.Errorf("exit code = %d, want %d (the shape can never match)",
			res.ExitCode, engine.ExitSourceFatal)
	}
	if !strings.Contains(res.Reason, "can never match") {
		t.Errorf("the reason does not explain the refusal: %q", res.Reason)
	}
	// The loud explanation is still given: the fatal error is the second
	// thing the operator reads, not the first.
	if len(only(diags, event.KindLog)) != 1 {
		t.Errorf("want the explanation logged once before the fatal exit:\n%s", sr.diag.String())
	}
}

// TestNonJSONIsNotFatalWhenAMatcherCanStillDecide keeps the rule honest: a
// condition carrying one matcher that reads raw bytes may legitimately see a
// non-JSON body forever, so the undecidable jq matcher is a non-decision about
// that body and not a reason to end the run.
func TestNonJSONIsNotFatalWhenAMatcherCanStillDecide(t *testing.T) {
	bodies := make([]string, engine.NonJSONFatalAfter+2)
	for i := range bodies {
		bodies[i] = rawString
	}
	sr := &streamRun{
		stream: newStream(t, "", "", "", engine.EmitAll),
		bodies: bodies,
		count:  maxTestCount,
		matchers: []match.Matcher{
			jqMatcher(t, `.headRefOid != "old"`),
			regexMatcher(t, "ad941ee7"),
		},
	}
	res, _, _ := sr.run(t)

	if res.ExitCode == engine.ExitSourceFatal {
		t.Errorf("a condition with a matcher that reads raw bytes must not exit %d",
			engine.ExitSourceFatal)
	}
}

// TestAGoodBodyClearsTheNonJSONStreak checks the streak counts *consecutive*
// failures: a source that hiccups once and recovers must not be killed by a
// later, unrelated hiccup.
func TestAGoodBodyClearsTheNonJSONStreak(t *testing.T) {
	sr := &streamRun{
		stream: newStream(t, "", "", "", engine.EmitAll),
		bodies: []string{
			rawString, rawString,
			`{"headRefOid":"ad941ee7"}`,
			rawString, rawString,
		},
		count:    maxTestCount,
		matchers: []match.Matcher{jqMatcher(t, `.headRefOid == "nothing"`)},
	}
	res, _, _ := sr.run(t)

	if res.ExitCode == engine.ExitSourceFatal {
		t.Errorf("two bad bodies either side of a good one must not be fatal, got exit %d",
			res.ExitCode)
	}
}
