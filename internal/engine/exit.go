package engine

// Exit codes montitaur returns to its caller. They are part of the public
// contract: an agent or shell script branches on them, so values are frozen.
const (
	// ExitMatched means the wait was satisfied, or the run shut down
	// cleanly on request.
	ExitMatched = 0
	// ExitRuntimeError means something failed that was neither the user's
	// configuration nor a source declaring defeat.
	ExitRuntimeError = 1
	// ExitUsage means the invocation or configuration was invalid. Nothing
	// was observed.
	ExitUsage = 2
	// ExitSourceFatal means a source reported an unrecoverable failure —
	// rejected credentials, a nonexistent target — so retrying is futile.
	ExitSourceFatal = 3
	// ExitResumableTimeout means the run timed out while in resumable mode.
	// Run state was kept on disk, so the caller may resume where it left
	// off. It mirrors the sysexits.h EX_TEMPFAIL convention.
	ExitResumableTimeout = 75
	// ExitTimeout means the run timed out and state was not kept. It
	// matches coreutils timeout(1).
	ExitTimeout = 124
)

// ExitCodes returns every exit code this build can produce, in ascending
// order. It exists so tests can assert the table is fully covered.
func ExitCodes() []int {
	return []int{
		ExitMatched,
		ExitRuntimeError,
		ExitUsage,
		ExitSourceFatal,
		ExitResumableTimeout,
		ExitTimeout,
	}
}
