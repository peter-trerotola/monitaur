// Package state persists a monitaurus run's delivery state so that a run that
// is killed mid-flight can resume without losing or duplicating events.
//
// The guarantee is at-least-once delivery with an acknowledgement cursor. For
// every match event the store assigns a sequence number, appends the event to
// the unacknowledged list and checkpoints to disk *before* the event is
// printed. If the process dies between the checkpoint and the write to stdout,
// the next run finds the event still unacknowledged and re-emits it with
// replay set. The consumer collapses the duplicate by passing the highest
// sequence number it has processed back as --ack N.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/event"
)

// Version is the state-file schema version. It is written to every file so a
// future release can migrate or reject old state rather than misreading it.
const Version = 1

// State is the on-disk record of a run's delivery progress.
type State struct {
	// Version is the state-file schema version, always [Version] on write.
	Version int `json:"version"`
	// RunID identifies the run this file belongs to.
	RunID string `json:"run_id"`
	// LastSeq is the highest sequence number assigned so far.
	LastSeq int `json:"last_seq"`
	// Acked is the highest sequence number the consumer has acknowledged.
	Acked int `json:"acked"`
	// Unacked holds events that were checkpointed but not yet
	// acknowledged, oldest first. They are re-emitted on resume.
	Unacked []event.Event `json:"unacked,omitempty"`
	// Seen records dedupe keys for observations that carried an ID, so the
	// same underlying item is never matched twice across a restart.
	Seen []string `json:"seen,omitempty"`
	// Cursors records each condition's new-only delivery position, keyed by
	// condition name, so a run started with --emit new resumes where it
	// stopped instead of re-baselining and losing whatever arrived while it
	// was not running.
	Cursors map[string]Cursor `json:"cursors,omitempty"`
	// UpdatedAt is when the file was last checkpointed.
	UpdatedAt time.Time `json:"updated_at"`
}

// Cursor is one condition's position in a polled source's stream of items.
//
// It is deliberately small, and bounded: Value is the high-water mark reached,
// and Keys holds the identities of the items *at* that exact mark — the ones a
// later poll could legitimately restate alongside a genuinely new sibling that
// shares their timestamp. Items below the mark need not be remembered at all,
// which is what keeps a long-running watch's state from growing with the
// number of messages it has seen.
type Cursor struct {
	// Baselined records that the first poll has happened. Until it has,
	// nothing is new: the first poll establishes the position rather than
	// replaying history.
	Baselined bool `json:"baselined"`
	// Value is the highest cursor value delivered so far, rendered as a
	// string. Empty means the condition has no cursor expression, in which
	// case Keys holds every identity seen.
	Value string `json:"value,omitempty"`
	// Keys are the item identities already delivered at Value, sorted so
	// that the state file is reproducible.
	Keys []string `json:"keys,omitempty"`
	// Fingerprints are the recurrence counts the condition is carrying,
	// least recently seen first so that reloading restores the same
	// eviction order. It is empty unless recurrence counting is on.
	Fingerprints []Fingerprint `json:"fingerprints,omitempty"`
}

// Fingerprint is how often one fingerprint has been reported, and when it was
// first reported. It is an annotation, never a filter: nothing is suppressed
// on the strength of a count.
type Fingerprint struct {
	// FP is the fingerprint itself, a truncated digest.
	FP string `json:"fp"`
	// Count is how many occurrences have been reported, from one.
	Count int `json:"count"`
	// FirstSeen is the cursor value of the first occurrence, empty when
	// the condition has no cursor expression.
	FirstSeen string `json:"first_seen,omitempty"`
}

// DefaultDir returns the directory monitaurus keeps run state in:
// $XDG_STATE_HOME/monitaurus, falling back to ~/.local/state/monitaurus.
func DefaultDir() (string, error) {
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		return filepath.Join(base, "monitaurus"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "monitaurus"), nil
}

// Store is a run's state file plus the in-memory copy of its contents. It is
// not safe for concurrent use; the engine owns a single store and serialises
// access to it.
type Store struct {
	path  string
	state State
	seen  map[string]struct{}
}

