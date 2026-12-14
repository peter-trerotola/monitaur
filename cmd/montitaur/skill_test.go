package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// canonicalSkillPath is the copy the Claude Code plugin ships, which is the
// one a human edits.
func canonicalSkillPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "contrib", "claude-code", "skills", "montitaur", "SKILL.md")
}

// TestEmbeddedSkillMatchesCanonical is the whole reason the duplicate file is
// acceptable: go:embed cannot reach outside the package directory, so the
// guide exists twice, and this test makes the duplication safe.
func TestEmbeddedSkillMatchesCanonical(t *testing.T) {
	want, err := os.ReadFile(canonicalSkillPath(t))
	if err != nil {
		t.Fatalf("read the canonical SKILL.md: %v", err)
	}
	if normalizeEOL(skillDoc) == normalizeEOL(string(want)) {
		return
	}
	t.Errorf("the embedded skill has drifted from the canonical one.\n"+
		"Fix it by editing contrib/claude-code/skills/montitaur/SKILL.md and copying it here:\n"+
		"  cp contrib/claude-code/skills/montitaur/SKILL.md cmd/montitaur/skill.md\n"+
		"embedded: %d bytes, canonical: %d bytes\nfirst difference at byte %d",
		len(skillDoc), len(want), firstDiff(skillDoc, string(want)))
}

// firstDiff reports the byte offset the two texts start to differ at, so the
// failure above points at the edit rather than at the whole file.
func firstDiff(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// TestEmbeddedSkillIsUsable guards against the embed silently producing
// nothing — a missing file is a build error, but an empty one is not.
func TestEmbeddedSkillIsUsable(t *testing.T) {
	if !strings.HasPrefix(normalizeEOL(skillDoc), "---\n") {
		t.Error("the embedded skill does not open with its frontmatter block")
	}
	if !strings.Contains(skillDoc, "montitaur wait") {
		t.Error("the embedded skill never mentions `montitaur wait`")
	}
}

func TestSkillPrintsTheGuide(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "skill")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	if res.stdout != skillDoc {
		t.Errorf("stdout is not the guide verbatim (%d bytes vs %d)", len(res.stdout), len(skillDoc))
	}
}

func TestSkillInstallWritesTheGuide(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested", "skills", "montitaur")

	res := runCLI(t, "skill", "install", "--dir", dir)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	path := filepath.Join(dir, "SKILL.md")
	// Where it wrote has to be on stdout: the caller's next step is to
	// open or edit the file.
	if !strings.Contains(res.stdout, path) {
		t.Errorf("stdout does not name the file it wrote:\n%s", res.stdout)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the installed skill: %v", err)
	}
	if string(got) != skillDoc {
		t.Error("the installed file is not the embedded guide")
	}
}

func TestSkillInstallRefusesToOverwrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	writeFile(t, path, "# my own notes\n")

	res := runCLI(t, "skill", "install", "--dir", dir)
	if res.code != 2 {
		t.Fatalf("exit code = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "--force") {
		t.Errorf("stderr does not say how to proceed:\n%s", res.stderr)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "# my own notes\n" {
		t.Error("the refused install clobbered the file anyway")
	}

	forced := runCLI(t, "skill", "install", "--dir", dir, "--force")
	if forced.code != 0 {
		t.Fatalf("--force exit code = %d, want 0\nstderr:\n%s", forced.code, forced.stderr)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != skillDoc {
		t.Error("--force did not replace the file")
	}
}

// TestSkillInstallDefaultsToTheHomeSkillDirectory checks the default path
// without writing into the developer's real home: HOME is redirected, which is
// what UserHomeDir reads.
func TestSkillInstallDefaultsToTheHomeSkillDirectory(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cmd := cli(t, "skill", "install")
	cmd.Env = append(cmd.Env, "HOME="+home, "USERPROFILE="+home)
	res := waitFor(t, cmd)
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", res.code, res.stderr)
	}
	path := filepath.Join(home, ".claude", "skills", "montitaur", "SKILL.md")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the default install did not create %s: %v\nstdout:\n%s", path, err, res.stdout)
	}
}

// TestRootHelpPointsAtTheSkill keeps the one line of discovery in place: an
// agent that runs `montitaur` with no arguments has to be told the guide
// exists.
func TestRootHelpPointsAtTheSkill(t *testing.T) {
	t.Parallel()
	res := runCLI(t, "--help")
	if !strings.Contains(res.stdout, "montitaur skill") {
		t.Errorf("the root help does not point at `montitaur skill`:\n%s", res.stdout)
	}
}
