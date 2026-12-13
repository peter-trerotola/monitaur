package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/event"
)

var ts = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func match(cond string) event.Event {
	ev := event.New(event.KindMatch, ts)
	ev.Condition = cond
	ev.Source = "http"
	return ev
}

func TestDefaultDirHonoursXDG(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join("/custom", "state"))
	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	if want := filepath.Join("/custom", "state", "monitaurus"); got != want {
		t.Errorf("DefaultDir = %q, want %q", got, want)
	}
}

func TestDefaultDirFallsBackToHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	if !strings.HasSuffix(got, filepath.Join(".local", "state", "monitaurus")) {
		t.Errorf("DefaultDir = %q, want a ~/.local/state/monitaurus path", got)
	}
}

func TestOpenRejectsBadRunIDs(t *testing.T) {
	dir := t.TempDir()
	for _, runID := range []string{"", ".", "..", "a/b", `a\b`} {
		if _, err := Open(dir, runID); err == nil {
			t.Errorf("Open(%q) succeeded, want an error", runID)
		}
	}
}

func TestOpenMissingFileStartsEmpty(t *testing.T) {
	s, err := Open(t.TempDir(), "fresh")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if s.LastSeq() != 0 || s.Acked() != 0 || s.Pending() != 0 {
		t.Errorf("fresh store is not empty: seq=%d acked=%d pending=%d",
			s.LastSeq(), s.Acked(), s.Pending())
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Error("Open must not create the file until the first checkpoint")
	}
}

func TestCheckpointAssignsSequenceNumbers(t *testing.T) {
	s, err := Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 1; i <= 3; i++ {
		ev, err := s.Checkpoint(match("c"))
		if err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if ev.Seq != i {
			t.Errorf("Seq = %d, want %d", ev.Seq, i)
		}
		if ev.Replay {
			t.Error("a freshly checkpointed event must not be marked as a replay")
		}
	}
	if s.LastSeq() != 3 || s.Pending() != 3 {
		t.Errorf("last seq = %d, pending = %d, want 3 and 3", s.LastSeq(), s.Pending())
	}
}

// TestKillMidRunReplaysOnRestart is the core durability test: the checkpoint
// lands, the print never happens because the process dies, and the next run
// re-emits the event with replay set.
func TestKillMidRunReplaysOnRestart(t *testing.T) {
	dir := t.TempDir()

	// --- first run: checkpoint two matches, "print" only the first ---
	first, err := Open(dir, "run-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	printed, err := first.Checkpoint(match("ci-green"))
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if _, err := first.Checkpoint(match("deploy-done")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	// Simulate the kill: the process vanishes here. The second event was
	// checkpointed but its line never reached stdout, and nothing was
	// acked. Dropping the handle is exactly what a kill -9 leaves behind,
	// since every checkpoint already hit the disk.
	first = nil
	_ = first

	// --- second run: resume, acking what the consumer actually saw ---
	second, err := Open(dir, "run-1")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if second.LastSeq() != 2 {
		t.Errorf("resumed last seq = %d, want 2", second.LastSeq())
	}
	if err := second.Ack(printed.Seq); err != nil {
		t.Fatalf("Ack: %v", err)
	}

	replay := second.Replay()
	if len(replay) != 1 {
		t.Fatalf("replay has %d events, want 1 (the unprinted one)", len(replay))
	}
	if got := replay[0]; got.Seq != 2 || !got.Replay || got.Condition != "deploy-done" {
		t.Errorf("replayed event = %+v, want seq 2, replay true, condition deploy-done", got)
	}

	// Once acked, the event stops being replayed, and a third run sees a
	// clean slate but keeps counting from the same sequence number.
	if err := second.Ack(2); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	third, err := Open(dir, "run-1")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(third.Replay()) != 0 {
		t.Errorf("acked events must not replay: %+v", third.Replay())
	}
	next, err := third.Checkpoint(match("next"))
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if next.Seq != 3 {
		t.Errorf("sequence numbers must keep rising across restarts: got %d, want 3", next.Seq)
	}
}

func TestAckDropsEverythingAtOrBelow(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.Checkpoint(match("c")); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
	}
	if err := s.Ack(3); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := s.Pending(); got != 2 {
		t.Errorf("pending = %d, want 2", got)
	}
	for _, ev := range s.Replay() {
		if ev.Seq <= 3 {
			t.Errorf("acked event seq %d is still pending", ev.Seq)
		}
	}
	// A stale or repeated ack is a no-op, not a rewind.
	if err := s.Ack(1); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if s.Acked() != 3 || s.Pending() != 2 {
		t.Errorf("a stale ack rewound the cursor: acked=%d pending=%d", s.Acked(), s.Pending())
	}
}

// TestAckAheadOfStateDropsAllPending covers `--ack N` where N is at or beyond
// the highest sequence number the store knows about.
func TestAckAheadOfStateDropsAllPending(t *testing.T) {
	s, err := Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.Checkpoint(match("c")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := s.Ack(99); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if s.Pending() != 0 {
		t.Errorf("pending = %d, want 0", s.Pending())
	}
	if s.LastSeq() != 99 {
		t.Errorf("last seq = %d, want the ack to advance it to 99", s.LastSeq())
	}
}

func TestDedupeOnSourceAndID(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if !s.MarkSeen("http", "etag-1") {
		t.Error("the first sighting must be accepted")
	}
	if s.MarkSeen("http", "etag-1") {
		t.Error("the second sighting of the same (source, id) must be rejected")
	}
	if !s.Seen("http", "etag-1") {
		t.Error("Seen must report a recorded key")
	}
	// The same ID from a different source is a different thing.
	if !s.MarkSeen("file", "etag-1") {
		t.Error("the same id under a different source must be accepted")
	}
	// An empty ID opts out of dedupe entirely.
	for i := 0; i < 2; i++ {
		if !s.MarkSeen("http", "") {
			t.Error("an empty id must never be deduped")
		}
	}
	if s.Seen("http", "") {
		t.Error("an empty id must never report as seen")
	}

	// Dedupe keys must survive a restart, which is what stops a resumed
	// run from re-matching an item it already handled.
	if _, err := s.Checkpoint(match("c")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	reopened, err := Open(dir, "run")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !reopened.Seen("http", "etag-1") {
		t.Error("dedupe keys must persist across a restart")
	}
	if reopened.MarkSeen("http", "etag-1") {
		t.Error("a persisted key must still reject a duplicate")
	}
}

func TestCheckpointIsAtomicAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.Checkpoint(match("c")); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "run.json" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("state dir holds %v, want only run.json", names)
	}

	// The file on disk must be complete, parseable JSON at all times.
	raw, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var loaded State
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("state file is not valid JSON: %v", err)
	}
	if loaded.Version != Version {
		t.Errorf("version = %d, want %d", loaded.Version, Version)
	}
	if loaded.RunID != "run" || loaded.LastSeq != 3 {
		t.Errorf("state = %+v, want run id \"run\" and last seq 3", loaded)
	}
	if loaded.UpdatedAt.IsZero() {
		t.Error("updated_at was not stamped")
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "future.json")
	raw, err := json.Marshal(State{Version: Version + 1, RunID: "future"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Open(dir, "future"); err == nil {
		t.Error("Open must refuse state written by a newer release")
	}
}

func TestOpenRejectsCorruptState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Open(dir, "bad"); err == nil {
		t.Error("Open must report corrupt state rather than silently resetting")
	}
}

func TestRemoveIsIdempotent(t *testing.T) {
	s, err := Open(t.TempDir(), "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.Checkpoint(match("c")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := s.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := s.Remove(); err != nil {
		t.Errorf("removing absent state must succeed: %v", err)
	}
}

func TestOpenCreatesStateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "deeper")
	s, err := Open(dir, "run")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.Checkpoint(match("c")); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if _, err := os.Stat(s.Path()); err != nil {
		t.Errorf("state file not written: %v", err)
	}
}

