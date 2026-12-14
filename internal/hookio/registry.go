package hookio

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/peter-trerotola/montitaur/internal/event/state"
)

// RegistryVersion is the wait-registry schema version, written to every file
// so a later release can migrate or ignore an older one.
const RegistryVersion = 1

// WaitRecord is one outstanding wait an agent has told the hook about. The
// Stop hook blocks while any record is still [WaitRecord.Outstanding].
type WaitRecord struct {
	// RunID identifies the wait, and matches the --run-id of the
	// `montitaur wait` invocation it describes.
	RunID string `json:"run_id"`
	// Note summarises the condition in one line, for the block reason.
	Note string `json:"note,omitempty"`
	// StartedAt is when the wait was registered.
	StartedAt time.Time `json:"started_at"`
	// Deadline is when the wait stops mattering. A zero deadline never
	// expires.
	Deadline time.Time `json:"deadline,omitempty"`
	// Acked records that the agent has collected this wait's result.
	Acked bool `json:"acked"`
	// AckedAt is when it was acknowledged.
	AckedAt time.Time `json:"acked_at,omitempty"`
}

// Outstanding reports whether this record should still hold the agent: it has
// not been acknowledged, and its deadline has not passed.
func (w WaitRecord) Outstanding(now time.Time) bool {
	if w.Acked {
		return false
	}
	if !w.Deadline.IsZero() && !now.Before(w.Deadline) {
		return false
	}
	return true
}

// registry is the on-disk file: one per session.
type registry struct {
	Version   int          `json:"version"`
	SessionID string       `json:"session_id"`
	Waits     []WaitRecord `json:"waits,omitempty"`
	UpdatedAt time.Time    `json:"updated_at"`
}

// DefaultDir returns the directory the wait registry lives in:
// $XDG_STATE_HOME/montitaur/hooks, next to the run-state files.
func DefaultDir() (string, error) {
	base, err := state.DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "hooks"), nil
}

// sessionPath returns the registry file for a session, resolving an empty dir
// to [DefaultDir].
func sessionPath(dir, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("hookio: session id must not be empty")
	}
	if strings.ContainsAny(sessionID, `/\`) || sessionID == "." || sessionID == ".." {
		return "", fmt.Errorf("hookio: invalid session id %q", sessionID)
	}
	if dir == "" {
		d, err := DefaultDir()
		if err != nil {
			return "", err
		}
		dir = d
	}
	return filepath.Join(dir, sessionID+".json"), nil
}

// ListWaits returns the waits registered for a session, oldest first. A
// session with no registry file has no waits, which is not an error.
func ListWaits(dir, sessionID string) ([]WaitRecord, error) {
	reg, err := load(dir, sessionID)
	if err != nil {
		return nil, err
	}
	return reg.Waits, nil
}

// RegisterWait records an outstanding wait. Registering a run id that is
// already present replaces it, so a re-registered wait is un-acknowledged and
// carries the new deadline rather than appearing twice.
func RegisterWait(dir, sessionID string, rec WaitRecord) error {
	if rec.RunID == "" {
		return errors.New("hookio: run id must not be empty")
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = time.Now().UTC()
	}
	rec.StartedAt = rec.StartedAt.UTC()
	if !rec.Deadline.IsZero() {
		rec.Deadline = rec.Deadline.UTC()
	}

	reg, err := load(dir, sessionID)
	if err != nil {
		return err
	}
	replaced := false
	for i := range reg.Waits {
		if reg.Waits[i].RunID == rec.RunID {
			reg.Waits[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		reg.Waits = append(reg.Waits, rec)
	}
	return save(dir, sessionID, reg)
}

// AckWait marks a wait as collected. It reports whether a matching record was
// found; acknowledging an unknown run id is not an error, since the hook must
// never fail because of bookkeeping.
func AckWait(dir, sessionID, runID string) (bool, error) {
	if runID == "" {
		return false, errors.New("hookio: run id must not be empty")
	}
	reg, err := load(dir, sessionID)
	if err != nil {
		return false, err
	}
	found := false
	now := time.Now().UTC()
	for i := range reg.Waits {
		if reg.Waits[i].RunID == runID {
			reg.Waits[i].Acked = true
			reg.Waits[i].AckedAt = now
			found = true
		}
	}
	if !found {
		return false, nil
	}
	if err := save(dir, sessionID, reg); err != nil {
		return false, err
	}
	return true, nil
}

// ClearWaits removes a session's registry file.
func ClearWaits(dir, sessionID string) error {
	path, err := sessionPath(dir, sessionID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove wait registry: %w", err)
	}
	return nil
}

func load(dir, sessionID string) (registry, error) {
	path, err := sessionPath(dir, sessionID)
	if err != nil {
		return registry{}, err
	}
	reg := registry{Version: RegistryVersion, SessionID: sessionID}

	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return reg, nil
	case err != nil:
		return registry{}, fmt.Errorf("read wait registry: %w", err)
	}
	var loaded registry
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return registry{}, fmt.Errorf("parse wait registry %s: %w", path, err)
	}
	if loaded.Version > RegistryVersion {
		return registry{}, fmt.Errorf("wait registry %s has version %d, newer than supported %d",
			path, loaded.Version, RegistryVersion)
	}
	loaded.Version = RegistryVersion
	loaded.SessionID = sessionID
	return loaded, nil
}

// save writes the registry atomically, the same way the run-state store does:
// a temp file in the same directory, then a rename, so a concurrent reader
// never sees a half-written file.
func save(dir, sessionID string, reg registry) error {
	path, err := sessionPath(dir, sessionID)
	if err != nil {
		return err
	}
	reg.Version = RegistryVersion
	reg.UpdatedAt = time.Now().UTC()

	raw, err := json.Marshal(reg)
	if err != nil {
		return fmt.Errorf("marshal wait registry: %w", err)
	}
	raw = append(raw, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create wait registry dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("create temp wait registry: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp wait registry: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp wait registry: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp wait registry: %w", err)
	}
	if runtime.GOOS == "windows" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("replace wait registry: %w", err)
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename wait registry: %w", err)
	}
	return nil
}
