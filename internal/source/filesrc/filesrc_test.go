package filesrc

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// settle is how long a test waits for a filesystem notification to be
// delivered and read. Generous enough for a loaded CI machine, short enough
// that a genuinely missed event fails the test rather than hanging it.
const settle = 1500 * time.Millisecond

// harness runs a source in the background and collects its observations.
type harness struct {
	t    *testing.T
	out  chan source.Observation
	errc chan error
	stop context.CancelFunc
}

func start(t *testing.T, cfg Config) *harness {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		t:    t,
		out:  make(chan source.Observation, 256),
		errc: make(chan error, 1),
		stop: cancel,
	}
	ready := make(chan struct{})
	s.ready = func() { close(ready) }
	go func() { h.errc <- s.Run(ctx, h.out) }()
	select {
	case <-ready:
	case err := <-h.errc:
		t.Fatalf("Run returned before it was ready: %v", err)
	case <-time.After(settle):
		t.Fatal("source never became ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.errc:
		case <-time.After(settle):
			t.Error("Run did not return after cancellation")
		}
	})
	return h
}

// next waits for one observation, failing the test if none arrives.
func (h *harness) next() source.Observation {
	h.t.Helper()
	select {
	case obs := <-h.out:
		return obs
	case err := <-h.errc:
		h.t.Fatalf("Run returned early: %v", err)
	case <-time.After(settle):
		h.t.Fatal("timed out waiting for an observation")
	}
	return source.Observation{}
}

// bodies waits for n observations and returns their bodies as strings.
func (h *harness) bodies(n int) []string {
	h.t.Helper()
	got := make([]string, 0, n)
	for range n {
		got = append(got, string(h.next().Body))
	}
	return got
}

// expectQuiet asserts that nothing further arrives.
func (h *harness) expectQuiet() {
	h.t.Helper()
	select {
	case obs := <-h.out:
		h.t.Fatalf("unexpected observation %q", obs.Body)
	case <-time.After(250 * time.Millisecond):
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func appendTo(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	if _, err := f.WriteString(data); err != nil {
		t.Fatalf("append %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"empty path", Config{}, false},
		{"blank path", Config{Path: "   "}, false},
		{"unknown mode", Config{Path: "/tmp/x", Mode: Mode("bytes")}, false},
		{"negative interval", Config{Path: "/tmp/x", PollInterval: -time.Second}, false},
		{"bad pattern", Config{Path: "/tmp/[a-"}, false},
		{"plain path", Config{Path: "/tmp/x"}, true},
		{"glob", Config{Path: "/tmp/**/*.log", Mode: ModeContent}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New(tc.cfg)
			if tc.ok && err != nil {
				t.Fatalf("New: unexpected error %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("New: expected an error")
			}
		})
	}
}

func TestIdentityIsStable(t *testing.T) {
	t.Parallel()
	s, err := New(Config{Path: "/var/log/app.log"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := s.Identity()
	if want := "file:/var/log/app.log"; got != want {
		t.Fatalf("Identity() = %q, want %q", got, want)
	}
	// Stable across repeated calls on one source...
	if again := s.Identity(); again != got {
		t.Fatalf("Identity() = %q on a second call, want %q", again, got)
	}
	// ...and a function of the config alone, not of the instance: the
	// engine dedupes state by identity across restarts.
	other, err := New(Config{Path: "/var/log/app.log"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if other.Identity() != got {
		t.Fatalf("Identity() = %q for an equivalent source, want %q", other.Identity(), got)
	}
}

func TestLinesAppended(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "old line\n")

	h := start(t, Config{Path: path, Mode: ModeLines})
	// Default is end-of-file, so the pre-existing line must not replay.
	appendTo(t, path, "first\nsecond\n")

	if got := h.bodies(2); got[0] != "first" || got[1] != "second" {
		t.Fatalf("bodies = %q, want [first second]", got)
	}
}

func TestLinesFromStartReplaysExistingContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "a\nb\n")

	h := start(t, Config{Path: path, FromStart: true})
	got := h.bodies(2)
	if got[0] != "a" || got[1] != "b" {
		t.Fatalf("bodies = %q, want [a b]", got)
	}
	h.expectQuiet()
}

func TestLinesOffsetMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "")

	h := start(t, Config{Path: path, FromStart: true})
	appendTo(t, path, "ab\ncde\n")

	first := h.next()
	second := h.next()
	if first.Source != Kind || first.Target != path {
		t.Fatalf("observation = %+v, want source %q target %q", first, Kind, path)
	}
	if first.ID != "" {
		t.Fatalf("ID = %q, want empty (lines are not dedupable)", first.ID)
	}
	if first.Meta["offset"] != "0" {
		t.Fatalf("first offset = %q, want 0", first.Meta["offset"])
	}
	if second.Meta["offset"] != "3" {
		t.Fatalf("second offset = %q, want 3", second.Meta["offset"])
	}
}

func TestLinesPartialLineIsBuffered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "")

	h := start(t, Config{Path: path, FromStart: true})
	appendTo(t, path, "half")
	h.expectQuiet()
	appendTo(t, path, "-done\n")

	if got := string(h.next().Body); got != "half-done" {
		t.Fatalf("body = %q, want half-done", got)
	}
}

