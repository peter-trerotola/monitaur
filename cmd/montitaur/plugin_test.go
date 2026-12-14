package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot walks up from the test's directory to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find go.mod above the test directory")
		}
		dir = parent
	}
}

func pluginDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "contrib", "claude-code")
}

func TestPluginManifestIsValid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginDir(t), "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin.json: %v", err)
	}
	var manifest struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Version     string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("plugin.json is not valid JSON: %v", err)
	}
	if manifest.Name != "montitaur" {
		t.Errorf("name = %q, want montitaur", manifest.Name)
	}
	if manifest.Description == "" {
		t.Error("the manifest must carry a description")
	}
}

// TestPluginHooksWireRealCommands checks the shipped hook configuration
// against the command tree, so a renamed subcommand cannot leave the plugin
// pointing at a command that no longer exists.
func TestPluginHooksWireRealCommands(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginDir(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	var cfg struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("hooks.json is not valid JSON: %v", err)
	}

	want := map[string]struct {
		command string
		matcher string
	}{
		"Stop":       {command: "montitaur hook stop"},
		"PreToolUse": {command: "montitaur hook pretooluse", matcher: "Bash"},
	}
	for event, spec := range want {
		matchers, ok := cfg.Hooks[event]
		if !ok || len(matchers) == 0 {
			t.Errorf("hooks.json has no %s entry", event)
			continue
		}
		entry := matchers[0]
		if entry.Matcher != spec.matcher {
			t.Errorf("%s matcher = %q, want %q", event, entry.Matcher, spec.matcher)
		}
		if len(entry.Hooks) == 0 {
			t.Errorf("%s entry runs no hook", event)
			continue
		}
		h := entry.Hooks[0]
		if h.Type != "command" {
			t.Errorf("%s hook type = %q, want command", event, h.Type)
		}
		if h.Command != spec.command {
			t.Errorf("%s command = %q, want %q", event, h.Command, spec.command)
		}
		// The command must resolve in the real tree.
		args := strings.Fields(h.Command)[1:]
		cmd, _, err := newRootCmd().Find(args)
		if err != nil || cmd.Name() != args[len(args)-1] {
			t.Errorf("%s command %q does not resolve to a subcommand: %v", event, h.Command, err)
		}
	}
	if len(cfg.Hooks) != len(want) {
		t.Errorf("hooks.json wires %d events, want exactly %v", len(cfg.Hooks), keysOf(want))
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPluginReadmeDocumentsTheUsagePattern(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginDir(t), "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	doc := string(raw)
	for _, want := range []string{
		"montitaur hook stop",
		"montitaur hook pretooluse",
		"montitaur hook register",
		"montitaur hook ack",
		"run_in_background",
		"fail open",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("README.md does not mention %q", want)
		}
	}
}

// normalizeEOL rewrites CRLF line endings to LF so a text comparison does not
// depend on how git checked the file out.
func normalizeEOL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// TestPluginSkillCommandsExist parses every fenced `montitaur …` line in the
// plugin's SKILL.md and resolves its subcommand path and flags against the
// real command tree, so the skill cannot drift from the binary.
func TestPluginSkillCommandsExist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginDir(t), "skills", "montitaur", "SKILL.md"))
	if err != nil {
		t.Fatalf("read SKILL.md: %v", err)
	}
	// Line endings are normalised first: a clone that checked the file out
	// with CRLF (Windows with core.autocrlf on, and no .gitattributes) is
	// a misconfiguration, not a broken skill.
	doc := normalizeEOL(string(raw))
	if !strings.HasPrefix(doc, "---\n") || !strings.Contains(doc, "\ndescription:") {
		t.Fatal("SKILL.md is missing its frontmatter name/description block")
	}
	root := newRootCmd()
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "montitaur ") {
			continue
		}
		fields := strings.Fields(line)
		cmd := root
		var path []string
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") || strings.HasPrefix(f, "'") || strings.HasPrefix(f, "\"") {
				break
			}
			next, _, err := cmd.Find([]string{f})
			if err != nil || next == cmd {
				break
			}
			cmd, path = next, append(path, f)
		}
		if len(path) == 0 {
			t.Errorf("SKILL.md line names no real subcommand: %s", line)
			continue
		}
		for _, f := range fields {
			if !strings.HasPrefix(f, "--") {
				continue
			}
			name := strings.TrimPrefix(strings.SplitN(f, "=", 2)[0], "--")
			if cmd.Flags().Lookup(name) == nil && cmd.InheritedFlags().Lookup(name) == nil {
				t.Errorf("SKILL.md: %q has no flag --%s (line: %s)", strings.Join(path, " "), name, line)
			}
		}
	}
}
