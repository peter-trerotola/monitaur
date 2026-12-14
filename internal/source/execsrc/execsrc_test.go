package execsrc_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/execsrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// TestMain lets [testkit.ExecStub] re-execute this binary as a scripted
// command.
func TestMain(m *testing.M) {
	testkit.RunExecStub()
	os.Exit(m.Run())
}

func TestNewRejectsBadConfig(t *testing.T) {
	tests := map[string]execsrc.Config{
		"no command":        {Interval: time.Second},
		"both forms":        {Cmd: "true", Argv: []string{"true"}, Interval: time.Second},
		"zero interval":     {Cmd: "true"},
		"negative interval": {Cmd: "true", Interval: -time.Second},
		"empty argv name":   {Argv: []string{""}, Interval: time.Second},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := execsrc.New(cfg); err == nil {
				t.Fatal("New = nil error, want a validation error")
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	tests := []struct {
		name string
		cfg  execsrc.Config
		want string
	}{
		{"shell", execsrc.Config{Cmd: "uptime -p", Interval: time.Second}, "exec:uptime -p"},
		{"argv", execsrc.Config{Argv: []string{"git", "status"}, Interval: time.Second}, "exec:git status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, err := execsrc.New(tt.cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := src.Identity(); got != tt.want {
				t.Errorf("Identity = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunEmitsScriptedOutput drives the source against the testkit exec stub,
// which is the portable way to script stdout, stderr and an exit code.
func TestRunEmitsScriptedOutput(t *testing.T) {
	src := stubSource(t, testkit.ExecScript{
		Stdout:   "deployment succeeded\n",
		Stderr:   "warning: slow\n",
		ExitCode: 3,
	}, nil)

	obs := firstObservation(t, src)
	if got := string(obs.Body); got != "deployment succeeded\n" {
		t.Errorf("Body = %q", got)
	}
	if obs.Source != "exec" {
		t.Errorf("Source = %q, want exec", obs.Source)
	}
	if obs.ID != "" {
		t.Errorf("ID = %q, want empty", obs.ID)
	}
	if obs.At.IsZero() {
		t.Error("At is the zero time")
	}
	if got := obs.Meta["exit_code"]; got != "3" {
		t.Errorf("exit_code = %q, want 3", got)
	}
	if got := obs.Meta["stderr"]; got != "warning: slow\n" {
		t.Errorf("stderr = %q", got)
	}
	if _, ok := obs.Meta["duration_ms"]; !ok {
		t.Error("duration_ms missing")
	}
	if _, ok := obs.Meta["skipped_ticks"]; ok {
		t.Error("skipped_ticks set on a run that skipped nothing")
	}
}

func TestRunEmitsZeroExitCode(t *testing.T) {
	src := stubSource(t, testkit.ExecScript{Stdout: "ok"}, nil)
	if got := firstObservation(t, src).Meta["exit_code"]; got != "0" {
		t.Errorf("exit_code = %q, want 0", got)
	}
}

// TestStderrTruncated proves a chatty command cannot grow an observation
// without bound.
func TestStderrTruncated(t *testing.T) {
	src := stubSource(t, testkit.ExecScript{
		Stderr: strings.Repeat("x", execsrc.StderrLimit+4096),
	}, nil)

	obs := firstObservation(t, src)
	if got := len(obs.Meta["stderr"]); got != execsrc.StderrLimit {
		t.Errorf("stderr length = %d, want %d", got, execsrc.StderrLimit)
	}
	if obs.Meta["stderr_truncated"] != "true" {
		t.Error("stderr_truncated not set")
	}
}

// TestMissingBinaryIsFatal pins the architectural rule: a command that cannot
// be started is fatal, not retryable.
func TestMissingBinaryIsFatal(t *testing.T) {
	src, err := execsrc.New(execsrc.Config{
		Argv:     []string{"montitaur-no-such-binary-exists"},
		Interval: time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	runErr := src.Run(ctx, make(chan source.Observation, 1))
	if !source.IsFatal(runErr) {
		t.Fatalf("Run = %v, want a fatal error", runErr)
	}
}

func TestRunRepeatsOnInterval(t *testing.T) {
	src := stubSource(t, testkit.ExecScript{Stdout: "tick"}, func(cfg *execsrc.Config) {
		cfg.Interval = time.Millisecond
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := make(chan source.Observation, 3)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	for i := range 3 {
		select {
		case obs := <-out:
			if string(obs.Body) != "tick" {
				t.Errorf("observation %d body = %q", i, obs.Body)
			}
		case <-ctx.Done():
			t.Fatalf("only got %d observations", i)
		}
	}
	cancel()
	<-done
}

// TestRunReturnsPromptlyOnCancel covers the plain case; the process-group
// teardown it implies is proved in the unix-only tests.
func TestRunReturnsPromptlyOnCancel(t *testing.T) {
	src := stubSource(t, testkit.ExecScript{Stdout: "ok"}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan source.Observation, 1)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	<-out
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Errorf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return promptly after cancel")
	}
}

// stubSource returns a source that runs the testkit exec stub. The script
// travels to the child through the env allowlist, which also proves EnvPass
// works on every platform.
func stubSource(t *testing.T, script testkit.ExecScript, mutate func(*execsrc.Config)) *execsrc.Source {
	t.Helper()
	stub := testkit.NewExecStub(t, script)
	var scripted string
	for _, kv := range stub.Env {
		if after, ok := strings.CutPrefix(kv, testkit.ExecStubEnv+"="); ok {
			scripted = after
		}
	}
	if scripted == "" {
		t.Fatal("exec stub carried no script in its environment")
	}
	t.Setenv(testkit.ExecStubEnv, scripted)

	cfg := execsrc.Config{
		Argv:     []string{stub.Path},
		Interval: time.Hour,
		EnvPass:  []string{testkit.ExecStubEnv},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	src, err := execsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return src
}

// firstObservation runs src until it emits once, then stops it.
func firstObservation(t *testing.T, src *execsrc.Source) source.Observation {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out := make(chan source.Observation, 1)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	select {
	case obs := <-out:
		cancel()
		<-done
		return obs
	case err := <-done:
		t.Fatalf("Run returned before emitting: %v", err)
		return source.Observation{}
	}
}