// Open loads the state for runID from dir, creating the directory if needed.
// A missing file is not an error: the returned store starts empty. If dir is
// empty, [DefaultDir] is used.
func Open(dir, runID string) (*Store, error) {
	if runID == "" {
		return nil, errors.New("state: run id must not be empty")
	}
	if strings.ContainsAny(runID, `/\`) || runID == "." || runID == ".." {
		return nil, fmt.Errorf("state: invalid run id %q", runID)
	}
	if dir == "" {
		d, err := DefaultDir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}

	s := &Store{
		path:  filepath.Join(dir, runID+".json"),
		state: State{Version: Version, RunID: runID},
		seen:  map[string]struct{}{},
	}

	raw, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("read state: %w", err)
	}
	var loaded State
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", s.path, err)
	}
	if loaded.Version > Version {
		return nil, fmt.Errorf("state %s has version %d, newer than supported %d", s.path, loaded.Version, Version)
	}
	loaded.Version = Version
	loaded.RunID = runID
	s.state = loaded
	for _, k := range loaded.Seen {
		s.seen[k] = struct{}{}
	}
	return s, nil
}

// Path returns the state file's location.
func (s *Store) Path() string { return s.path }

// LastSeq returns the highest sequence number assigned so far.
func (s *Store) LastSeq() int { return s.state.LastSeq }

// Acked returns the highest acknowledged sequence number.
func (s *Store) Acked() int { return s.state.Acked }

// Ack records that the consumer has processed every event up to and including
// seq, dropping those events from the unacknowledged list, and checkpoints.
// Acknowledging a sequence number at or below the current cursor is a no-op.
func (s *Store) Ack(seq int) error {
	if seq <= s.state.Acked {
		return nil
	}
	s.state.Acked = seq
	if seq > s.state.LastSeq {
		s.state.LastSeq = seq
	}
	kept := s.state.Unacked[:0]
	for _, ev := range s.state.Unacked {
		if ev.Seq > seq {
			kept = append(kept, ev)
		}
	}
	s.state.Unacked = kept
	return s.checkpoint()
}

// Discard drops the named sequence numbers from the unacknowledged list
// without the consumer having acknowledged them, and checkpoints.
//
// It exists for events the run can prove were delivered by a record other than
// an --ack: a condition in --emit new mode stores a delivery cursor that
// advances only after an event has been written to stdout, so an outstanding
// event at or behind that cursor was printed and its outbox entry is garbage.
// Without this, such an entry would be replayed-and-suppressed on every
// restart for the life of the run, and the state file would never shrink.
//
// The acknowledgement watermark advances to just below the oldest entry still
// outstanding, so that everything accounted for — by ack or by proof — is
// described by Acked rather than only by the list's contents.
func (s *Store) Discard(seqs map[int]bool) error {
	if len(seqs) == 0 {
		return nil
	}
	kept := s.state.Unacked[:0]
	for _, ev := range s.state.Unacked {
		if !seqs[ev.Seq] {
			kept = append(kept, ev)
		}
	}
	s.state.Unacked = kept
	if len(kept) == 0 {
		if s.state.LastSeq > s.state.Acked {
			s.state.Acked = s.state.LastSeq
		}
	} else if oldest := kept[0].Seq - 1; oldest > s.state.Acked {
		s.state.Acked = oldest
	}
	return s.checkpoint()
}

// Replay returns the unacknowledged events to re-emit before resuming, each
// with Replay set to true. The returned slice is a copy.
func (s *Store) Replay() []event.Event {
	out := make([]event.Event, 0, len(s.state.Unacked))
	for _, ev := range s.state.Unacked {
		ev.Replay = true
		out = append(out, ev)
	}
	return out
}

// Pending returns how many events are awaiting acknowledgement.
func (s *Store) Pending() int { return len(s.state.Unacked) }

// Checkpoint assigns ev the next sequence number, records it as
// unacknowledged and durably writes the state file. It returns the event to
// print. The caller must call Checkpoint before writing the event out, so that
// a crash in between causes a replay rather than a silent loss.
func (s *Store) Checkpoint(ev event.Event) (event.Event, error) {
	s.state.LastSeq++
	ev.Seq = s.state.LastSeq
	ev.Replay = false
	s.state.Unacked = append(s.state.Unacked, ev)
	if err := s.checkpoint(); err != nil {
		// Roll back the in-memory assignment so a retry is consistent.
		s.state.LastSeq--
		s.state.Unacked = s.state.Unacked[:len(s.state.Unacked)-1]
		return event.Event{}, err
	}
	return ev, nil
}

// Seen reports whether an observation with this source and ID has already been
// handled. An empty id is never considered seen, since sources that cannot
// identify their observations opt out of dedupe.
func (s *Store) Seen(sourceName, id string) bool {
	if id == "" {
		return false
	}
	_, ok := s.seen[dedupeKey(sourceName, id)]
	return ok
}

// MarkSeen records an observation's dedupe key. It reports whether the key was
// newly added; a false return means the observation is a duplicate and should
// be dropped. An empty id is ignored and reports true.
func (s *Store) MarkSeen(sourceName, id string) bool {
	if id == "" {
		return true
	}
	k := dedupeKey(sourceName, id)
	if _, ok := s.seen[k]; ok {
		return false
	}
	s.seen[k] = struct{}{}
	s.state.Seen = append(s.state.Seen, k)
	return true
}

// Cursor returns the stored position for a condition, and whether one was
// stored at all. A condition with no stored cursor has not yet baselined.
func (s *Store) Cursor(condition string) (Cursor, bool) {
	c, ok := s.state.Cursors[condition]
	if !ok {
		return Cursor{}, false
	}
	// The slice is copied so that a caller mutating it cannot change what
	// the next checkpoint writes.
	c.Keys = append([]string(nil), c.Keys...)
	return c, true
}

// SetCursor records a condition's position and durably writes the state file.
//
// Like [Store.Checkpoint] it is called *after* the event it accounts for has
// been written, never before: a crash in between costs a duplicate on the next
// run, while the opposite order would cost the item entirely.
func (s *Store) SetCursor(condition string, c Cursor) error {
	if s.state.Cursors == nil {
		s.state.Cursors = map[string]Cursor{}
	}
	sort.Strings(c.Keys)
	s.state.Cursors[condition] = c
	return s.checkpoint()
}

// Remove deletes the state file. Call it when a run finishes in a state that
// should not be resumed.
func (s *Store) Remove() error {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove state: %w", err)
	}
	return nil
}

func dedupeKey(sourceName, id string) string { return sourceName + "\x00" + id }

// checkpoint writes the state file atomically: a temp file in the same
// directory is written and fsynced, then renamed over the target, so a reader
// never sees a partial file.
func (s *Store) checkpoint() error {
	s.state.Version = Version
	s.state.UpdatedAt = time.Now().UTC()

	raw, err := json.Marshal(s.state)
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	raw = append(raw, '\n')

	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, filepath.Base(s.path)+".tmp*")
	if err != nil {
		return fmt.Errorf("create temp state: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state: %w", err)
	}
	if runtime.GOOS == "windows" {
		// Windows rename fails if the destination exists.
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("replace state: %w", err)
		}
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("rename state: %w", err)
	}
	return nil
}
