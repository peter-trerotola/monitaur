package hookio

import (
	"regexp"
	"strings"
)

// The Bash guard looks for a hand-rolled polling loop — the thing monitaur
// exists to replace. It is deliberately conservative: a bare `sleep 5`, a
// `while read` loop that does not sleep, and anything that already calls
// monitaur all pass. Only a loop that sleeps, or a chain that sleeps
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

	// authLogin matches an invocation of `monitaur auth login` or `auth
	// logout`, wherever it sits in the command line and through any
	// global flags. Signing in is a person's act, so an agent is never to
	// run it.
	authLogin = regexp.MustCompile(`(?s)\bmonitaur\b(?:[ \t]+-\S+)*[ \t]+auth[ \t]+(?:login|logout)\b`)

	// doneKeyword matches a closing `done`, required before calling a
	// `for` loop a poller.
	doneKeyword = regexp.MustCompile(`(?s)(?:^|[;&|(\n])[ \t]*done\b`)
)

// pollExample is the one-line replacement every deny reason carries. It has
// to be runnable as written, because the agent will run it.
const pollExample = `monitaur wait http --url https://api.example.com/health --status 200 --timeout 10m`

// GuardBash inspects a Bash command line for a hand-rolled polling loop. It
// returns the reason to deny the call and true, or an empty reason and false
// when the command is fine.
func GuardBash(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return "", false
	}
	// Checked before the "already calls monitaur" pass-through below, which
	// would otherwise wave it through.
	if authLogin.MatchString(trimmed) {
		return authReason, true
	}
	// A command that already drives monitaur is the behaviour this hook
	// is trying to encourage; never stand in its way.
	if strings.Contains(trimmed, "monitaur") {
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

// authReason is the refusal for an agent running `monitaur auth login`. It tells
// the agent what to say to the person, because the agent cannot do this itself.
const authReason = "monitaur: signing in is for a person. `monitaur auth login` opens a browser and takes " +
	"their consent, and an agent must not run it (or `auth logout`).\n" +
	"Tell the user to run this in a terminal of their own, not through you:\n" +
	"  monitaur auth login <server-url>\n" +
	"Once they have, `monitaur wait mcp --url <server-url> ...` uses the stored login and refreshes it by itself. " +
	"`monitaur auth status` shows which logins exist, without showing any token."

// denyReason explains the refusal and hands over the replacement.
func denyReason(what string) string {
	return "monitaur: " + what + ", which burns tokens and wall-clock time " +
		"waiting for something the shell could be told to wait for.\n" +
		"Use `monitaur wait` instead — it blocks until the condition holds and " +
		"exits 0 (124 on timeout), reporting what happened as one NDJSON event. For example:\n" +
		"  " + pollExample + "\n" +
		"Run it as a background Bash command and the harness will wake you when it exits. " +
		"`monitaur sources` lists the other sources (file, exec, sse) and their flags.\n" +
		"A single `sleep` is fine; only polling loops are refused.\n" +
		"Run `monitaur skill` for the full agent guide."
}
