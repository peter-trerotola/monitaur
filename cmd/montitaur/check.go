package main

import (
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/montitaur/internal/config"
	"github.com/peter-trerotola/montitaur/internal/match"
)

func nowUTC() time.Time { return time.Now().UTC() }

func newCheckCmd() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "check -c <file>",
		Short: "Validate a configuration file without running anything",
		Long: "check loads a configuration file, validates it, compiles every matcher it\n" +
			"declares and confirms every source it names is compiled in. Problems go to\n" +
			"stderr, one per line; the exit code is 0 when the file is usable and 2 when\n" +
			"it is not.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if path == "" {
				return usagef("check needs a configuration file; pass -c <file>")
			}
			quiet, _ := cmd.Root().PersistentFlags().GetBool("quiet")

			f, err := config.Load(path)
			if err != nil {
				return reportProblems(cmd, err)
			}
			if err := checkCompiles(f); err != nil {
				return reportProblems(cmd, err)
			}
			if !quiet {
				cmd.Printf("%s: ok, %d condition(s)\n", path, len(f.Conditions))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&path, "config", "c", "", "configuration file to validate")
	return cmd
}

// reportProblems prints every problem the document has to stderr and exits 2.
// The error is already formatted one problem per line by config.ErrorList, so
// it is printed verbatim rather than paraphrased.
func reportProblems(cmd *cobra.Command, err error) error {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
	return &exitError{code: exitUsage, silent: true}
}

// checkCompiles catches the problems validation cannot see: a matcher whose
// expression does not compile, and a source this build does not have.
func checkCompiles(f *config.File) error {
	names := make([]string, 0, len(f.Conditions))
	for name := range f.Conditions {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []string
	for _, name := range names {
		c := f.Conditions[name]
		if _, ok := lookupSource(c.Source); !ok {
			errs = append(errs, fmt.Sprintf("conditions.%s.source: %q is not available in this build", name, c.Source))
			continue
		}
		specs, err := matcherSpecs(c)
		if err != nil {
			errs = append(errs, fmt.Sprintf("conditions.%s: %v", name, err))
			continue
		}
		if _, err := match.CompileAll(specs); err != nil {
			errs = append(errs, fmt.Sprintf("conditions.%s: %v", name, err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	out := errs[0]
	for _, e := range errs[1:] {
		out += "\n" + e
	}
	return fmt.Errorf("%s", out)
}
