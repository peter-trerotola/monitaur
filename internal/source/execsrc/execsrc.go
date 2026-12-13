// Package execsrc observes the outside world by running an external command
// on a fixed interval and reporting what it printed.
//
// Every tick runs the command once and emits exactly one
// [source.Observation]: the command's standard output as the body, with its
// exit status, truncated standard error and wall-clock duration in Meta. A
// non-zero exit is not an error — it is an observation, and matchers decide
// what it means. Only a command that cannot be started at all (a missing
// binary, an unusable working directory) is a [source.FatalError].
//
// The package contains no retry or backoff policy; the engine owns that.
package execsrc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "exec"

// StderrLimit is the maximum number of bytes of standard error kept in
// Meta["stderr"]; anything beyond it is discarded.
const StderrLimit = 8 << 10

// DefaultKillGrace is how long a command gets to exit after SIGTERM before it
// is killed outright.
const DefaultKillGrace = 2 * time.Second

// Config describes an exec source.
type Config struct {
	// Cmd is a shell command line, run via `sh -c` on unix and `cmd /C` on
	// Windows. Exactly one of Cmd or Argv must be set.
	Cmd string
	// Argv is a command and its arguments, executed directly with no shell
	// involved. Exactly one of Cmd or Argv must be set.
	Argv []string
	// Interval is the delay between the start of one tick and the next. It
	// must be positive.
	Interval time.Duration
	// Clock is the time source for ticking, timeouts and timestamps. It
	// defaults to the wall clock.
	Clock clock.Clock
	// EnvPass lists parent environment variables forwarded to the child in
	// addition to a minimal base (PATH, HOME, TMPDIR). Everything else in
	// the parent environment is stripped, so secrets are not inherited by
	// accident. A name that is unset in the parent is simply absent.
	EnvPass []string
	// Dir is the child's working directory. Empty means the parent's.
	Dir string
	// Timeout bounds a single run. Non-positive means no limit.
	Timeout time.Duration
	// KillGrace is how long the process group has to exit after SIGTERM
	// before it is SIGKILLed. Non-positive means [DefaultKillGrace].
	KillGrace time.Duration
}

