// Package filesrc observes the local filesystem and turns what it sees into
// [source.Observation] values: one per appended line in "lines" mode, or one
// whole-file snapshot per change in "content" mode.
//
// The watcher deliberately watches the *parent directory* of the target rather
// than the target itself. Editors and log rotators rarely write in place: they
// write a temporary file and rename it over the target, or delete and recreate
// it. An inotify/kqueue watch on the file follows the old inode and goes deaf;
// a watch on the directory keeps seeing the names, so a rename-over or a
// delete-recreate is just another event to re-arm on.
//
// In keeping with the source contract, this package holds no retry or backoff
// policy. A watcher failure is returned as-is so the engine can retry it; a
// condition no amount of waiting will fix — a target whose parent directory
// does not exist and therefore cannot be watched — is wrapped in
// [source.Fatal].
package filesrc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/fsnotify/fsnotify"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// Kind is the value every observation carries in [source.Observation.Source].
const Kind = "file"

// Mode selects what a file change is reported as.
type Mode string

const (
	// ModeLines emits one observation per newly completed line.
	ModeLines Mode = "lines"
	// ModeContent emits one observation holding the whole file whenever
	// its contents change.
	ModeContent Mode = "content"
)

// DefaultPollInterval is used when [Config.Poll] is set without a
// [Config.PollInterval].
const DefaultPollInterval = time.Second

// Config describes what to watch and how to report it.
type Config struct {
	// Path is a file path or a doublestar glob such as
	// "/var/log/**/*.log". A glob matches files that appear later, too.
	Path string
	// Mode is [ModeLines] (the default) or [ModeContent].
	Mode Mode
	// Poll selects the stat-and-read fallback instead of filesystem
	// notifications. Use it on filesystems where notifications are not
	// delivered, such as many network mounts.
	Poll bool
	// PollInterval is how often to stat when Poll is set. Zero means
	// [DefaultPollInterval].
	PollInterval time.Duration
	// FromStart reads a file that already exists from byte zero. The
	// default starts at end-of-file, so only what happens from now on is
	// observed. Files that appear *after* the source starts are always
	// read from the beginning, regardless of this setting.
	FromStart bool
	// Clock supplies observation timestamps and the poll ticker. Zero means
	// the wall clock.
	Clock clock.Clock
}

// Source observes one path or glob. It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate scan; see
	// [source.Poker]. Both modes honour it: the poll loop scans now, and
	// the watcher scans without waiting for a filesystem event.
	source.Kicker

	cfg      Config
	clk      clock.Clock
	interval time.Duration

	// base is the deepest directory prefix of Path that contains no glob
	// metacharacters; pattern is the remainder. For a plain path, pattern
	// is the file name.
	base    string
	pattern string
	// recursive is true when the pattern can match below base, so
	// subdirectories need watching too.
	recursive bool

	states  map[string]*fileState
	watched map[string]bool
	// replaced holds the names the watcher has seen created, removed or
	// renamed since the last scan. Their remembered read position belongs
	// to a file that is no longer the one under that name, and inode
	// identity cannot be relied on to notice: overlayfs and tmpfs both
	// hand a recreated file the inode the deleted one just freed, so a
	// delete-recreate of the same length looks to [os.SameFile] exactly
	// like a file that never changed. The event is the evidence; stat
	// alone is not.
	replaced map[string]bool
	primed   bool

	// ready, when set, is called once the source is armed and has done its
	// first scan. Tests use it to avoid writing to a file before the
	// watcher can see the write; production code leaves it nil.
	ready func()
}

// fileState is what the source remembers about one file between scans.
type fileState struct {
	// info is the stat from the last successful read, kept so that
	// [os.SameFile] can spot a rotation: same name, different inode.
	info os.FileInfo
	// offset is how far into the current file we have read.
	offset int64
	// partial holds bytes after the last newline, buffered until the line
	// is completed by a later write.
	partial []byte
	// hash is the digest of the contents last emitted in content mode.
	hash [sha256.Size]byte
	// seen is true once this file has been read at least once.
	seen bool
}

