package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// RunFileVersion is the run-record schema version, written to every file so a
// future release can migrate or reject rather than misread.
const RunFileVersion = 1

// RunFile is the on-disk record of how a supervised wait was started. It is
// what `monitaurus resume` re-arms from and what `monitaurus ps` describes.
type RunFile struct {
	// Version is the schema version, always [RunFileVersion] on write.
	Version int `json:"version"`
	// RunID identifies the run.
	RunID string `json:"run_id"`
	// Argv is the exact command line the run was started with, argv[0]
	// included.
	Argv []string `json:"argv"`
	// Dir is the working directory the run started in, so relative paths
	// in Argv mean the same thing when resumed.
	Dir string `json:"dir"`
	// Source and Target describe the first condition, for listings.
	Source string `json:"source,omitempty"`
	Target string `json:"target,omitempty"`
	// StartedAt is when the recorded invocation started.
	StartedAt time.Time `json:"started_at"`
	// PID is the process that wrote the record. Liveness is decided by the
	// control socket, never by this; it is advisory.
	PID int `json:"pid"`
}

// RunFilePath returns where runID's run record lives under dir.
func RunFilePath(dir, runID string) string {
	return filepath.Join(dir, runID+".run.json")
}

// WriteRunFile records how a run was started, privately (0600) and atomically.
func WriteRunFile(dir string, rf RunFile) error {
	rf.Version = RunFileVersion
	raw, err := json.Marshal(rf)
	if err != nil {
		return fmt.Errorf("marshal run record: %w", err)
	}
	raw = append(raw, '\n')
	path := RunFilePath(dir, rf.RunID)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("create run record: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict run record: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write run record: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close run record: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace run record: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename run record: %w", err)
	}
	return nil
}

// ReadRunFile loads runID's run record from dir, refusing a file that is not
// the calling user's private 0600 file. The refusal matters because the record
// is a command line that `resume` will execute: a record another user can
// write is an arbitrary-command-execution gift.
func ReadRunFile(dir, runID string) (RunFile, error) {
	path := RunFilePath(dir, runID)
	if err := checkOwned(path); err != nil {
		return RunFile{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return RunFile{}, fmt.Errorf("read run record: %w", err)
	}
	var rf RunFile
	if err := json.Unmarshal(raw, &rf); err != nil {
		return RunFile{}, fmt.Errorf("parse run record %s: %w", path, err)
	}
	if rf.Version > RunFileVersion {
		return RunFile{}, fmt.Errorf("run record %s has version %d, newer than supported %d", path, rf.Version, RunFileVersion)
	}
	if rf.RunID != runID {
		return RunFile{}, fmt.Errorf("run record %s names run id %q, not %q", path, rf.RunID, runID)
	}
	if len(rf.Argv) < 2 {
		return RunFile{}, fmt.Errorf("run record %s carries no command line to resume", path)
	}
	return rf, nil
}

// RemoveRunFile deletes runID's run record. A missing file is not an error.
func RemoveRunFile(dir, runID string) error {
	if err := os.Remove(RunFilePath(dir, runID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove run record: %w", err)
	}
	return nil
}

// List returns every run id with a run record under dir, sorted. A missing
// directory lists nothing: no runs have ever kept state there.
func List(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state dir: %w", err)
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".run.json") {
			continue
		}
		out = append(out, strings.TrimSuffix(name, ".run.json"))
	}
	sort.Strings(out)
	return out, nil
}

// safeRefSchemes are the credential-reference spellings that may appear in a
// recorded command line: each names where a secret lives rather than what it
// is. "literal:" is deliberately absent — a literal reference IS the secret,
// written out, and a run record holding one must not be kept or replayed.
var safeRefSchemes = []string{"env:", "file:", "cmd:", "keychain:", "keyring:", "stdin:"}

// isSafeRef reports whether v is a by-reference credential, possibly inside a
// "Bearer {{env:NAME}}" template.
func isSafeRef(v string) bool {
	v = strings.TrimSpace(v)
	if v == "stdin:" {
		return true
	}
	for _, scheme := range safeRefSchemes {
		if strings.HasPrefix(v, scheme) && len(v) > len(scheme) {
			return true
		}
		if strings.Contains(v, "{{"+scheme) {
			return true
		}
	}
	return false
}

// secretFlags are the flags whose value is a credential (or carries one).
// A recorded value here must be a reference; anything else is a literal
// secret sitting in a file, and the record is refused.
var secretFlags = map[string]bool{"--token": true, "--dsn": true, "--hmac-secret": true}

// secretEnvName matches environment variable names that conventionally hold
// credentials, for the --env NAME=value case where a plain value is otherwise
// legitimate.
var secretEnvName = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|APIKEY|API_KEY|CREDENTIAL)`)

// secretHeaderName matches header names that conventionally carry
// credentials, for the --header "Name: value" case.
var secretHeaderName = regexp.MustCompile(`(?i)^(authorization|proxy-authorization|x-api-key|api-key|x-auth-token|x-access-token)$`)

// LiteralSecretIn scans a recorded command line for a literal secret and
// returns a description of the first one found, or "" when the line is clean.
//
// The rule is the same one the live config validation enforces, applied again
// at the resume boundary: a secret travels by reference (env:, file:, cmd:,
// keychain:, keyring:, stdin:) so that neither the run record nor the process
// listing ever holds its value. A record that fails here was written by an
// older or foreign invocation and is refused with the flag named, never
// silently replayed.
func LiteralSecretIn(argv []string) string {
	for i := 0; i < len(argv); i++ {
		flag, value, inline := strings.Cut(argv[i], "=")
		if !strings.HasPrefix(flag, "--") {
			continue
		}
		if !inline {
			if i+1 >= len(argv) {
				continue
			}
			value = argv[i+1]
		}
		switch {
		case secretFlags[flag]:
			if !isSafeRef(value) {
				return fmt.Sprintf("%s carries a literal secret; only references (env:, file:, cmd:, keychain:, keyring:, stdin:) are resumable", flag)
			}
		case flag == "--env":
			name, v, ok := strings.Cut(value, "=")
			if ok && secretEnvName.MatchString(name) && v != "" && !isSafeRef(v) {
				return fmt.Sprintf("--env %s carries a literal secret; use %s=env:%s or another reference", name, name, name)
			}
		case flag == "--header":
			name, v, ok := strings.Cut(value, ":")
			if ok && secretHeaderName.MatchString(strings.TrimSpace(name)) &&
				!isSafeRef(v) && !strings.Contains(v, "{token}") {
				return fmt.Sprintf("--header %s carries a literal credential; use a {{env:NAME}} template or --token with a reference", strings.TrimSpace(name))
			}
		}
	}
	return ""
}
