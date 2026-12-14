package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

// ExecStubEnv is the environment variable carrying a scripted command's
// behaviour. Its presence tells [RunExecStub] that this process was started as
// a stub rather than as a test run.
const ExecStubEnv = "MONTITAUR_EXEC_STUB"

// ExecScript describes how a stubbed external command should behave.
type ExecScript struct {
	// Stdout is written to standard output.
	Stdout string `json:"stdout,omitempty"`
	// Stderr is written to standard error.
	Stderr string `json:"stderr,omitempty"`
	// ExitCode is the process exit status.
	ExitCode int `json:"exit_code,omitempty"`
}

// ExecStub is a scripted stand-in for an external command.
//
// It works by re-executing the test binary with [ExecStubEnv] set, which keeps
// it fully cross-platform — no shell, no shebang, no temporary scripts. A
// package using it must call [RunExecStub] at the top of its TestMain:
//
//	func TestMain(m *testing.M) {
//		testkit.RunExecStub()
//		os.Exit(m.Run())
//	}
type ExecStub struct {
	// Path is the executable to run: this test binary.
	Path string
	// Env is the environment to run it with, including [ExecStubEnv].
	Env []string
}

// NewExecStub returns a stub that behaves as script describes.
func NewExecStub(t *testing.T, script ExecScript) *ExecStub {
	t.Helper()
	raw, err := json.Marshal(script)
	if err != nil {
		t.Fatalf("testkit: marshal exec script: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("testkit: locate test binary: %v", err)
	}
	return &ExecStub{
		Path: self,
		Env:  append(os.Environ(), ExecStubEnv+"="+string(raw)),
	}
}

// Command returns a command that runs the stub.
func (s *ExecStub) Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.Path, args...)
	cmd.Env = s.Env
	return cmd
}

// RunExecStub checks whether this process was started as a scripted command
// and, if so, performs the script and exits. It returns normally when the
// process is an ordinary test run, so it is safe to call unconditionally from
// TestMain.
func RunExecStub() {
	raw, ok := os.LookupEnv(ExecStubEnv)
	if !ok {
		return
	}
	var script ExecScript
	if err := json.Unmarshal([]byte(raw), &script); err != nil {
		fmt.Fprintf(os.Stderr, "testkit: bad exec script: %v\n", err)
		os.Exit(99)
	}
	if script.Stdout != "" {
		_, _ = fmt.Fprint(os.Stdout, script.Stdout)
	}
	if script.Stderr != "" {
		_, _ = fmt.Fprint(os.Stderr, script.Stderr)
	}
	os.Exit(script.ExitCode)
}
