package main

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

// skillDoc is the agent guide, compiled into the binary so that an agent can
// read it without the repository, the plugin or a network fetch: one command
// it can already run prints everything it needs to know.
//
// The canonical copy is contrib/claude-code/skills/montitaur/SKILL.md, which
// is what the Claude Code plugin ships. This file is a copy of it, kept
// byte-identical by TestEmbeddedSkillMatchesCanonical; go:embed cannot reach
// outside the package directory, which is why there are two files rather than
// one.
//
//go:embed skill.md
var skillDoc string

// skillInstallDir is the directory `skill install` writes to by default,
// relative to the user's home: where a Claude Code personal skill lives.
var skillInstallDir = filepath.Join(".claude", "skills", "montitaur")

// skillFileName is the name the installed guide must have for an agent
// runtime to find it.
const skillFileName = "SKILL.md"

func newSkillCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Print the montitaur agent guide",
		Long: "skill prints the agent guide compiled into this binary: when to wait\n" +
			"instead of polling, the background-Bash pattern, the exit codes to branch\n" +
			"on, and a one-liner per source.\n\n" +
			"`montitaur skill install` writes it where an agent runtime will find it,\n" +
			"so the guide is loaded before the agent reaches for a polling loop rather\n" +
			"than after.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := fmt.Fprint(cmd.OutOrStdout(), skillDoc); err != nil {
				return fmt.Errorf("write the skill: %w", err)
			}
			return nil
		},
	}
	cmd.AddCommand(newSkillInstallCmd())
	return cmd
}

func newSkillInstallCmd() *cobra.Command {
	var dir string
	var force bool
	cmd := &cobra.Command{
		Use:   "install [--dir D]",
		Short: "Write the agent guide where an agent runtime will find it",
		Long: "install writes SKILL.md into --dir, creating it if needed, and prints the\n" +
			"path it wrote. The default is ~/.claude/skills/montitaur/, where Claude\n" +
			"Code looks for a personal skill.\n\n" +
			"An existing file is never silently replaced: a skill directory may hold a\n" +
			"guide someone edited, so overwriting one takes --force.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSkillInstall(cmd, dir, force)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "directory to write SKILL.md into (default ~/"+skillInstallDir+")")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing SKILL.md")
	return cmd
}

func runSkillInstall(cmd *cobra.Command, dir string, force bool) error {
	target, err := skillTargetDir(dir)
	if err != nil {
		return usageErr(err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return usageErr(fmt.Errorf("create %s: %w", target, err))
	}

	path := filepath.Join(target, skillFileName)
	if !force {
		if _, err := os.Stat(path); err == nil {
			return usagef("%s already exists; pass --force to replace it", path)
		} else if !os.IsNotExist(err) {
			return usageErr(fmt.Errorf("stat %s: %w", path, err))
		}
	}
	if err := os.WriteFile(path, []byte(skillDoc), 0o644); err != nil { //nolint:gosec // a skill is documentation, meant to be world-readable
		return usageErr(fmt.Errorf("write %s: %w", path, err))
	}
	cmd.Printf("wrote %s\n", path)
	return nil
}

// skillTargetDir resolves --dir, defaulting to the personal skill directory
// under the user's home.
func skillTargetDir(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no home directory to install into; pass --dir: %w", err)
	}
	return filepath.Join(home, skillInstallDir), nil
}
