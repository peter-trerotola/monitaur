package config_test

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/config"
)

// update rewrites the .err goldens from the current behaviour. Error text is
// part of this package's contract — it is the whole user interface for a
// broken config — so it is pinned rather than spot-checked, and reviewed as a
// diff when it changes.
var update = flag.Bool("update", false, "rewrite the testdata goldens")

// TestValidGoldens loads every document under testdata/valid. They exist to
// prove the accepting side of each rule, and to keep a worked example of the
// format in the repository.
func TestValidGoldens(t *testing.T) {
	for _, path := range docs(t, "valid") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			f, err := config.Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(f.Conditions) == 0 {
				t.Fatal("a valid config must yield conditions")
			}
			// Validation must be idempotent: re-validating the
			// defaults-applied file finds nothing new.
			if err := f.Validate(); err != nil {
				t.Errorf("re-validating an accepted file failed: %v", err)
			}
		})
	}
}

// TestInvalidGoldens checks each rejected document against its pinned error
// text.
func TestInvalidGoldens(t *testing.T) {
	for _, path := range docs(t, "invalid") {
		t.Run(filepath.Base(path), func(t *testing.T) {
			_, err := config.Load(path)
			if err == nil {
				t.Fatal("this document must be rejected")
			}
			// Strip the absolute temp-free path prefix Load adds,
			// so the golden is machine-independent.
			got := strings.ReplaceAll(err.Error(), path+": ", "")

			golden := path + ".err"
			if *update {
				if err := os.WriteFile(golden, []byte(got+"\n"), 0o600); err != nil {
					t.Fatalf("write golden: %v", err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden (run go test -update to create it): %v", err)
			}
			if got != strings.TrimRight(string(want), "\n") {
				t.Errorf("error text changed.\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

// TestYAMLJSONParity is the point of decoding both syntaxes through one
// schema check: the same configuration written either way must produce
// byte-identical structures, including the duration fields that the two
// libraries disagree about natively.
func TestYAMLJSONParity(t *testing.T) {
	fromYAML, err := config.Load(filepath.Join("testdata", "parity", "config.yaml"))
	if err != nil {
		t.Fatalf("load yaml: %v", err)
	}
	fromJSON, err := config.Load(filepath.Join("testdata", "parity", "config.json"))
	if err != nil {
		t.Fatalf("load json: %v", err)
	}
	if !reflect.DeepEqual(fromYAML, fromJSON) {
		t.Errorf("the two syntaxes decoded differently\nyaml: %+v\njson: %+v", fromYAML, fromJSON)
	}
}

// TestParityForcedFormat shows the parity holds through ParseAs too, so a
// caller that knows the syntax gets the same result as one that sniffs.
func TestParityForcedFormat(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "parity", "config.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// JSON is a subset of YAML, so the YAML decoder must reach the same
	// place — the custom duration unmarshallers are what make that true.
	asJSON, err := config.ParseAs(raw, config.FormatJSON)
	if err != nil {
		t.Fatalf("ParseAs json: %v", err)
	}
	asYAML, err := config.ParseAs(raw, config.FormatYAML)
	if err != nil {
		t.Fatalf("ParseAs yaml: %v", err)
	}
	if !reflect.DeepEqual(asJSON, asYAML) {
		t.Errorf("forcing the format changed the result\njson: %+v\nyaml: %+v", asJSON, asYAML)
	}
}

// TestUnknownFieldNamesThePath is the headline promise of strict decoding.
func TestUnknownFieldNamesThePath(t *testing.T) {
	err := parseErr(t, "conditions:\n  ci-green:\n    source: http\n    url: https://x/\n    jqq: .ok\n")
	if !strings.Contains(err.Error(), "conditions.ci-green.jqq") {
		t.Errorf("error = %q, want the full field path", err)
	}
	if !strings.Contains(err.Error(), "jsonpath") {
		t.Errorf("error = %q, want it to list what a condition does accept", err)
	}
}

// docs lists the documents in one testdata subdirectory, goldens excluded.
func docs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("testdata", dir))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".err") {
			continue
		}
		out = append(out, filepath.Join("testdata", dir, e.Name()))
	}
	if len(out) == 0 {
		t.Fatalf("testdata/%s holds no documents", dir)
	}
	return out
}
