package hookio

import (
	"regexp"
	"strings"
)

// The Bash guard looks for a hand-rolled polling loop — the thing montitaur
// exists to replace. It is deliberately conservative: a bare `sleep 5`, a
// `while read` loop that does not sleep, and anything that already calls
// montitaur all pass. Only a loop that sleeps, or a chain that sleeps
// between repeated probes, is refused, because a false deny costs the user a
// tool call they meant to make.
var (
	// sleepCommand matches `sleep N` in a command position: at the start,
	// after a separator, or after `do`/`then`. Requiring a leading
	// separator keeps the word "sleep" inside a path or a message from
	// counting.
	sleepCommand = regexp.MustCompile(`(?s)(?:^|[;&|(\n{]|\bdo\b|\bthen\b)[ \t]*sleep[ \t]+[0-9.]`)

	// loopKeyword matches a shell loop opening a compound command.
	whileKeyword = regexp.MustCompile(`(?s)(?:^|[;&|(\n{]|\bdo\b|\bthen\b)[ \t]*while\b`)
	untilKeyword = regexp.MustCompile(`(?s)(?:^|[;&|(\n{]|\bdo\b|\bthen\b)[ \t]*until\b`)
	forKeyword   = regexp.MustCompile(`(?s)(?:^|[;&|(\n{]|\bdo\b|\bthen\b)[ \t]*for\b`)

	// pollChain matches `sleep N && curl ...`: a sleep immediately
	// followed by a probe. Two or more of these in one command line is a
	// loop written out longhand.
	pollChain = regexp.MustCompile(`(?s)\bsleep[ \t]+[0-9.]+[ \t]*(?:&&|;|\n)[ \t]*(?:sudo[ \t]+)?(?:curl|wget|gh|kubectl|docker|aws|git|psql|nc|ping|http)\b`)

	// doneKeyword matches a closing `done`, required before calling a
	// `for` loop a poller.
	doneKeyword = regexp.MustCompile(`(?s)(?:^|[;&|(\n])[ \t]*done\b`)
)

// pollExample is the one-line replacement every deny reason carries. It has
// to be runnable as written, because the agent will run it.
const pollExample = `montitaur wait http --url https://api.example.com/health --status 200 --timeout 10m`

// GuardBash inspects a Bash command line for a hand-rolled polling loop. It
// returns the reason to deny the call and true, or an empty reason and false
// when the command is fine.
func GuardBash(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return "", false
	}
	// A command that already drives montitaur is the behaviour this hook
	// is trying to encourage; never stand in its way.
	if strings.Contains(trimmed, "montitaur") {
		return "", false
	}

	switch {
	case whileKeyword.MatchString(trimmed) && sleepCommand.MatchString(trimmed):
		return denyReason("this `while` loop sleeps and re-probes"), true
	case untilKeyword.MatchString(trimmed) && sleepCommand.MatchString(trimmed):
		return denyReason("this `until` loop sleeps and re-probes"), true
	case forKeyword.MatchString(trimmed) && sleepCommand.MatchString(trimmed) && doneKeyword.MatchString(trimmed):
		return denyReason("this `for` loop sleeps and re-probes"), true
	case len(pollChain.FindAllString(trimmed, -1)) >= 2:
		return denyReason("this command sleeps between repeated probes"), true
	}
	return "", false
}

// denyReason explains the refusal and hands over the replacement.
func denyReason(what string) string {
	return "montitaur: " + what + ", which burns tokens and wall-clock time " +
		"waiting for something the shell could be told to wait for.\n" +
		"Use `montitaur wait` instead — it blocks until the condition holds and " +
		"exits 0 (124 on timeout), reporting what happened as one NDJSON event. For example:\n" +
		"  " + pollExample + "\n" +
		"Run it as a background Bash command and the harness will wake you when it exits. " +
		"`montitaur sources` lists the other sources (file, exec, sse) and their flags.\n" +
		"A single `sleep` is fine; only polling loops are refused.\n" +
		"Run `montitaur skill` for the full agent guide."
}
