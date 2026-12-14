package hookio_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/hookio"
)

func TestRegistryRoundTrip(t *testing.T) {
	dir := t.TempDir()
	const session = "session-1"

	waits, err := hookio.ListWaits(dir, session)
	if err != nil {
		t.Fatalf("list on an empty dir: %v", err)
	}
	if len(waits) != 0 {
		t.Fatalf("a session with no registry has %d waits, want 0", len(waits))
	}

	deadline := time.Now().Add(30 * time.Minute).UTC()
	if err := hookio.RegisterWait(dir, session, hookio.WaitRecord{
		RunID:    "run-a",
		Note:     "deploy rollout",
		Deadline: deadline,
	}); err != nil {
		t.Fatalf("register run-a: %v", err)
	}
	if err := hookio.RegisterWait(dir, session, hookio.WaitRecord{RunID: "run-b", Note: "pr checks"}); err != nil {
		t.Fatalf("register run-b: %v", err)
	}

	waits, err = hookio.ListWaits(dir, session)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(waits) != 2 {
		t.Fatalf("listed %d waits, want 2: %+v", len(waits), waits)
	}
	if waits[0].RunID != "run-a" || waits[1].RunID != "run-b" {
		t.Errorf("waits are not in registration order: %+v", waits)
	}
	if waits[0].Note != "deploy rollout" {
		t.Errorf("note = %q, want it persisted", waits[0].Note)
	}
	if !waits[0].Deadline.Equal(deadline) {
		t.Errorf("deadline = %v, want %v", waits[0].Deadline, deadline)
	}
	if waits[0].StartedAt.IsZero() {
		t.Error("register must stamp started_at")
	}
	if waits[0].Acked || waits[1].Acked {
		t.Error("a freshly registered wait must be unacknowledged")
	}

	found, err := hookio.AckWait(dir, session, "run-a")
	if err != nil {
		t.Fatalf("ack run-a: %v", err)
	}
	if !found {
		t.Error("acking a registered wait must report it found")
	}

	waits, err = hookio.ListWaits(dir, session)
	if err != nil {
		t.Fatalf("list after ack: %v", err)
	}
	if !waits[0].Acked || waits[0].AckedAt.IsZero() {
		t.Errorf("run-a = %+v, want it acked and stamped", waits[0])
	}
	if waits[1].Acked {
		t.Error("acking one wait must not ack the other")
	}
}

func TestAckUnknownRunIDIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	found, err := hookio.AckWait(dir, "s", "nope")
	if err != nil {
		t.Fatalf("ack an unknown run: %v", err)
	}
	if found {
		t.Error("an unknown run id must not report found")
	}
}

func TestRegisterReplacesTheSameRunID(t *testing.T) {
	dir := t.TempDir()
	const session = "s"
	if err := hookio.RegisterWait(dir, session, hookio.WaitRecord{RunID: "run-a", Note: "first"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := hookio.AckWait(dir, session, "run-a"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if err := hookio.RegisterWait(dir, session, hookio.WaitRecord{RunID: "run-a", Note: "second"}); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	waits, err := hookio.ListWaits(dir, session)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(waits) != 1 {
		t.Fatalf("listed %d waits, want the record replaced", len(waits))
	}
	if waits[0].Note != "second" || waits[0].Acked {
		t.Errorf("record = %+v, want the new note and a cleared ack", waits[0])
	}
}

func TestSessionsAreIsolated(t *testing.T) {
	dir := t.TempDir()
	if err := hookio.RegisterWait(dir, "s1", hookio.WaitRecord{RunID: "run-a"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	waits, err := hookio.ListWaits(dir, "s2")
	if err != nil {
		t.Fatalf("list other session: %v", err)
	}
	if len(waits) != 0 {
		t.Errorf("session s2 sees %d of s1's waits, want 0", len(waits))
	}
}

func TestRegistryRejectsBadIdentifiers(t *testing.T) {
	dir := t.TempDir()
	for _, session := range []string{"", "..", ".", "a/b", `a\b`} {
		if _, err := hookio.ListWaits(dir, session); err == nil {
			t.Errorf("ListWaits with session %q = nil error, want a rejection", session)
		}
	}
	if err := hookio.RegisterWait(dir, "s", hookio.WaitRecord{}); err == nil {
		t.Error("registering an empty run id must be rejected")
	}
	if _, err := hookio.AckWait(dir, "s", ""); err == nil {
		t.Error("acking an empty run id must be rejected")
	}
}

func TestCorruptRegistryIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The package reports the problem; the hook command is what turns it
	// into an allow, so that the failure mode is visible in exactly one
	// place.
	if _, err := hookio.ListWaits(dir, "s"); err == nil {
		t.Error("a corrupt registry must be reported to the caller")
	}
}

func TestClearWaits(t *testing.T) {
	dir := t.TempDir()
	if err := hookio.RegisterWait(dir, "s", hookio.WaitRecord{RunID: "run-a"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := hookio.ClearWaits(dir, "s"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	waits, err := hookio.ListWaits(dir, "s")
	if err != nil || len(waits) != 0 {
		t.Errorf("after clear: %d waits, err %v", len(waits), err)
	}
	// Clearing a session that has no file is a no-op, not a failure.
	if err := hookio.ClearWaits(dir, "s"); err != nil {
		t.Errorf("clearing twice: %v", err)
	}
}

func TestDefaultDirFollowsXDGStateHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join("/x", "state"))
	got, err := hookio.DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	want := filepath.Join("/x", "state", "montitaur", "hooks")
	if got != want {
		t.Errorf("DefaultDir = %q, want %q", got, want)
	}
}

func TestEmptyDirUsesTheDefaultLocation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	if err := hookio.RegisterWait("", "s", hookio.WaitRecord{RunID: "run-a"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	path := filepath.Join(home, "montitaur", "hooks", "s.json")
	if _, err := os.Stat(path); err != nil {
		t.Errorf("registry was not written to %s: %v", path, err)
	}
}

func TestOutstanding(t *testing.T) {
	ref := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		rec  hookio.WaitRecord
		want bool
	}{
		{"unacked, no deadline", hookio.WaitRecord{RunID: "a"}, true},
		{"unacked, future deadline", hookio.WaitRecord{RunID: "a", Deadline: ref.Add(time.Minute)}, true},
		{"unacked, past deadline", hookio.WaitRecord{RunID: "a", Deadline: ref.Add(-time.Minute)}, false},
		{"unacked, deadline now", hookio.WaitRecord{RunID: "a", Deadline: ref}, false},
		{"acked", hookio.WaitRecord{RunID: "a", Acked: true}, false},
		{"acked with a future deadline", hookio.WaitRecord{RunID: "a", Acked: true, Deadline: ref.Add(time.Hour)}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.Outstanding(ref); got != tc.want {
				t.Errorf("Outstanding = %v, want %v", got, tc.want)
			}
		})
	}
}