func (st *fileState) reset() {
	st.offset = 0
	st.partial = nil
	st.hash = [sha256.Size]byte{}
	st.seen = false
}

// New validates cfg and returns the source.
func New(cfg Config) (*Source, error) {
	if strings.TrimSpace(cfg.Path) == "" {
		return nil, errors.New("filesrc: Path is required")
	}
	switch cfg.Mode {
	case "":
		cfg.Mode = ModeLines
	case ModeLines, ModeContent:
	default:
		return nil, fmt.Errorf("filesrc: unknown mode %q", cfg.Mode)
	}
	if !doublestar.ValidatePattern(cfg.Path) {
		return nil, fmt.Errorf("filesrc: invalid path pattern %q", cfg.Path)
	}
	if cfg.PollInterval < 0 {
		return nil, fmt.Errorf("filesrc: negative poll interval %s", cfg.PollInterval)
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	interval := cfg.PollInterval
	if interval == 0 {
		interval = DefaultPollInterval
	}

	path := filepath.Clean(cfg.Path)
	base, pattern := doublestar.SplitPattern(filepath.ToSlash(path))
	if base == "" || base == "." {
		base = "."
	}

	s := &Source{
		cfg:       cfg,
		clk:       clk,
		interval:  interval,
		base:      filepath.FromSlash(base),
		pattern:   pattern,
		recursive: strings.Contains(pattern, "**") || strings.Contains(pattern, "/"),
		states:    map[string]*fileState{},
		watched:   map[string]bool{},
		replaced:  map[string]bool{},
	}
	return s, nil
}

// Identity returns a stable identifier such as "file:/var/log/app.log".
func (s *Source) Identity() string { return Kind + ":" + s.cfg.Path }

// Run observes until ctx is cancelled.
//
// It returns nil on cancellation, a plain error for a watcher failure the
// engine may retry, and a [source.FatalError] when the path cannot be watched
// at all.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	if err := s.prime(ctx, out); err != nil {
		return err
	}
	if s.cfg.Poll {
		return s.runPoll(ctx, out)
	}
	return s.runWatch(ctx, out)
}

// prime establishes the starting position. Unless FromStart is set, files that
// already exist are seeded at end-of-file so that pre-existing content is not
// replayed. It runs once per Source, so a retry after a watcher error resumes
// where the previous run left off instead of re-emitting.
func (s *Source) prime(ctx context.Context, out chan<- source.Observation) error {
	if s.primed {
		return nil
	}
	s.primed = true
	if s.cfg.FromStart {
		return s.scan(ctx, out)
	}
	for _, path := range s.matches() {
		fi, err := os.Stat(path)
		if err != nil || fi.IsDir() {
			continue
		}
		st := &fileState{info: fi, offset: fi.Size(), seen: true}
		if s.cfg.Mode == ModeContent {
			if data, err := os.ReadFile(path); err == nil {
				st.hash = sha256.Sum256(data)
			}
		}
		s.states[path] = st
	}
	return nil
}

func (s *Source) runWatch(ctx context.Context, out chan<- source.Observation) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("filesrc: new watcher: %w", err)
	}
	defer func() { _ = w.Close() }()

	if err := s.syncWatches(w); err != nil {
		return err
	}
	// A file may have changed between prime and the watch being armed.
	if err := s.scan(ctx, out); err != nil {
		return err
	}
	s.signalReady()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.Kicked():
			// An operator poked --check: scan now rather than
			// waiting for the next filesystem event.
			if err := s.scan(ctx, out); err != nil {
				return err
			}
		case ev, ok := <-w.Events:
			if !ok {
				return errors.New("filesrc: watcher event channel closed")
			}
			if err := s.handleEvent(w, ev); err != nil {
				return err
			}
			// One logical write arrives as a burst of events — a
			// truncate then a write, or a temp-file create then a
			// rename. Collect the burst for a short window and scan
			// once, so the read sees the finished file rather than
			// an intermediate state.
			quiet := s.clk.After(eventWindow)
		burst:
			for {
				select {
				case <-ctx.Done():
					return nil
				case ev, ok := <-w.Events:
					if !ok {
						return errors.New("filesrc: watcher event channel closed")
					}
					if err := s.handleEvent(w, ev); err != nil {
						return err
					}
				case err, ok := <-w.Errors:
					if !ok {
						return errors.New("filesrc: watcher error channel closed")
					}
					if err != nil {
						return fmt.Errorf("filesrc: watch %s: %w", s.base, err)
					}
				case <-quiet:
					break burst
				}
			}
			if err := s.scan(ctx, out); err != nil {
				return err
			}
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("filesrc: watcher error channel closed")
			}
			if err != nil {
				return fmt.Errorf("filesrc: watch %s: %w", s.base, err)
			}
		}
	}
}

