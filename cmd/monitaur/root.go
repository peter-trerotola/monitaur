package main

import (
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// Version is the build's version string. It is overwritten at release time
// with -ldflags "-X main.Version=vX.Y.Z"; a source build reports the module
// version the Go toolchain recorded, or "dev".
var Version = ""

// Commit and Date are the build's VCS revision and build timestamp. Like
// Version they are overwritten at release time with
// -ldflags "-X main.Commit=abc1234 -X main.Date=2026-01-02T15:04:05Z"; a
// source build falls back to the settings the Go toolchain stamped into the
// binary, and reports "unknown" when even those are missing.
var (
	Commit = ""
	Date   = ""
)

func version() string {
	if Version != "" {
		return Version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// commit reports the revision the binary was built from.
func commit() string {
	return buildInfoFallback(Commit, "vcs.revision")
}

// date reports when the binary was built.
func date() string {
	return buildInfoFallback(Date, "vcs.time")
}

// buildInfoFallback prefers an ldflags-injected value, then the named
// build setting, then "unknown".
func buildInfoFallback(injected, key string) string {
	if injected != "" {
		return injected
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == key && s.Value != "" {
				return s.Value
			}
		}
	}
	return "unknown"
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "monitaur",
		Short: "Wait for external events without burning agent tokens",
		Long: "monitaur blocks until something happens in the outside world — an HTTP\n" +
			"endpoint answers, a file appears, a websocket pushes a message — and then\n" +
			"reports what happened as a single NDJSON event. An agent pays for the\n" +
			"answer instead of paying for a polling loop.\n\n" +
			"Run `monitaur skill` for the full agent guide.",
		SilenceUsage:  true,
		SilenceErrors: true,
		// Running the bare command with no subcommand is a usage error.
		RunE: func(cmd *cobra.Command, _ []string) error {
			_ = cmd.Help()
			return &exitError{code: exitUsage, silent: true}
		},
	}

	// A malformed flag is a usage problem, not a runtime one. Children
	// inherit this func, so it covers the whole tree.
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &exitError{code: exitUsage, err: err}
	})

	root.PersistentFlags().Bool("json", true, "emit NDJSON events on stdout")
	root.PersistentFlags().Bool("quiet", false, "suppress diagnostic output on stderr")

	root.AddCommand(
		newWaitCmd(),
		newWatchCmd(),
		newMatchCmd(),
		newCheckCmd(),
		newPokeCmd(),
		newPSCmd(),
		newResumeCmd(),
		newSourcesCmd(),
		newHookCmd(),
		newServeCmd(),
		newSkillCmd(),
		newAuthCmd(),
		newVersionCmd(),
	)
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the monitaur version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The first line is the stable contract; the build
			// provenance that follows is additive.
			cmd.Printf("monitaur %s %s/%s %s\n",
				version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
			cmd.Printf("commit %s\nbuilt %s\n", commit(), date())
			return nil
		},
	}
}
