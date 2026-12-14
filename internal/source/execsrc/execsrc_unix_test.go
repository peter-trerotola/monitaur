//go:build unix

package execsrc_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/execsrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// TestShellExitCode proves a non-zero exit is an observation, not an error.
func TestShellExitCode(t *testing.T) {
	src := newSource(t, execsrc.Config{
		Cmd:      "printf body; printf oops >&2; exit 7",
		Interval: time.Hour,
	})

	obs := firstObservation(t, src)
	if string(obs.Body) != "body" {
		t.Errorf("Body = %q, want body", obs.Body)
	}
	if got := obs.Meta["exit_code"]; got != "7" {
		t.Errorf("exit_code = %q, want 7", got)
	}
	if got := obs.Meta["stderr"]; got != "oops" {
		t.Errorf("stderr = %q, want oops", got)
	}
}

// TestEnvAllowlist proves the parent environment is stripped: an allowlisted
// variable reaches the child, a secret one does not.
func TestEnvAllowlist(t *testing.T) {
	t.Setenv("MONTITAUR_TEST_ALLOWED", "visible")
	t.Setenv("MONTITAUR_TEST_SECRET", "hunter2")

	src := newSource(t, execsrc.Config{
		Cmd:      `printf '%s|%s|%s' "$MONTITAUR_TEST_ALLOWED" "$MONTITAUR_TEST_SECRET" "${PATH:+haspath}"`,
		Interval: time.Hour,
		EnvPass:  []string{"MONTITAUR_TEST_ALLOWED"},
	})

	if got := string(firstObservation(t, src).Body); got != "visible||haspath" {
		t.Errorf("child env = %q, want %q", got, "visible||haspath")
	}
}

func TestDirIsHonoured(t *testing.T) {
	dir := t.TempDir()
	src := newSource(t, execsrc.Config{Cmd: "pwd -P", Interval: time.Hour, Dir: dir})

	got := strings.TrimSpace(string(firstObservation(t, src).Body))
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if got != want {
		t.Errorf("working directory = %q, want %q", got, want)
	}
}

// TestTimeoutKillsRun proves a per-run timeout ends the run and still produces
// an observation.
func TestTimeoutKillsRun(t *testing.T) {
	src := newSource(t, execsrc.Config{
		Cmd:       "sleep 30",
		Interval:  time.Hour,
		Timeout:   50 * time.Millisecond,
		KillGrace: 50 * time.Millisecond,
	})

	start := time.Now()
	obs := firstObservation(t, src)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("timed-out run took %s", elapsed)
	}
	if obs.Meta["timed_out"] != "true" {
		t.Errorf("timed_out = %q, want true", obs.Meta["timed_out"])
	}
	if got := obs.Meta["exit_code"]; got != "-1" {
		t.Errorf("exit_code = %q, want -1 for a signalled command", got)
	}
}

// TestCancelKillsProcessGroup spawns a shell with a backgrounded grandchild
// and proves that cancelling the context reaps the whole group, not just the
// direct child.
func TestCancelKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	src := newSource(t, execsrc.Config{
		Cmd:       "sleep 30 & printf '%s %s' \"$$\" \"$!\" > " + pidFile + "; wait",
		Interval:  time.Hour,
		KillGrace: 50 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, make(chan source.Observation, 1)) }()

	pids := waitForPIDs(t, pidFile)
	// A pid alone does not identify a process for long: Linux hands the
	// number back out, and the probe below must not mistake whoever gets it
	// next for the processes this test spawned. The start time pins the pid
	// to this use of it.
	bornAt := make([]string, len(pids))
	for i, pid := range pids {
		bornAt[i] = procField(pid, procStatStartTime)
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return promptly after cancel")
	}

	// Both the shell and its backgrounded grandchild must have stopped
	// running. The shell is ours, so it is also reaped — Wait always runs.
	// The grandchild is not ours: once the group signal lands it reparents
	// to pid 1, and reaping it is pid 1's job, not something waitpid can
	// reach from here. Under an init that reaps it vanishes; under a pid 1
	// that does not — `go test` itself, which is pid 1 in a container — it
	// lingers as a zombie, and signal 0 to a zombie still succeeds. So the
	// probe asks whether the process is still running, which a zombie is
	// not.
	//
	// Each pid gets its own budget: a shared deadline lets the first pid
	// spend all of it and leaves the second none.
	for i, pid := range pids {
		deadline := time.Now().Add(5 * time.Second)
		for !stopped(pid, bornAt[i]) {
			if time.Now().After(deadline) {
				t.Errorf("pid %d still running after cancel (state %q, comm %q)",
					pid, procField(pid, procStatState), procComm(pid))
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// The direct child is ours to reap, so it must be gone outright rather
	// than a zombie. That is the no-zombie guarantee this package owns.
	if err := syscall.Kill(pids[0], 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("the shell pid %d was not reaped (kill 0 = %v), want ESRCH", pids[0], err)
	}
}

// /proc/<pid>/stat field numbers, as numbered by proc(5).
const (
	procStatState     = 3
	procStatStartTime = 22
)

// stopped reports whether pid is no longer a running instance of the process
// the test spawned with start time bornAt: gone outright, a zombie awaiting an
// init that has not reaped it, or a pid that has since been handed to somebody
// else.
func stopped(pid int, bornAt string) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	if runtime.GOOS != "linux" {
		// Elsewhere there is no /proc, and also no non-reaping pid 1 to
		// worry about, so ESRCH above is the whole answer.
		return false
	}
	state := procField(pid, procStatState)
	if state == "" {
		// No /proc entry: the kernel removes it when the process is
		// reaped, so this says what ESRCH says. The kill probe above
		// can still have caught it a moment earlier, while it was a
		// zombie, and answering "still running" to that was wrong.
		return true
	}
	if bornAt != "" && procField(pid, procStatStartTime) != bornAt {
		// The pid was recycled, which means ours is long gone.
		return true
	}
	// The kill probe cannot tell a zombie from a running process, and a
	// zombie is not running.
	return state == "Z"
}

// procField returns one field of /proc/<pid>/stat, numbered as in proc(5), or
// "" if the pid has no entry. comm (field 2) may itself hold spaces and
// parentheses, so the fields are counted from the last ')'.
func procField(pid, n int) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(string(raw), ')')
	if i < 0 {
		return ""
	}
	fields := strings.Fields(string(raw)[i+1:])
	if n < procStatState || n-procStatState >= len(fields) {
		return ""
	}
	return fields[n-procStatState]
}

