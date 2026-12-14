package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/peter-trerotola/montitaur/internal/engine"
)

// Exit codes the CLI returns, re-exported from the engine so that the contract
// has exactly one definition.
const (
	exitOK      = engine.ExitMatched
	exitRuntime = engine.ExitRuntimeError
	exitUsage   = engine.ExitUsage
)

// exitError carries an explicit exit code out of a command's RunE.
type exitError struct {
	code   int
	err    error
	silent bool
}

func (e *exitError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

// exitCodeFor maps an error returned from the command tree to a process exit
// code.
func exitCodeFor(err error) int {
	if err == nil {
		return exitOK
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if errors.Is(err, engine.ErrUsage) {
		return exitUsage
	}
	if isCobraUsageError(err) {
		return exitUsage
	}
	return exitRuntime
}

// usagef returns a usage error carrying a one-line message.
func usagef(format string, args ...any) error {
	return &exitError{code: exitUsage, err: fmt.Errorf(format, args...)}
}

// usageErr marks err as a usage problem. Everything that goes wrong before a
// run starts — a malformed flag, an invalid document, a pattern that will not
// compile, a credential that will not resolve, a source that will not
// construct — is a description the caller must fix, which is exit 2.
func usageErr(err error) error {
	if err == nil {
		return nil
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return err
	}
	return &exitError{code: exitUsage, err: err}
}

// cobraUsagePhrases are the fragments cobra and pflag put in the errors they
// raise for a malformed invocation. They are untyped, so matching the text is
// the only way to map them onto exit 2 — and getting `--bogus` to exit 2 is
// part of the contract, so it is worth the fragility.
var cobraUsagePhrases = []string{
	"unknown command",
	"unknown flag",
	"unknown shorthand flag",
	"flag needs an argument",
	"invalid argument",
	"accepts ",
	"requires at least",
	"unknown subcommand",
}

func isCobraUsageError(err error) bool {
	msg := err.Error()
	for _, p := range cobraUsagePhrases {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// isSilent reports whether the error's message has already been printed.
func isSilent(err error) bool {
	var ee *exitError
	return errors.As(err, &ee) && ee.silent
}