// eventWindow is how long a burst of filesystem events is collected before
// scanning. It is a coalescing window, not a retry policy: the source still
// reacts to the first event, it just reads once the burst has settled.
const eventWindow = 25 * time.Millisecond

// handleEvent re-arms watches when the directory layout changed. A created
// directory inside a recursive pattern, or a recreated parent, must be armed
// before its contents can be seen.
//
// It also records the name itself as replaced, so the next scan reads whatever
// now answers to that name from byte zero rather than resuming at an offset
// into the file that used to.
func (s *Source) handleEvent(w *fsnotify.Watcher, ev fsnotify.Event) error {
	if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Remove) && !ev.Has(fsnotify.Rename) {
		return nil
	}
	s.replaced[filepath.Clean(ev.Name)] = true
	if err := s.syncWatches(w); err != nil && source.IsFatal(err) {
		return err
	}
	return nil
}

func (s *Source) runPoll(ctx context.Context, out chan<- source.Observation) error {
	s.signalReady()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.clk.After(s.interval):
		case <-s.Kicked():
			// An operator poked --check: scan now.
		}
		if err := s.scan(ctx, out); err != nil {
			return err
		}
	}
}

// syncWatches arms a watch on every directory the pattern can match in.
//
// The base directory is mandatory: if it cannot be watched because it does not
// exist, no amount of retrying will help and the error is fatal. Watches on
// subdirectories are best-effort — one vanishing mid-walk is ordinary.
func (s *Source) syncWatches(w *fsnotify.Watcher) error {
	dirs := []string{s.base}
	if s.recursive {
		dirs = append(dirs, s.subdirs()...)
	}
	for i, dir := range dirs {
		if s.watched[dir] {
			continue
		}
		if err := w.Add(dir); err != nil {
			if i == 0 {
				return source.Fatal(fmt.Errorf("filesrc: cannot watch %s: %w", dir, err))
			}
			continue
		}
		s.watched[dir] = true
	}
	// Forget watches whose directory is gone, so a recreated directory is
	// re-armed rather than assumed live.
	for dir := range s.watched {
		if _, err := os.Stat(dir); err != nil {
			delete(s.watched, dir)
			_ = w.Remove(dir)
		}
	}
	return nil
}

func (s *Source) subdirs() []string {
	var out []string
	_ = filepath.WalkDir(s.base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable subtree is skipped, not fatal
		}
		if d.IsDir() && path != s.base {
			out = append(out, path)
		}
		return nil
	})
	return out
}

// matches resolves the configured path to the concrete files present now.
func (s *Source) matches() []string {
	if !hasGlobMeta(s.cfg.Path) {
		return []string{filepath.Clean(s.cfg.Path)}
	}
	found, err := doublestar.FilepathGlob(filepath.ToSlash(filepath.Clean(s.cfg.Path)))
	if err != nil {
		return nil
	}
	return found
}

func hasGlobMeta(p string) bool { return strings.ContainsAny(p, "*?[{") }

// scan reads whatever is new in every matching file.
func (s *Source) scan(ctx context.Context, out chan<- source.Observation) error {
	for _, path := range s.matches() {
		if err := ctx.Err(); err != nil {
			// Cancellation is a clean stop, not a scan failure: the
			// caller asked us to go away, so the partial scan is
			// reported as success.
			return nil //nolint:nilerr // intentional: cancellation is a clean stop
		}
		if err := s.process(ctx, out, path); err != nil {
			return err
		}
	}
	// Whatever is left over named something the pattern does not match —
	// an editor's sibling temp file, say — so it is of no further
	// interest. Dropping it keeps the set bounded to one event burst.
	clear(s.replaced)
	return nil
}