// procComm returns the pid's command name, for failure messages: it says
// whether a pid that is still alive is the process this test spawned or an
// unrelated one that inherited the number.
func procComm(pid int) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// TestOverlapSkipsTicks drives the interval from the manual clock, so the skip
// count is exact rather than timing-dependent.
func TestOverlapSkipsTicks(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	clk := testkit.NewClock(time.Time{})
	src := newSource(t, execsrc.Config{
		Cmd:      "while [ ! -f " + gate + " ]; do sleep 0.01; done; printf done",
		Interval: time.Minute,
		Clock:    clk,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make(chan source.Observation, 2)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	// Two ticks land while the first run is still blocked on the gate, so
	// both are skipped rather than queued.
	for range 2 {
		clk.BlockUntil(1)
		clk.Advance(time.Minute)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatalf("open the gate: %v", err)
	}

	select {
	case obs := <-out:
		if string(obs.Body) != "done" {
			t.Errorf("Body = %q, want done", obs.Body)
		}
		if got := obs.Meta["skipped_ticks"]; got != "2" {
			t.Errorf("skipped_ticks = %q, want 2", got)
		}
	case err := <-done:
		t.Fatalf("Run returned before emitting: %v", err)
	}

	// The counter resets, so the next emission reports no skips.
	clk.BlockUntil(1)
	clk.Advance(time.Minute)
	select {
	case obs := <-out:
		if got, ok := obs.Meta["skipped_ticks"]; ok {
			t.Errorf("skipped_ticks = %q on the second run, want absent", got)
		}
	case err := <-done:
		t.Fatalf("Run returned before the second emission: %v", err)
	}
	cancel()
	<-done
}

// TestDurationUsesInjectedClock proves the reported duration comes from the
// clock the caller injected, not the wall clock.
func TestDurationUsesInjectedClock(t *testing.T) {
	clk := testkit.NewClock(time.Time{})
	src := newSource(t, execsrc.Config{Cmd: "true", Interval: time.Hour, Clock: clk})

	obs := firstObservation(t, src)
	if got := obs.Meta["duration_ms"]; got != "0" {
		t.Errorf("duration_ms = %q, want 0 from a frozen clock", got)
	}
	if _, err := strconv.Atoi(obs.Meta["duration_ms"]); err != nil {
		t.Errorf("duration_ms is not a number: %v", err)
	}
}

func newSource(t *testing.T, cfg execsrc.Config) *execsrc.Source {
	t.Helper()
	src, err := execsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return src
}

// waitForPIDs reads the two pids the scripted shell wrote once both are there.
func waitForPIDs(t *testing.T, path string) []int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) == 2 {
				pids := make([]int, 0, 2)
				for _, f := range fields {
					pid, err := strconv.Atoi(f)
					if err != nil {
						t.Fatalf("bad pid %q: %v", f, err)
					}
					pids = append(pids, pid)
				}
				return pids
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the scripted command never wrote its pids to %s", path)
	return nil
}
