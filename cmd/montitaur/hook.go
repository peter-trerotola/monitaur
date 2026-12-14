package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/montitaur/internal/hookio"
)

// sharedSession is the session id used when no agent session is known. An
// agent records its waits by running `montitaur hook register` through a
// shell, where the runtime's session id is not available, so registrations
// land here and the Stop hook — which does get a session id on stdin — reads
// this registry in addition to its own.
const sharedSession = "default"

// sessionEnvVars are the environment variables consulted, in order, for the
// session id of a `register`, `ack` or `list` invocation.
var sessionEnvVars = []string{"MONTITAUR_HOOK_SESSION", "CLAUDE_SESSION_ID"}

// hookOpts carries the hook subcommands' flags.
type hookOpts struct {
	dir       string
	sessionID string
	runID     string
	note      string
	deadline  string
}

func newHookCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Run as an agent hook, reading a request on stdin",
		Long: "hook implements Claude Code's hook protocol, so that an agent is nudged\n" +
			"towards `montitaur wait` and is not allowed to end its turn while a wait\n" +
			"it started is still outstanding.\n\n" +
			"Every hook fails open: a request that will not parse, a registry that will\n" +
			"not load and any other internal problem exit 0 and say nothing, because a\n" +
			"broken hook is worse than an absent one.",
		RunE: func(*cobra.Command, []string) error {
			return usagef("hook: a subcommand is required (stop, pretooluse, register, ack, list)")
		},
	}
	cmd.AddCommand(
		newHookStopCmd(),
		newHookPreToolUseCmd(),
		newHookRegisterCmd(),
		newHookAckCmd(),
		newHookListCmd(),
	)
	return cmd
}

// registerHookDirFlag adds the hidden state-directory override every hook
// subcommand shares. The default location is derived from XDG_STATE_HOME; the
// flag exists so a test, or a user with several agents on one machine, can
// point at another directory.
func registerHookDirFlag(cmd *cobra.Command, o *hookOpts) {
	cmd.Flags().StringVar(&o.dir, "state-dir", "",
		"directory holding the wait registry (default $XDG_STATE_HOME/montitaur/hooks)")
}

// --- stop ------------------------------------------------------------------

func newHookStopCmd() *cobra.Command {
	o := &hookOpts{}
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Decide a Stop hook request read from stdin",
		Long: "stop reads a Stop hook request on stdin and blocks the agent from ending\n" +
			"its turn while a registered wait is unacknowledged and its deadline has not\n" +
			"passed. It allows the stop when there is nothing outstanding, and always\n" +
			"allows when stop_hook_active is set, so a block can never loop.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			runHookStop(cmd.InOrStdin(), cmd.OutOrStdout(), o)
			return nil
		},
	}
	registerHookDirFlag(cmd, o)
	return cmd
}

// runHookStop never reports an error: allowing the stop is the fail-open
// answer, and allowing is spelled "write nothing and exit 0".
func runHookStop(stdin io.Reader, stdout io.Writer, o *hookOpts) {
	in, err := hookio.DecodeStop(stdin)
	if err != nil {
		return
	}
	if in.HookEventName != "" && in.HookEventName != hookio.EventStop {
		return
	}
	waits := collectWaits(o.dir, in.SessionID)
	out := hookio.Decide(in, waits)
	if !out.Blocked() {
		return
	}
	// A write failure cannot be reported anywhere useful: stdout is the
	// protocol channel, and a diagnostic on stderr would be read as the
	// exit-2 form of a block.
	_ = json.NewEncoder(stdout).Encode(out)
}

// collectWaits gathers the session's own waits plus the shared registry an
// agent writes through the shell. A registry that will not load contributes
// nothing rather than failing the hook.
func collectWaits(dir, sessionID string) []hookio.WaitRecord {
	var all []hookio.WaitRecord
	seen := map[string]bool{}
	for _, id := range []string{sessionID, sharedSession} {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		waits, err := hookio.ListWaits(dir, id)
		if err != nil {
			continue
		}
		all = append(all, waits...)
	}
	return all
}

// --- pretooluse ------------------------------------------------------------

func newHookPreToolUseCmd() *cobra.Command {
	o := &hookOpts{}
	cmd := &cobra.Command{
		Use:   "pretooluse",
		Short: "Decide a PreToolUse hook request read from stdin",
		Long: "pretooluse reads a PreToolUse hook request on stdin and denies a Bash\n" +
			"command that hand-rolls a polling loop, explaining how to express the same\n" +
			"wait as a `montitaur wait` invocation. Every other tool call is allowed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			runHookPreToolUse(cmd.InOrStdin(), cmd.OutOrStdout())
			return nil
		},
	}
	registerHookDirFlag(cmd, o)
	return cmd
}

