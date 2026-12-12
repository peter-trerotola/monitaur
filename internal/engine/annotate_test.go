package engine_test

import (
	"strings"
	"testing"

	"github.com/peter-trerotola/monitaurus/internal/engine"
	"github.com/peter-trerotola/monitaurus/internal/event"
	"github.com/peter-trerotola/monitaurus/internal/match"
)

// counting turns on recurrence counting over a stream. expr empty asks for the
// default basis, which is the item's key.
func counting(t *testing.T, s engine.Stream, expr string, cap int) engine.Stream {
	t.Helper()
	s.Annotate = true
	s.FingerprintCap = cap
	if expr != "" {
		prog, err := match.CompileProgram("fingerprint", expr)
		if err != nil {
			t.Fatalf("compile fingerprint %q: %v", expr, err)
		}
		s.Fingerprint = prog
	}
	return s
}

// seenOf lists the seen_count of each match event, which is what these tests
// are about.
func seenOf(evs []event.Event) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Extracted[engine.MetaSeenCount])
	}
	return out
}

// alert renders the recurring thing: the same error, over and over.
func alert(ts string) string {
	return `{"kind":"alert","text":"disk full","at":"` + ts + `"}`
}

// TestAnnotateCountsRecurrencesAcrossPolls is the plain case: the same thing
// keeps happening, and each report says how many times it has now happened.
func TestAnnotateCountsRecurrencesAcrossPolls(t *testing.T) {
	sr := &streamRun{
		stream: counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0),
		bodies: []string{alert("t1"), alert("t2"), alert("t3")},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(seenOf(matches), []string{"1", "2", "3"}) {
		t.Errorf("seen_count went %v, want 1, 2, 3", seenOf(matches))
	}
	fp := matches[0].Extracted[engine.MetaFingerprint]
	if fp == "" {
		t.Error("no fingerprint on the match event")
	}
	for _, ev := range matches {
		if got := ev.Extracted[engine.MetaFingerprint]; got != fp {
			t.Errorf("fingerprint changed between occurrences: %q then %q", fp, got)
		}
	}
}

// TestAnnotateCountIsVisibleToMatchers is what makes repetition waitable: the
// count is written into the item, so the matcher language already in use can
// select on it.
func TestAnnotateCountIsVisibleToMatchers(t *testing.T) {
	sr := &streamRun{
		stream: counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0),
		bodies: []string{alert("t1")},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if len(matches) != 1 {
		t.Fatalf("got %d matches, want 1", len(matches))
	}
	payload := string(matches[0].Payload)
	for _, want := range []string{`"seen_count":1`, `"fingerprint":`} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload does not carry %s, so a matcher could not read it:\n%s", want, payload)
		}
	}
	if !strings.Contains(payload, `"disk full"`) {
		t.Errorf("the annotation replaced the payload instead of adding to it:\n%s", payload)
	}
}

// TestAnnotateEscalationFiresOnTheFifthOccurrence is the marquee case: "wake
// me when this has happened five times". The first four occurrences are
// counted and pass silently; the fifth satisfies the wait.
func TestAnnotateEscalationFiresOnTheFifthOccurrence(t *testing.T) {
	escalate, err := match.Compile(match.Spec{Kind: match.KindJQ, Pattern: `.seen_count >= 5`})
	if err != nil {
		t.Fatalf("compile matcher: %v", err)
	}

	sr := &streamRun{
		stream:   counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0),
		bodies:   []string{alert("t1"), alert("t2"), alert("t3"), alert("t4"), alert("t5")},
		count:    1, // `wait`
		matchers: []match.Matcher{escalate},
	}
	res, matches, _ := sr.run(t)

	if res.ExitCode != engine.ExitMatched {
		t.Errorf("exit code = %d, want %d", res.ExitCode, engine.ExitMatched)
	}
	if !equalStrings(seenOf(matches), []string{"5"}) {
		t.Errorf("the wait fired on seen_count %v, want exactly the fifth occurrence", seenOf(matches))
	}
}

// TestAnnotateOnceEverReportsOnlyTheFirstOccurrence is the opposite selection
// over the same machinery, and the reason recurrence is annotated rather than
// suppressed: "once ever" is a filter the caller writes, not a mode the tool
// imposes.
func TestAnnotateOnceEverReportsOnlyTheFirstOccurrence(t *testing.T) {
	onceEver, err := match.Compile(match.Spec{Kind: match.KindJQ, Pattern: `.seen_count == 1`})
	if err != nil {
		t.Fatalf("compile matcher: %v", err)
	}

	sr := &streamRun{
		stream:   counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0),
		bodies:   []string{alert("t1"), alert("t2"), alert("t3")},
		count:    maxTestCount,
		matchers: []match.Matcher{onceEver},
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(seenOf(matches), []string{"1"}) {
		t.Errorf("reported seen_count %v, want only the first occurrence", seenOf(matches))
	}
}

// TestAnnotateCountsItemsTheMatchersDeclined is the interplay that keeps the
// escalation honest: an occurrence filtered out by the matcher is still
// counted, or the fifth would never arrive.
func TestAnnotateCountsItemsTheMatchersDeclined(t *testing.T) {
	escalate, err := match.Compile(match.Spec{Kind: match.KindJQ, Pattern: `.seen_count >= 3`})
	if err != nil {
		t.Fatalf("compile matcher: %v", err)
	}

	sr := &streamRun{
		stream:   counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0),
		bodies:   []string{alert("t1"), alert("t2"), alert("t3"), alert("t4")},
		count:    maxTestCount,
		matchers: []match.Matcher{escalate},
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(seenOf(matches), []string{"3", "4"}) {
		t.Errorf("reported seen_count %v, want 3 and 4: the declined occurrences must still count",
			seenOf(matches))
	}
}