func TestAtomicRenameWriteIsObserved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "before\n")

	h := start(t, Config{Path: path, FromStart: true})
	if got := h.bodies(1); got[0] != "before" {
		t.Fatalf("bodies = %q, want [before]", got)
	}

	// The editor-save pattern: write a sibling temp file, rename it over
	// the target. The watched inode is replaced entirely.
	tmp := filepath.Join(dir, ".app.log.tmp")
	write(t, tmp, "before\nafter\n")
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// The new inode is read from byte zero, so both lines are restated.
	if got := h.bodies(2); got[0] != "before" || got[1] != "after" {
		t.Fatalf("bodies = %q, want [before after]", got)
	}
}

func TestDeleteThenRecreateIsObserved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "")

	h := start(t, Config{Path: path, FromStart: true})
	appendTo(t, path, "one\n")
	if got := h.bodies(1); got[0] != "one" {
		t.Fatalf("bodies = %q, want [one]", got)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	write(t, path, "two\n")

	if got := h.bodies(1); got[0] != "two" {
		t.Fatalf("after recreate bodies = %q, want [two]", got)
	}
}

func TestTruncationResetsOffset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "")

	h := start(t, Config{Path: path, FromStart: true})
	appendTo(t, path, "aaaa\nbbbb\n")
	if got := h.bodies(2); got[1] != "bbbb" {
		t.Fatalf("bodies = %q, want [aaaa bbbb]", got)
	}

	// Truncate in place (same inode, smaller size) and write a short line.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := f.WriteString("c\n"); err != nil {
		t.Fatalf("write after truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if got := h.bodies(1); got[0] != "c" {
		t.Fatalf("after truncation bodies = %q, want [c]", got)
	}
}

func TestGlobPicksUpNewFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := start(t, Config{Path: filepath.Join(dir, "*.log"), FromStart: true})

	write(t, filepath.Join(dir, "ignored.txt"), "nope\n")
	write(t, filepath.Join(dir, "a.log"), "from-a\n")
	write(t, filepath.Join(dir, "b.log"), "from-b\n")

	got := h.bodies(2)
	sort.Strings(got)
	if got[0] != "from-a" || got[1] != "from-b" {
		t.Fatalf("bodies = %q, want [from-a from-b]", got)
	}
	h.expectQuiet()
}

func TestGlobRecursesIntoNewDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := start(t, Config{Path: filepath.Join(dir, "**", "*.log"), FromStart: true})

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Give the watcher a moment to arm the new directory before writing
	// into it; without notifications for the directory itself the write
	// would be invisible until the next event.
	time.Sleep(100 * time.Millisecond)
	write(t, filepath.Join(sub, "deep.log"), "deep\n")

	if got := h.bodies(1); got[0] != "deep" {
		t.Fatalf("bodies = %q, want [deep]", got)
	}
}

func TestContentModeEmitsWholeFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	write(t, path, `{"v":1}`)

	h := start(t, Config{Path: path, Mode: ModeContent})
	write(t, path, `{"v":2}`)

	obs := h.next()
	if string(obs.Body) != `{"v":2}` {
		t.Fatalf("body = %q, want {\"v\":2}", obs.Body)
	}
	if obs.Meta["size"] != "7" {
		t.Fatalf("size = %q, want 7", obs.Meta["size"])
	}

	// An identical rewrite is not a change, so it is not restated.
	write(t, path, `{"v":2}`)
	h.expectQuiet()
}

func TestContentModeFromStartEmitsInitialContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	write(t, path, "hello")

	h := start(t, Config{Path: path, Mode: ModeContent, FromStart: true})
	if got := string(h.next().Body); got != "hello" {
		t.Fatalf("body = %q, want hello", got)
	}
}

func TestPollModeMatchesWatchSemantics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "old\n")

	clk := testkit.NewClock(time.Time{})
	s, err := New(Config{
		Path:         path,
		Poll:         true,
		PollInterval: 30 * time.Second,
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan source.Observation, 16)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()

	// Wait for the first tick to be pending, so the append below cannot
	// race ahead of the timer it is meant to be seen by.
	clk.BlockUntil(1)
	appendTo(t, path, "polled\n")
	clk.Advance(30 * time.Second)

	select {
	case obs := <-out:
		if string(obs.Body) != "polled" {
			t.Fatalf("body = %q, want polled", obs.Body)
		}
		if obs.At != clk.Now() {
			t.Fatalf("At = %v, want the injected clock's time %v", obs.At, clk.Now())
		}
	case err := <-errc:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(settle):
		t.Fatal("timed out waiting for a polled observation")
	}

	// A truncation is noticed by the poller too.
	clk.BlockUntil(1)
	write(t, path, "x\n")
	clk.Advance(30 * time.Second)
	select {
	case obs := <-out:
		if string(obs.Body) != "x" {
			t.Fatalf("after truncation body = %q, want x", obs.Body)
		}
	case <-time.After(settle):
		t.Fatal("timed out waiting for the truncated-file observation")
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run after cancel = %v, want nil", err)
		}
	case <-time.After(settle):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestMissingParentDirectoryIsFatal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "no-such-dir", "app.log")

	s, err := New(Config{Path: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Run(context.Background(), make(chan source.Observation, 1))
	if err == nil {
		t.Fatal("Run = nil, want a fatal error")
	}
	if !source.IsFatal(err) {
		t.Fatalf("Run = %v, want a source.FatalError", err)
	}
	if !strings.Contains(err.Error(), "cannot watch") {
		t.Fatalf("error %q should say what could not be watched", err)
	}
}

func TestPollModeToleratesMissingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "later.log")

	clk := testkit.NewClock(time.Time{})
	s, err := New(Config{Path: path, Poll: true, PollInterval: time.Second, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan source.Observation, 4)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()

	clk.BlockUntil(1)
	clk.Advance(time.Second)
	clk.BlockUntil(1)
	write(t, path, "appeared\n")
	clk.Advance(time.Second)

	select {
	case obs := <-out:
		if string(obs.Body) != "appeared" {
			t.Fatalf("body = %q, want appeared", obs.Body)
		}
	case err := <-errc:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(settle):
		t.Fatal("timed out waiting for the late-created file")
	}
}

func TestCancelStopsCleanlyWithoutLeakingGoroutines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	write(t, path, "")

	before := runtime.NumGoroutine()

	for _, poll := range []bool{false, true} {
		s, err := New(Config{Path: path, Poll: poll, PollInterval: time.Millisecond})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		out := make(chan source.Observation, 8)
		errc := make(chan error, 1)
		go func() { errc <- s.Run(ctx, out) }()
		appendTo(t, path, "line\n")
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Fatalf("poll=%v: Run = %v, want nil on cancellation", poll, err)
			}
		case <-time.After(settle):
			t.Fatalf("poll=%v: Run did not return after cancellation", poll)
		}
	}

	// fsnotify's own goroutines unwind asynchronously after Close, so give
	// the count a moment to come back down before declaring a leak.
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before {
		t.Fatalf("goroutines after cancellation = %d, want <= %d", got, before)
	}
}
