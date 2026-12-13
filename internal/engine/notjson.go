package engine

import (
	"errors"
	"fmt"

	"github.com/peter-trerotola/monitaurus/internal/match"
)

// NonJSONFatalAfter is how many consecutive undecodable bodies end a run whose
// every matcher needs JSON.
//
// Three rather than one: a source can hiccup — a proxy error page, a truncated
// first response, a command that is not on PATH for the first tick of a fresh
// container — and ending the run on a single bad body would turn a transient
// fault into a failure. Three rather than thirty: when every matcher on the
// condition needs JSON and the source has produced something else three times
// running, the condition cannot match, and every further tick is wall-clock
// time spent waiting for an event that cannot be recognised. Failing loudly at
// three costs at most two extra intervals and replaces the silent timeout that
// made this worth fixing.
const NonJSONFatalAfter = 3

// jsonTrap is one condition's record of bodies its JSON matchers could not
// decode.
//
// It exists because of the field failure this release is named for: a `--jq`
// matcher was pointed at `gh pr view --json X --jq .X`, which prints a bare
// string rather than JSON. Every tick produced the same decode error and the
// wait then timed out. Nothing in that sequence says "your command prints the
// wrong shape", and a timeout is indistinguishable from an event that never
// happened, so the monitor was broken and looked merely quiet.
//
// The trap turns that into one loud, specific sentence the first time it
// happens, says nothing on the ticks that follow, and ends the run when the
// mistake is provably unrecoverable.
type jsonTrap struct {
	// said records that the explanation has been given, so the stream
	// carries it once instead of once per tick.
	said bool
	// streak counts consecutive undecodable bodies, reset by any body that
	// decodes.
	streak int
	// allJSON records that every matcher on this condition needs JSON, so
	// an undecodable body is a permanent non-decision rather than a
	// partial one.
	allJSON bool
}

// newTraps builds one trap per condition, recording up front whether that
// condition's matchers can decide about anything but JSON. The question is
// settled once, at construction, because the matcher set cannot change during
// a run.
func newTraps(opts Options) []*jsonTrap {
	out := make([]*jsonTrap, len(opts.Conditions))
	for i, c := range opts.Conditions {
		out[i] = &jsonTrap{allJSON: match.AllRequireJSON(c.Matchers)}
	}
	return out
}

// fatalShape marks an error as "this condition can never match what this
// source produces", which exits [ExitSourceFatal] rather than the generic
// runtime code: the run did not break, the configuration does not fit.
type fatalShape struct{ error }

// shapeFatal reports whether err is a fatal shape mismatch, and so which exit
// code the result carries.
func shapeFatal(err error) bool {
	var fs fatalShape
	return errors.As(err, &fs)
}

// exitFor maps a run-ending error to its exit code.
func exitFor(err error) int {
	if shapeFatal(err) {
		return ExitSourceFatal
	}
	return ExitRuntimeError
}

// decoded records that a body decoded, clearing the streak. A single good body
// is enough: whatever was wrong has stopped being wrong.
func (t *jsonTrap) decoded() { t.streak = 0 }

// observe records one undecodable body and reports the message to log — empty
// when this occurrence is a repeat that must not spam the stream — and whether
// the run must end.
//
// The clock stays with the runner: a trap that minted its own timestamps would
// be the one part of the engine a test could not drive deterministically.
func (t *jsonTrap) observe(name string, err *match.NotJSON) (string, error) {
	t.streak++

	var msg string
	if !t.said {
		t.said = true
		msg = nonJSONAdvice(name, err)
	}
	if t.allJSON && t.streak >= NonJSONFatalAfter {
		return msg, fatalShape{fmt.Errorf(
			"condition %q: %d consecutive bodies were not JSON and every matcher on this "+
				"condition needs JSON, so it can never match; %s",
			name, t.streak, shortAdvice())}
	}
	return msg, nil
}

// nonJSONAdvice is the loud first-occurrence message.
//
// It names the offending byte, then the likeliest cause, then the fix, in that
// order: a reader who already knows the cause stops at the first clause, and a
// reader who does not is told what to do about it without leaving the line.
// The `gh` form is named explicitly because it is the one that produced this
// bug in production and it is what most agents reach for first.
func nonJSONAdvice(name string, err *match.NotJSON) string {
	return fmt.Sprintf("condition %q: %s; your --cmd may print a raw string — "+
		"wrap it to emit JSON; --jq cannot match until then. %s",
		name, err.Error(), shortAdvice())
}

// shortAdvice is the concrete worked example, kept separate so the first-
// occurrence log and the fatal error carry exactly the same remedy.
func shortAdvice() string {
	return "for example `gh pr view 1 --json headRefOid --jq .headRefOid` prints a bare " +
		"string, while `gh pr view 1 --json headRefOid` prints " +
		`{"headRefOid":"..."}` + ", which `--jq '.headRefOid != \"old\"'` can match"
}
