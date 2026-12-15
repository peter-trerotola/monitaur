package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaur/internal/config"
	"github.com/peter-trerotola/monitaur/internal/control"
	"github.com/peter-trerotola/monitaur/internal/engine"
	"github.com/peter-trerotola/monitaur/internal/event"
	"github.com/peter-trerotola/monitaur/internal/secret"
)

// newRunID returns a fresh identifier for a run that keeps state but was not
// given a name to keep it under.
func newRunID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate run id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func newWaitCmd() *cobra.Command {
	rf := &runFlags{}
	cmd := &cobra.Command{
		Use:   "wait [source] [flags]",
		Short: "Block until a condition is satisfied, then exit",
		Long: "wait blocks until its conditions are satisfied and exits with the code that\n" +
			"says what happened: 0 matched, 124 timed out, 75 timed out with resumable\n" +
			"state kept, 3 a source gave up, 2 the invocation was wrong.\n\n" +
			"Describe the wait either with a source subcommand and its flags, or with\n" +
			"-c pointing at a configuration file.",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigured(cmd, rf, args, false)
		},
	}
	registerRunFlags(cmd.PersistentFlags(), rf)
	for _, d := range sourceDefs {
		cmd.AddCommand(newSourceCmd(d, rf, false))
	}
	for _, r := range retiredSources {
		cmd.AddCommand(newRetiredSourceCmd(r))
	}
	return cmd
}

func newWatchCmd() *cobra.Command {
	rf := &runFlags{}
	cmd := &cobra.Command{
		Use:   "watch [source] [flags]",
		Short: "Stream every match instead of exiting on the first",
		Long: "watch reports every match as it happens and runs until it is interrupted.\n" +
			"SIGINT and SIGTERM are a clean stop: the stream is flushed and the exit\n" +
			"code is 0.",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigured(cmd, rf, args, true)
		},
	}
	registerRunFlags(cmd.PersistentFlags(), rf)
	for _, d := range sourceDefs {
		cmd.AddCommand(newSourceCmd(d, rf, true))
	}
	for _, r := range retiredSources {
		cmd.AddCommand(newRetiredSourceCmd(r))
	}
	return cmd
}

// newSourceCmd builds the `wait <source>` / `watch <source>` subcommand for
// one registry entry.
func newSourceCmd(d *sourceDef, rf *runFlags, watchForever bool) *cobra.Command {
	so := &sourceOpts{}
	cmd := &cobra.Command{
		Use:           d.name + " " + d.argDoc + " [flags]",
		Short:         d.short,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSource(cmd, rf, d, so, args, watchForever)
		},
	}
	d.flags(cmd.Flags(), so)
	return cmd
}

// runConfigured handles `wait`/`watch` with no source subcommand, which is
// only valid with -c.
func runConfigured(cmd *cobra.Command, rf *runFlags, args []string, watchForever bool) error {
	if len(args) > 0 {
		return usagef("unknown source %q; run `monitaur sources` for the list", args[0])
	}
	if rf.configPath == "" {
		return usagef("%s needs a source subcommand or -c <file>; run `monitaur sources` for the available sources", cmd.Name())
	}
	f, err := config.Load(rf.configPath)
	if err != nil {
		return usageErr(err)
	}
	return runEngine(cmd, rf, f, &buildCtx{opts: &sourceOpts{}}, watchForever)
}

// runSource handles `wait <source> ...`, where the condition comes from flags.
func runSource(cmd *cobra.Command, rf *runFlags, d *sourceDef, so *sourceOpts, args []string, watchForever bool) error {
	if rf.configPath != "" {
		return usagef("-c and the %s subcommand describe the same thing; use one or the other", d.name)
	}
	in, err := flagInput(rf, d, so, args)
	if err != nil {
		return usageErr(err)
	}
	f, err := config.FlagConfig(in)
	if err != nil {
		return usageErr(err)
	}
	return runEngine(cmd, rf, f, &buildCtx{opts: so}, watchForever)
}

// runEngine is the one place a run is actually started, shared by the flag
// path and the config-file path: resolve secrets, register them with the
// redactor, compile matchers, construct sources, run.
func runEngine(cmd *cobra.Command, rf *runFlags, f *config.File, bc *buildCtx, watchForever bool) error {
	quiet, _ := cmd.Root().PersistentFlags().GetBool("quiet")

	diagnostics := cmd.ErrOrStderr()
	if quiet {
		diagnostics = io.Discard
	}
	enc := event.NewEncoder(cmd.OutOrStdout(), diagnostics)
	if n := f.Defaults.MaxPayload; n > 0 {
		enc.SetMaxPayloadBytes(int(n))
	}

	// Proving comes before anything is constructed or resolved: the whole
	// point is that a run with an unprovable filter never starts.
	if err := proveFilter(rf, f); err != nil {
		return usageErr(err)
	}

	bc.secrets = secret.NewStore(cmd.InOrStdin())
	// A source that has something to say about itself says it here, as a
	// log event on the diagnostic stream: the encoder is the only writer,
	// and it is safe to call from a source's own goroutine.
	bc.announce = func(msg string) { _ = enc.Encode(event.Log(nowUTC(), msg)) }
	bc.oauth = secret.NewOAuthVault()
	bc.redact = enc.Redactor().Register

	opts, st, runID, err := engineOptions(f, rf, bc, enc, watchForever)
	if err != nil {
		// Everything engineOptions rejects is a description of the run
		// that cannot be carried out: a bad pattern, a source that
		// will not construct, a credential that will not resolve.
		return usageErr(err)
	}

	// Register every secret that was resolved while building the run, so
	// that no line the encoder writes can contain one.
	bc.secrets.RegisterWithRedactor(enc.Redactor().Register)
	for _, w := range bc.secrets.Warnings() {
		if !quiet {
			_ = enc.Encode(event.Log(nowUTC(), w.Error()))
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// A run that keeps state under a run id is supervisable: it records how
	// it was started (for `resume`) and answers on a local control socket
	// (for `poke` and `ps`). A run with no run id is anonymous and runs
	// exactly as before. Supervision failing to come up is reported but
	// never stops the wait: the wait is the job, the socket is a luxury.
	var endSupervision func()
	if runID != "" {
		end, err := superviseRun(ctx, runID, &opts)
		if err != nil {
			_ = enc.Encode(event.Log(nowUTC(), fmt.Sprintf("supervision disabled: %v", err)))
		} else {
			endSupervision = end
		}
	}

	res, runErr := engine.Run(ctx, opts)

	if endSupervision != nil {
		endSupervision()
	}

	// A run that keeps no resumable state and ended cleanly has nothing
	// left to resume, so its state file is not worth keeping. The engine
	// removes the state file itself on a non-resumable timeout; in both
	// cases the run record goes with it.
	if st != nil && !rf.resumable && res.ExitCode == engine.ExitMatched {
		_ = st.Remove()
	}
	if runID != "" {
		switch {
		case res.ExitCode == engine.ExitTimeout,
			res.ExitCode == engine.ExitMatched && !rf.resumable:
			_ = control.RemoveRunFile(stateDirOf(st), runID)
		}
	}

	if res.ExitCode == engine.ExitMatched && runErr == nil {
		return nil
	}
	// The done event already carries the code and the reason, so an
	// outcome the engine reported without an error needs no second line.
	return &exitError{code: res.ExitCode, err: runErr, silent: runErr == nil}
}
