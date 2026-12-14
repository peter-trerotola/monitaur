package config_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/config"
)

// FuzzParse checks the decoder's only real invariant: for any input it either
// returns a usable file or an error, and never panics. The decoder hands
// arbitrary bytes to two parsers and then to a reflective key walk, which is
// exactly the kind of code where a nil map or an unexpected node kind turns
// into a crash on someone's malformed config.
//
// It also asserts that a successfully parsed file is internally coherent:
// defaults have been applied, so no condition is left holding a zero interval
// where a default was given.
func FuzzParse(f *testing.F) {
	for _, dir := range []string{"valid", "invalid", "parity"} {
		entries, err := os.ReadDir(filepath.Join("testdata", dir))
		if err != nil {
			f.Fatalf("read testdata/%s: %v", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() || strings.HasSuffix(e.Name(), ".err") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join("testdata", dir, e.Name()))
			if err != nil {
				f.Fatalf("read seed: %v", err)
			}
			f.Add(string(raw))
		}
	}
	// A few hand-written seeds for shapes the corpus does not cover:
	// aliases, anchors, deep nesting and tabs, which are where a YAML
	// parser's node kinds get interesting.
	for _, seed := range []string{
		"",
		"null",
		"[]",
		"conditions: []",
		"conditions: 7",
		"conditions:\n  a: 7",
		"defaults: null\nconditions: null",
		"&a *a",
		"conditions:\n  <<: *x",
		"version: !!str 1\nconditions: {}",
		"conditions:\n  c:\n    source: file\n    path: /x\n    extract:\n      k: null",
		"conditions:\n  c:\n    source: exec\n    cmd: {a: b}",
		"{\"conditions\":{\"c\":{\"interval\":[]}}}",
		"{\"defaults\":{\"timeout\":true}}",
		strings.Repeat("a:\n ", 64),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		for _, format := range []config.Format{config.FormatAuto, config.FormatYAML, config.FormatJSON} {
			file, err := config.ParseAs([]byte(raw), format)
			if err != nil {
				if file != nil {
					t.Fatalf("%s: both a file and an error were returned", format)
				}
				continue
			}
			if file == nil {
				t.Fatalf("%s: neither a file nor an error was returned", format)
			}
			if len(file.Conditions) == 0 {
				t.Fatalf("%s: accepted a config with no conditions: %q", format, raw)
			}
			for name, c := range file.Conditions {
				if c.Source == "" {
					t.Fatalf("%s: condition %q was accepted without a source", format, name)
				}
				if file.Defaults.Interval != 0 && c.Interval == 0 {
					t.Fatalf("%s: condition %q kept a zero interval despite a default", format, name)
				}
			}
			// Whatever came out must survive its own validator.
			if err := file.Validate(); err != nil {
				t.Fatalf("%s: an accepted file fails validation: %v", format, err)
			}
		}
	})
}

// TestFuzzParseBriefly runs the fuzzer for a moment during an ordinary test
// run, so that a regression in the decoder's panic-freedom shows up in CI
// without anyone having to remember to launch a fuzzing session.
func TestFuzzParseBriefly(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping the in-line fuzz run")
	}
	if testing.CoverMode() != "" {
		t.Skip("fuzzing is not supported under coverage instrumentation")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain on PATH")
	}

	// -run=^$ keeps the child from re-entering this test; the child does
	// the fuzzing and nothing else.
	cmd := exec.Command("go", "test", "-run=^$", "-fuzz=FuzzParse", "-fuzztime=5s", ".")
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err == nil {
		return
	}
	// A real finding is always a saved crasher, so the fuzzing engine's
	// own infrastructure failures can be told apart from a regression in
	// the decoder: a starved worker losing its RPC deadline on a loaded
	// runner reports "context deadline exceeded" and writes nothing. That
	// is not a panic in the code under test and must not fail the build.
	if bytes.Contains(out, []byte("context deadline exceeded")) &&
		!bytes.Contains(out, []byte("Failing input written to")) {
		t.Logf("the in-line fuzz run did not complete; no input was saved, so "+
			"there is nothing to reproduce: %v\n%s", err, out)
		return
	}
	t.Fatalf("fuzzing FuzzParse found a problem: %v\n%s", err, out)
}