func (s *Source) process(ctx context.Context, out chan<- source.Observation, path string) error {
	st := s.states[path]
	if s.replaced[path] {
		delete(s.replaced, path)
		// The watcher saw this name created, removed or renamed, so
		// anything answering to it now is a new file and is read from
		// its beginning. Clearing info also stops the [os.SameFile]
		// check below from vouching for a recycled inode.
		if st != nil {
			st.info = nil
			st.reset()
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		// A missing file is not an error: it may be mid-rename, or not
		// created yet. Forget where we were so that a recreated file is
		// read from its beginning.
		if st != nil {
			st.info = nil
			st.reset()
		}
		return nil
	}
	if fi.IsDir() {
		return nil
	}
	if st == nil {
		st = &fileState{}
		s.states[path] = st
	}
	// Same name, different file: a rotation or a rename-over. Start again
	// at byte zero of the new inode.
	if st.info != nil && !os.SameFile(st.info, fi) {
		st.reset()
	}
	// The file shrank: it was truncated in place.
	if fi.Size() < st.offset {
		st.reset()
	}
	st.info = fi

	if s.cfg.Mode == ModeContent {
		return s.readContent(ctx, out, path, fi, st)
	}
	return s.readLines(ctx, out, path, st)
}

// readLines emits one observation per completed line after st.offset, carrying
// the line's starting byte offset in Meta["offset"].
func (s *Source) readLines(ctx context.Context, out chan<- source.Observation, path string, st *fileState) error {
	f, err := os.Open(path)
	if err != nil {
		return nil //nolint:nilerr // transient during rename/recreate
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(st.offset, io.SeekStart); err != nil {
		return nil //nolint:nilerr // transient during truncation
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil //nolint:nilerr // transient during concurrent write
	}
	st.seen = true
	if len(data) == 0 {
		return nil
	}

	buf := append(st.partial, data...) //nolint:gocritic // intentional accumulate
	lineStart := st.offset - int64(len(st.partial))
	st.offset += int64(len(data))

	for {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimSuffix(buf[:i], []byte("\r"))
		obs := source.Observation{
			Source: Kind,
			Target: path,
			At:     s.clk.Now(),
			Body:   append([]byte(nil), line...),
			Meta:   map[string]string{"offset": strconv.FormatInt(lineStart, 10)},
		}
		if err := emit(ctx, out, obs); err != nil {
			return nil
		}
		lineStart += int64(i) + 1
		buf = buf[i+1:]
	}
	st.partial = append([]byte(nil), buf...)
	return nil
}

// readContent emits the whole file whenever its contents differ from what was
// last emitted. Reading after the event is its own debounce: a burst of write
// events collapses into a single observation of the final bytes.
func (s *Source) readContent(ctx context.Context, out chan<- source.Observation, path string, fi os.FileInfo, st *fileState) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil //nolint:nilerr // transient during rename/recreate
	}
	sum := sha256.Sum256(data)
	if st.seen && sum == st.hash {
		return nil
	}
	st.seen = true
	st.hash = sum
	st.offset = int64(len(data))

	obs := source.Observation{
		Source: Kind,
		Target: path,
		At:     s.clk.Now(),
		Body:   data,
		Meta:   map[string]string{"size": strconv.FormatInt(fi.Size(), 10)},
	}
	// emit fails only when ctx is cancelled, which is a clean stop: the
	// file's state is already recorded, so a dropped observation on the way
	// out is not a processing failure.
	_ = emit(ctx, out, obs)
	return nil
}

func (s *Source) signalReady() {
	if s.ready != nil {
		s.ready()
	}
}

func emit(ctx context.Context, out chan<- source.Observation, obs source.Observation) error {
	select {
	case out <- obs:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// compile-time assertion that Source satisfies the frozen contract.
var _ source.Source = (*Source)(nil)
