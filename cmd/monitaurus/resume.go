package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaurus/internal/control"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
)

func newResumeCmd() *cobra.Command {
	var all, dryRun bool
	cmd := &cobra.Command{
		Use:   "resume [run-id]",
		Short: "Re-arm a stopped wait from its recorded invocation",
		Long: "resume re-runs the exact command line a supervised wait was started with,\n" +
			"recorded in the state directory when the run armed. The resumed wait picks its\n" +
			"state back up: same run id, same cursor, same unacknowledged events. --all\n" +
			"re-arms every resumable run at once, which is what a boot-time unit calls.\n\n" +
			"A record is refused — never silently replayed — when it is not your private\n" +
			"0600 file, or when its command line carries a literal secret rather than a\n" +
			"reference (env:, file:, cmd:, keychain:, keyring:, stdin: are fine).\n" +
			"--dry-run prints what would be re-armed and runs nothing.",
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case all && len(args) > 0:
				return usagef("--all resumes every run; naming one too is ambiguous")
			case !all && len(args) == 0:
				return usagef("resume needs a run id, or --all")
			}
			dir, err := state.DefaultDir()
			if err != nil {
				return err
			}
			if all {
				return resumeAll(cmd, dir, dryRun)
			}
			return resumeOne(cmd, dir, args[0], dryRun)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "re-arm every resumable run in the state directory")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be re-armed without running anything")
	return cmd
}

// loadResumable reads and vets one run record: owned, private, no literal
// secrets, not already live, and describing a wait or watch.
func loadResumable(dir, runID string) (control.RunFile, error) {
	rf, err := control.ReadRunFile(dir, runID)
	if err != nil {
		return control.RunFile{}, err
	}
	if msg := control.LiteralSecretIn(rf.Argv); msg != "" {
		return control.RunFile{}, fmt.Errorf("refusing to resume %q: %s", runID, msg)
	}
	switch rf.Argv[1] {
	case "wait", "watch":
	default:
		return control.RunFile{}, fmt.Errorf("refusing to resume %q: the recorded command is %q, not a wait or a watch", runID, rf.Argv[1])
	}
	if _, live := control.Alive(dir, runID); live {
		return control.RunFile{}, fmt.Errorf("run %q is already live; poke it instead of resuming it", runID)
	}
	return rf, nil
}

// announceResume prints the one NDJSON line that says what is being (or would
// be) re-armed.
func announceResume(cmd *cobra.Command, rf control.RunFile, dryRun bool) error {
	return printResult(func(line string) { cmd.Println(line) }, "resume", map[string]any{
		"run_id":  rf.RunID,
		"argv":    rf.Argv,
		"dir":     rf.Dir,
		"dry_run": dryRun,
	})
}

// rearm runs one recorded invocation as a child process, streams stand in
// place, and reports the child's exit code.
func rearm(cmd *cobra.Command, rf control.RunFile) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("locate the monitaurus binary: %w", err)
	}
	child := exec.Command(exe, rf.Argv[1:]...)
	child.Stdin = nil
	child.Stdout = cmd.OutOrStdout()
	child.Stderr = cmd.ErrOrStderr()
	if rf.Dir != "" {
		if _, serr := os.Stat(rf.Dir); serr == nil {
			child.Dir = rf.Dir
		}
	}
	err = child.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.ExitCode(), nil
	default:
		return 0, fmt.Errorf("re-arm %q: %w", rf.RunID, err)
	}
}

func resumeOne(cmd *cobra.Command, dir, runID string, dryRun bool) error {
	rf, err := loadResumable(dir, runID)
	if err != nil {
		return usageErr(err)
	}
	if err := announceResume(cmd, rf, dryRun); err != nil {
		return err
	}
	if dryRun {
		return nil
	}
	code, err := rearm(cmd, rf)
	if err != nil {
		return err
	}
	if code == 0 {
		return nil
	}
	// The child said everything already, on the streams it inherited; the
	// job here is only to pass its exit code through unchanged.
	return &exitError{code: code, silent: true}
}

// resumeAll re-arms every resumable run concurrently and waits for all of
// them, which is what a boot-time launchd or systemd user unit runs. A record
// that is refused is reported and skipped; the rest still resume. The exit
// code is 0 when every re-armed wait exited 0, and the first non-zero child
// code otherwise.
func resumeAll(cmd *cobra.Command, dir string, dryRun bool) error {
	ids, err := control.List(dir)
	if err != nil {
		return err
	}
	var runs []control.RunFile
	for _, id := range ids {
		rf, err := loadResumable(dir, id)
		if err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "monitaurus: skipping %s: %v\n", id, err)
			continue
		}
		runs = append(runs, rf)
	}
	for _, rf := range runs {
		if err := announceResume(cmd, rf, dryRun); err != nil {
			return err
		}
	}
	if dryRun || len(runs) == 0 {
		return nil
	}

	var wg sync.WaitGroup
	codes := make([]int, len(runs))
	errs := make([]error, len(runs))
	for i, rf := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], errs[i] = rearm(cmd, rf)
		}()
	}
	wg.Wait()

	for i := range runs {
		if errs[i] != nil {
			return errs[i]
		}
	}
	for _, code := range codes {
		if code != 0 {
			return &exitError{code: code, silent: true}
		}
	}
	return nil
}