func runHookPreToolUse(stdin io.Reader, stdout io.Writer) {
	in, err := hookio.DecodePreToolUse(stdin)
	if err != nil {
		return
	}
	if in.HookEventName != "" && in.HookEventName != hookio.EventPreToolUse {
		return
	}
	command, ok := in.BashCommand()
	if !ok {
		return
	}
	reason, deny := hookio.GuardBash(command)
	if !deny {
		return
	}
	_ = json.NewEncoder(stdout).Encode(hookio.Deny(reason))
}

// --- register, ack, list ---------------------------------------------------

func newHookRegisterCmd() *cobra.Command {
	o := &hookOpts{}
	cmd := &cobra.Command{
		Use:   "register",
		Short: "Record an outstanding wait the Stop hook should block on",
		Long: "register tells the Stop hook that a `montitaur wait` run is in flight, so\n" +
			"the agent is not allowed to end its turn before collecting the result.\n" +
			"Acknowledge it with `montitaur hook ack --run-id <id>`.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.runID == "" {
				return usagef("hook register: --run-id is required")
			}
			rec := hookio.WaitRecord{
				RunID:     o.runID,
				Note:      o.note,
				StartedAt: time.Now().UTC(),
			}
			if o.deadline != "" {
				d, err := time.ParseDuration(o.deadline)
				if err != nil {
					return usagef("hook register: --deadline %q: %v", o.deadline, err)
				}
				if d <= 0 {
					return usagef("hook register: --deadline must be positive, got %q", o.deadline)
				}
				rec.Deadline = rec.StartedAt.Add(d)
			}
			if err := hookio.RegisterWait(o.dir, hookSession(o), rec); err != nil {
				return failOpen(cmd, err)
			}
			cmd.Printf("registered wait %s\n", rec.RunID)
			return nil
		},
	}
	registerHookDirFlag(cmd, o)
	registerSessionFlag(cmd, o)
	cmd.Flags().StringVar(&o.runID, "run-id", "", "run id of the wait, matching `montitaur wait --run-id`")
	cmd.Flags().StringVar(&o.note, "note", "", "one-line summary of what is being waited for")
	cmd.Flags().StringVar(&o.deadline, "deadline", "", "stop blocking after this long, such as 30m")
	return cmd
}

func newHookAckCmd() *cobra.Command {
	o := &hookOpts{}
	cmd := &cobra.Command{
		Use:   "ack",
		Short: "Mark a registered wait as collected",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.runID == "" {
				return usagef("hook ack: --run-id is required")
			}
			found, err := hookio.AckWait(o.dir, hookSession(o), o.runID)
			if err != nil {
				return failOpen(cmd, err)
			}
			if !found {
				cmd.Printf("no registered wait with run id %s\n", o.runID)
				return nil
			}
			cmd.Printf("acked wait %s\n", o.runID)
			return nil
		},
	}
	registerHookDirFlag(cmd, o)
	registerSessionFlag(cmd, o)
	cmd.Flags().StringVar(&o.runID, "run-id", "", "run id to acknowledge")
	return cmd
}

func newHookListCmd() *cobra.Command {
	o := &hookOpts{}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the registered waits as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			waits, err := hookio.ListWaits(o.dir, hookSession(o))
			if err != nil {
				waits = nil
			}
			if waits == nil {
				waits = []hookio.WaitRecord{}
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(struct {
				SessionID string              `json:"session_id"`
				Waits     []hookio.WaitRecord `json:"waits"`
			}{SessionID: hookSession(o), Waits: waits})
		},
	}
	registerHookDirFlag(cmd, o)
	registerSessionFlag(cmd, o)
	return cmd
}

func registerSessionFlag(cmd *cobra.Command, o *hookOpts) {
	cmd.Flags().StringVar(&o.sessionID, "session-id", "",
		"agent session the wait belongs to (default $MONTITAUR_HOOK_SESSION, else \"default\")")
}

// hookSession resolves which registry file to use: the flag, then the
// environment, then the shared registry the Stop hook also reads.
func hookSession(o *hookOpts) string {
	if o.sessionID != "" {
		return o.sessionID
	}
	for _, name := range sessionEnvVars {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return sharedSession
}

// failOpen reports a bookkeeping failure on stderr but exits 0. These
// subcommands run inside the agent's own shell, where a non-zero exit reads
// as "your command failed" and derails the turn over a state file.
func failOpen(cmd *cobra.Command, err error) error {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "montitaur hook:", err)
	return nil
}