// TestDiscardDropsProvenEventsAndAdvancesTheWatermark covers the retirement
// path that is not an acknowledgement: a run that can prove from its own
// delivery cursor that an outbox entry was printed drops it without waiting
// for the consumer to say so. Without this an entry would be replayed and
// suppressed on every restart for the life of the run.
func TestDiscardDropsProvenEventsAndAdvancesTheWatermark(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "discard")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := st.Checkpoint(event.New(event.KindMatch, time.Unix(0, 0).UTC())); err != nil {
			t.Fatalf("checkpoint %d: %v", i, err)
		}
	}

	// Retire the first two; the watermark moves to just below the oldest
	// entry still outstanding.
	if err := st.Discard(map[int]bool{1: true, 2: true}); err != nil {
		t.Fatalf("discard: %v", err)
	}
	if got := st.Pending(); got != 2 {
		t.Errorf("pending = %d, want 2", got)
	}
	if got := st.Acked(); got != 2 {
		t.Errorf("acked = %d, want 2", got)
	}

	// Retiring the rest accounts for everything assigned.
	if err := st.Discard(map[int]bool{3: true, 4: true}); err != nil {
		t.Fatalf("discard the rest: %v", err)
	}
	if got := st.Pending(); got != 0 {
		t.Errorf("pending = %d, want 0", got)
	}
	if got := st.Acked(); got != st.LastSeq() {
		t.Errorf("acked = %d, want last_seq %d", got, st.LastSeq())
	}

	// It survives a reload: the retirement was checkpointed, not just
	// applied in memory.
	again, err := Open(dir, "discard")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := again.Pending(); got != 0 {
		t.Errorf("after reload pending = %d, want 0", got)
	}

	// An empty set is a no-op rather than a checkpoint.
	if err := again.Discard(nil); err != nil {
		t.Fatalf("discard nothing: %v", err)
	}
}

// TestDiscardLeavesAnOutstandingGapAlone checks the watermark is not advanced
// past an entry that is still outstanding: retiring a later entry while an
// earlier one waits must not claim the earlier one was accounted for.
func TestDiscardLeavesAnOutstandingGapAlone(t *testing.T) {
	st, err := Open(t.TempDir(), "gap")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := st.Checkpoint(event.New(event.KindMatch, time.Unix(0, 0).UTC())); err != nil {
			t.Fatalf("checkpoint %d: %v", i, err)
		}
	}
	if err := st.Discard(map[int]bool{3: true}); err != nil {
		t.Fatalf("discard: %v", err)
	}
	if got := st.Acked(); got != 0 {
		t.Errorf("acked = %d, want 0: seq 1 is still outstanding", got)
	}
	if got := st.Pending(); got != 2 {
		t.Errorf("pending = %d, want 2", got)
	}
}