// Source runs a command on an interval and emits one observation per run.
//
// It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate run; see
	// [source.Poker].
	source.Kicker

	cfg    Config
	clk    clock.Clock
	argv   []string
	target string
	env    []string
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
func New(cfg Config) (*Source, error) {
	switch {
	case cfg.Cmd == "" && len(cfg.Argv) == 0:
		return nil, errors.New("execsrc: one of Cmd or Argv is required")
	case cfg.Cmd != "" && len(cfg.Argv) != 0:
		return nil, errors.New("execsrc: Cmd and Argv are mutually exclusive")
	case cfg.Interval <= 0:
		return nil, fmt.Errorf("execsrc: Interval must be positive, got %s", cfg.Interval)
	}

	argv := cfg.Argv
	target := strings.Join(cfg.Argv, " ")
	if cfg.Cmd != "" {
		argv = shellArgv(cfg.Cmd)
		target = cfg.Cmd
	}
	if argv[0] == "" {
		return nil, errors.New("execsrc: empty command name")
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	return &Source{
		cfg:    cfg,
		clk:    clk,
		argv:   argv,
		target: target,
		env:    childEnv(cfg.EnvPass),
	}, nil
}

// Identity returns a stable identifier such as `exec:uptime -p`.
func (s *Source) Identity() string { return SourceKind + ":" + s.target }

// Run ticks until ctx is done, emitting one observation per completed run.
//
// If a run is still going when the next tick fires, that tick is skipped; the
// number of skipped ticks is reported in Meta["skipped_ticks"] of the next
// emission. Cancelling ctx kills the running command's process group and
// returns promptly.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	done := make(chan runResult, 1)
	running := false
	skipped := 0
	// start launches one run, unless one is already going — a tick that
	// lands mid-run is skipped, and so is a poke.
	start := func() {
		if running {
			skipped++
			return
		}
		running = true
		go func() { done <- s.runOnce(ctx) }()
	}
	// The first tick fires immediately; later ones are one interval apart.
	tick := s.clk.After(0)

	for {
		select {
		case <-ctx.Done():
			if running {
				// The run observes the same ctx, so it is
				// already tearing its process group down.
				<-done
			}
			return ctx.Err()

		case <-tick:
			tick = s.clk.After(s.cfg.Interval)
			start()

		case <-s.Kicked():
			// An operator poked --check: run now, and restart the
			// cadence from here.
			tick = s.clk.After(s.cfg.Interval)
			start()

		case res := <-done:
			running = false
			if res.fatal != nil {
				return res.fatal
			}
			if skipped > 0 {
				res.obs.Meta["skipped_ticks"] = strconv.Itoa(skipped)
				skipped = 0
			}
			select {
			case out <- res.obs:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// runResult is what one run produced: either an observation or a fatal error.
type runResult struct {
	obs   source.Observation
	fatal error
}

// runOnce executes the command once and turns the outcome into an observation.
func (s *Source) runOnce(ctx context.Context) runResult {
	var stdout bytes.Buffer
	stderr := &cappedBuffer{limit: StderrLimit}

	cmd := exec.Command(s.argv[0], s.argv[1:]...) //nolint:gosec // running a configured command is the point
	cmd.Env = s.env
	cmd.Dir = s.cfg.Dir
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	setProcessGroup(cmd)

	start := s.clk.Now()
	if err := cmd.Start(); err != nil {
		// A command that cannot be started at all will not start on a
		// later tick either, so this is fatal rather than retryable.
		return runResult{fatal: source.Fatal(fmt.Errorf("execsrc: start %s: %w", s.target, err))}
	}

	// Wait's error is the child's exit status, and a non-zero exit is an
	// observation rather than a failure here, so the status is read off
	// ProcessState below and the channel only reports that the child has
	// been reaped. Closing it also makes it safe to receive twice, which
	// terminate does.
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_ = cmd.Wait()
	}()

	var timeout <-chan time.Time
	if s.cfg.Timeout > 0 {
		timeout = s.clk.After(s.cfg.Timeout)
	}

	timedOut := false
	select {
	case <-waited:
	case <-ctx.Done():
		s.terminate(cmd, waited)
	case <-timeout:
		timedOut = true
		s.terminate(cmd, waited)
	}

	meta := map[string]string{
		"exit_code":   strconv.Itoa(exitCode(cmd)),
		"stderr":      stderr.String(),
		"duration_ms": strconv.FormatInt(int64(s.clk.Now().Sub(start)/time.Millisecond), 10),
	}
	if stderr.Truncated() {
		meta["stderr_truncated"] = "true"
	}
	if timedOut {
		meta["timed_out"] = "true"
	}
	return runResult{obs: source.Observation{
		Source: SourceKind,
		Target: s.target,
		At:     s.clk.Now(),
		Body:   stdout.Bytes(),
		Meta:   meta,
	}}
}

// terminate tears the command's process group down, escalating from a polite
// signal to an unconditional kill after the configured grace period, and
// always reaps the child so no zombie is left behind.
func (s *Source) terminate(cmd *exec.Cmd, waited <-chan struct{}) {
	terminateGroup(cmd)

	grace := s.cfg.KillGrace
	if grace <= 0 {
		grace = DefaultKillGrace
	}
	select {
	case <-waited:
		return
	case <-s.clk.After(grace):
	}

	killGroup(cmd)
	<-waited
}

// exitCode reports the child's exit status, or -1 if it was signalled or never
// reached an exit.
func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
}

// childEnv builds the child's environment: a minimal base plus the allowlisted
// parent variables, with everything else stripped.
func childEnv(pass []string) []string {
	seen := make(map[string]bool, len(baseEnvKeys)+len(pass))
	env := make([]string, 0, len(baseEnvKeys)+len(pass))
	for _, key := range append(append([]string{}, baseEnvKeys...), pass...) {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// cappedBuffer collects at most limit bytes and remembers that it dropped the
// rest, so a chatty command cannot grow an observation without bound.
type cappedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

// Write implements io.Writer, keeping only what fits within the limit.
func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room > 0 {
		if len(p) <= room {
			return c.buf.Write(p)
		}
		if _, err := c.buf.Write(p[:room]); err != nil {
			return 0, err
		}
	}
	c.truncated = true
	// Report the full length: the command is not at fault for our cap.
	return len(p), nil
}

// String returns the bytes kept.
func (c *cappedBuffer) String() string { return c.buf.String() }

// Truncated reports whether anything was dropped.
func (c *cappedBuffer) Truncated() bool { return c.truncated }
