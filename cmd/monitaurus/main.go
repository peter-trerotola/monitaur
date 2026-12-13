// Command monitaurus waits for external events so that an AI agent does not
// have to poll for them.
//
// The command tree is:
//
//	monitaurus wait  <source> [flags]               block until a condition holds
//	monitaurus watch <source> [flags]               stream every match until stopped
//	monitaurus wait|watch -c <file>                 the same, from a document
//	monitaurus match [flags] < sample               try a matcher set on a sample
//	monitaurus check -c <file>                      validate a document
//	monitaurus poke <run-id> [flags]                control a live wait over its socket
//	monitaurus ps                                   list live and resumable waits
//	monitaurus resume <run-id>|--all                re-arm a wait from its record
//	monitaurus sources                              list the compiled-in sources
//	monitaurus hook <stop|pretooluse>               answer an agent hook on stdin
//	monitaurus hook <register|ack|list>             manage the outstanding waits
//	monitaurus serve                                serve MCP on stdio
//	monitaurus skill [install]                      print or install the agent guide
//	monitaurus version
//
// `match` is the one command that observes nothing: it answers a matcher set
// against a sample already in hand, so a filter can be debugged in seconds
// instead of across a real timeout. Its verdict is one NDJSON object of its
// own shape, not an event.
//
// Events are NDJSON on stdout and nothing else is; diagnostics are NDJSON on
// stderr, and --quiet silences them. The exit code is the answer a script
// branches on: 0 matched or stopped cleanly, 1 runtime failure, 2 usage or
// configuration, 3 a source gave up, 75 resumable timeout, 124 timeout.
//
// The `hook` subcommands are the exception to the exit-code contract: they
// implement an agent runtime's hook protocol and always exit 0, because a hook
// that fails must not break the session it is attached to.
package main

import (
	"fmt"
	"os"
)

func main() {
	os.Exit(run())
}

func run() int {
	cmd := newRootCmd()
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)

	err := cmd.Execute()
	if err == nil {
		return exitOK
	}
	// Cobra has already printed usage errors it detected itself; print
	// anything else before translating it to an exit code.
	if !isSilent(err) {
		fmt.Fprintln(os.Stderr, "monitaurus:", err)
	}
	return exitCodeFor(err)
}
