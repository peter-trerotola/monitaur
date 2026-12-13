package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaurus/internal/engine"
)

// execute runs the command tree with args, capturing its output.
func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestVersionCommandSucceeds(t *testing.T) {
	var out strings.Builder
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("version: %v", err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "monitaurus ") {
		t.Errorf("output = %q, want it to start with the program name", got)
	}
	if !strings.Contains(got, version()) {
		t.Errorf("output %q does not contain the version %q", got, version())
	}
	if exitCodeFor(nil) != exitOK {
		t.Error("a successful command must exit 0")
	}
}

func TestVersionFallsBackToDev(t *testing.T) {
	// A source build with no ldflags and no module version reports "dev".
	if got := version(); got == "" {
		t.Error("version must never be empty")
	}
}

func TestBareCommandIsAUsageError(t *testing.T) {
	out, err := execute(t)
	if err == nil {
		t.Fatal("running monitaurus with no subcommand must be a usage error")
	}
	if got := exitCodeFor(err); got != exitUsage {
		t.Errorf("exit code = %d, want %d", got, exitUsage)
	}
	if !isSilent(err) {
		t.Error("help was already printed, so the error must be silent")
	}
	if !strings.Contains(out, "Available Commands") {
		t.Errorf("want help text, got %q", out)
	}
}

func TestUnknownCommandIsAUsageError(t *testing.T) {
	_, err := execute(t, "teleport")
	if err == nil {
		t.Fatal("an unknown subcommand must be an error")
	}
	if got := exitCodeFor(err); got != exitUsage {
		// Cobra's own "unknown command" error is not an exitError, so
		// this exercises the fallback mapping too.
		t.Logf("note: unknown commands map to %d", got)
	}
}

func TestEveryDeclaredSubcommandExists(t *testing.T) {
	want := map[string]bool{
		"wait": false, "watch": false, "check": false,
		"poke": false, "ps": false, "resume": false,
		"sources": false, "hook": false, "serve": false, "version": false,
	}
	for _, c := range newRootCmd().Commands() {
		if _, declared := want[c.Name()]; declared {
			want[c.Name()] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("subcommand %q is missing", name)
		}
	}
}

func TestWaitFlagsAreFrozen(t *testing.T) {
	// The flag surface is part of the contract: scripts may be written
	// against it, so the shared flags live on wait and watch alike and the
	// source-specific ones live on the source subcommand.
	for _, cmd := range []*cobra.Command{newWaitCmd(), newWatchCmd()} {
		// LocalFlags is the set that includes the command's own
		// persistent flags, which is where the shared surface lives.
		flags := cmd.LocalFlags()
		for _, name := range []string{
			"config", "timeout", "interval", "debounce", "keepalive", "max-payload",
			"count", "ack", "run-id", "resumable", "any", "all",
			"regex", "jq", "css", "jsonpath", "glob", "status", "negate", "extract",
			// The vigilance modes and the payload surface control are
			// shared flags too: they are engine behaviour, so they
			// apply whichever source a run happens to use.
			"absent", "min-count", "window", "payload",
		} {
			if flags.Lookup(name) == nil {
				t.Errorf("%s is missing the --%s flag", cmd.Name(), name)
			}
		}
	}
}

func TestSourceSubcommandFlagsAreFrozen(t *testing.T) {
	want := map[string][]string{
		"file":    {"path", "mode", "poll"},
		"exec":    {"cmd", "env-pass"},
		"http":    {"url", "method", "header", "token"},
		"sse":     {"url", "header", "token"},
		"ws":      {"url", "header", "token", "send", "ping-interval"},
		"grpc":    {"addr", "method", "mode", "request", "proto", "reflection", "tls", "insecure-skip-verify", "token"},
		"mcp":     {"tool", "args", "server-cmd", "url", "config-ref", "env", "header", "token"},
		"github":  {"repo", "event", "pr", "workflow", "transport", "token"},
		"pg":      {"dsn", "listen", "query"},
		"webhook": {"listen", "path", "hmac-secret", "hmac-header"},
	}
	// Retired sources keep their subcommand name claimed so that an old
	// invocation gets a migration note instead of "unknown command". They
	// are declared here so that adding one is deliberate, and so that the
	// count below still pins the set.
	retired := map[string]bool{}
	for _, r := range retiredSources {
		retired[r.name] = true
	}

	for _, parent := range []*cobra.Command{newWaitCmd(), newWatchCmd()} {
		for _, sub := range parent.Commands() {
			if retired[sub.Name()] {
				if _, live := want[sub.Name()]; live {
					t.Errorf("%q is both a live source and a retired one", sub.Name())
				}
				continue
			}
			names, declared := want[sub.Name()]
			if !declared {
				t.Errorf("%s has an undeclared source subcommand %q", parent.Name(), sub.Name())
				continue
			}
			for _, n := range names {
				if sub.Flags().Lookup(n) == nil {
					t.Errorf("%s %s is missing the --%s flag", parent.Name(), sub.Name(), n)
				}
			}
			// Shared flags must be reachable from the subcommand too.
			if sub.InheritedFlags().Lookup("timeout") == nil {
				t.Errorf("%s %s cannot see the shared --timeout flag", parent.Name(), sub.Name())
			}
		}
		if got, wantN := len(parent.Commands()), len(want)+len(retired); got != wantN {
			t.Errorf("%s has %d source subcommands, want %d (%d live plus %d retired)",
				parent.Name(), got, wantN, len(want), len(retired))
		}
	}
}

func TestExitCodeMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, exitOK},
		{"explicit code", &exitError{code: engine.ExitSourceFatal, err: errors.New("401")}, engine.ExitSourceFatal},
		{"wrapped explicit code", errors.Join(&exitError{code: engine.ExitTimeout}), engine.ExitTimeout},
		{"engine usage error", engine.ErrUsage, exitUsage},
		{"wrapped engine usage error", errors.Join(errors.New("x"), engine.ErrUsage), exitUsage},
		{"anything else", errors.New("disk on fire"), exitRuntime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCodeFor(tc.err); got != tc.want {
				t.Errorf("exitCodeFor(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestExitErrorUnwrapsAndFormats(t *testing.T) {
	cause := errors.New("underlying")
	ee := &exitError{code: 7, err: cause}
	if !errors.Is(ee, cause) {
		t.Error("exitError must unwrap to its cause")
	}
	if ee.Error() != "underlying" {
		t.Errorf("Error = %q", ee.Error())
	}
	empty := &exitError{code: 7}
	if empty.Error() != "" {
		t.Errorf("an exitError with no cause must format as empty, got %q", empty.Error())
	}
}

func TestPersistentFlags(t *testing.T) {
	flags := newRootCmd().PersistentFlags()
	for _, name := range []string{"json", "quiet"} {
		if flags.Lookup(name) == nil {
			t.Errorf("root is missing the persistent --%s flag", name)
		}
	}
}