// TestAnnotateSurvivesARestart proves the counts are persisted with the run,
// so an escalation threshold is not reset by a reconnect.
func TestAnnotateSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	stream := func() engine.Stream {
		return counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 0)
	}

	first := &streamRun{
		stream: stream(),
		bodies: []string{alert("t1"), alert("t2")},
		count:  maxTestCount,
		st:     openStore(t, dir, "annotate"),
	}
	if _, matches, _ := first.run(t); !equalStrings(seenOf(matches), []string{"1", "2"}) {
		t.Fatalf("the first run counted %v, want 1, 2", seenOf(matches))
	}

	second := &streamRun{
		stream: stream(),
		bodies: []string{alert("t3")},
		count:  maxTestCount,
		st:     openStore(t, dir, "annotate"),
	}
	_, matches, _ := second.run(t)
	if !equalStrings(seenOf(liveMatches(matches)), []string{"3"}) {
		t.Errorf("after a restart the count was %v, want 3: counts must be persisted",
			seenOf(liveMatches(matches)))
	}
}

// TestAnnotateEvictionDegradesTheCountNotTheEmission is the documented
// behaviour of a full counter: the count restarts, the match still happens.
func TestAnnotateEvictionDegradesTheCountNotTheEmission(t *testing.T) {
	other := func(ts string) string {
		return `{"kind":"alert","text":"cpu hot","at":"` + ts + `"}`
	}
	sr := &streamRun{
		// A cap of one: every change of text evicts the other.
		stream: counting(t, engine.Stream{Emit: engine.EmitAll}, ".text", 1),
		bodies: []string{alert("t1"), other("t2"), alert("t3")},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if len(matches) != 3 {
		t.Errorf("got %d matches, want 3: a full counter must never gate emission", len(matches))
	}
	if !equalStrings(seenOf(matches), []string{"1", "1", "1"}) {
		t.Errorf("seen_count went %v; an evicted fingerprint restarts at 1", seenOf(matches))
	}
}

// TestAnnotateDefaultBasisIsTheItemKey covers --fingerprint auto: two items
// that differ only in a field the key ignores are the same recurrence.
func TestAnnotateDefaultBasisIsTheItemKey(t *testing.T) {
	sr := &streamRun{
		stream: counting(t, newStream(t, ".messages[]", ".text", ".at", engine.EmitAll), "", 0),
		bodies: []string{
			page(`{"text":"disk full","at":"t1"}`),
			page(`{"text":"disk full","at":"t2"}`),
		},
		count: maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(seenOf(matches), []string{"1", "2"}) {
		t.Errorf("seen_count went %v, want 1 then 2: the key is the default basis", seenOf(matches))
	}
}

// TestAnnotateComposesWithEmitNew is the combination the release is built
// around: only new messages, each carrying how often its content has recurred.
func TestAnnotateComposesWithEmitNew(t *testing.T) {
	m := func(id, text, ts string) string {
		return `{"id":"` + id + `","text":"` + text + `","createdAt":"` + ts + `"}`
	}
	first := m("m1", "disk full", "2026-01-01T00:00:01Z")
	grown := page(first,
		m("m2", "disk full", "2026-01-01T00:00:02Z"),
		m("m3", "all clear", "2026-01-01T00:00:03Z"))

	sr := &streamRun{
		stream: counting(t, chatStream(t), ".text", 0),
		bodies: []string{page(first), grown},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if !equalStrings(keysOf(matches), []string{"m2", "m3"}) {
		t.Fatalf("reported %v, want the two new messages", keysOf(matches))
	}
	// m1 was baselined, so it was never reported and never counted: m2 is
	// the first *reported* occurrence of "disk full".
	if !equalStrings(seenOf(matches), []string{"1", "1"}) {
		t.Errorf("seen_count = %v, want 1 for each: a baselined item is not a counted occurrence",
			seenOf(matches))
	}
}

// TestAnnotateOffByDefault keeps the annotation opt-in: no flag, no fields.
func TestAnnotateOffByDefault(t *testing.T) {
	sr := &streamRun{
		bodies:   []string{alert("t1")},
		count:    maxTestCount,
		matchers: []match.Matcher{alwaysMatch()},
	}
	_, matches, _ := sr.run(t)

	if len(matches) != 1 {
		t.Fatalf("got %d matches, want 1", len(matches))
	}
	for _, k := range []string{engine.MetaFingerprint, engine.MetaSeenCount, engine.MetaFirstSeen} {
		if _, ok := matches[0].Extracted[k]; ok {
			t.Errorf("%s is set without the annotation being asked for", k)
		}
	}
	if strings.Contains(string(matches[0].Payload), "seen_count") {
		t.Errorf("the payload was annotated without being asked:\n%s", matches[0].Payload)
	}
}

// TestAnnotateNonObjectItemKeepsItsPayload: only an object can carry fields,
// and a scalar item must not be rewritten into one.
func TestAnnotateNonObjectItemKeepsItsPayload(t *testing.T) {
	sr := &streamRun{
		stream: counting(t, newStream(t, ".lines[]", "", "", engine.EmitAll), "", 0),
		bodies: []string{`{"lines":["disk full"]}`},
		count:  maxTestCount,
	}
	_, matches, _ := sr.run(t)

	if len(matches) != 1 {
		t.Fatalf("got %d matches, want 1", len(matches))
	}
	if got := string(matches[0].Payload); got != `"disk full"` {
		t.Errorf("payload = %s, want the scalar item unchanged", got)
	}
	if matches[0].Extracted[engine.MetaSeenCount] != "1" {
		t.Errorf("the event lost its annotation: %v", matches[0].Extracted)
	}
}
