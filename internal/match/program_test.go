package match_test

import (
	"strings"
	"testing"

	"github.com/peter-trerotola/monitaurus/internal/match"
)

func TestCompileProgramRejectsRubbish(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"", ".messages[", "| |"} {
		if _, err := match.CompileProgram("items", expr); err == nil {
			t.Errorf("CompileProgram(%q) compiled, want an error", expr)
		} else if !strings.Contains(err.Error(), "items") {
			t.Errorf("error for %q does not name the program's role: %v", expr, err)
		}
	}
}

// TestProgramOutputsSplitsAValue is the --items case: one payload, many items.
func TestProgramOutputsSplitsAValue(t *testing.T) {
	t.Parallel()
	prog, err := match.CompileProgram("items", ".messages[]")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	input, err := match.Decode([]byte(`{"messages":[{"id":"a"},{"id":"b"}]}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	out, err := prog.Outputs(input)
	if err != nil {
		t.Fatalf("Outputs: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("got %d items, want 2", len(out))
	}
	if got := string(match.Encode(out[0])); got != `{"id":"a"}` {
		t.Errorf("first item = %s", got)
	}
}

// TestProgramOutputsOnNothingIsNotAnError: a page with no items is a page with
// no items, not a failure.
func TestProgramOutputsOnNothingIsNotAnError(t *testing.T) {
	t.Parallel()
	prog, err := match.CompileProgram("items", ".messages[]?")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	out, err := prog.Outputs(map[string]any{})
	if err != nil {
		t.Errorf("Outputs on an empty page errored: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("got %d items, want none", len(out))
	}
}

// TestProgramStringRendersTheFirstOutput covers --key and --cursor.
func TestProgramStringRendersTheFirstOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		expr  string
		input string
		want  string
		ok    bool
	}{
		{".id", `{"id":"m1"}`, "m1", true},
		{".seq", `{"seq":10}`, "10", true},
		{".ok", `{"ok":true}`, "true", true},
		// A field that is absent or null has no value, which a caller must
		// be able to tell from the empty string.
		{".missing", `{"id":"m1"}`, "", false},
		{".id", `{"id":null}`, "", false},
	}
	for _, tc := range tests {
		prog, err := match.CompileProgram("key", tc.expr)
		if err != nil {
			t.Fatalf("compile %q: %v", tc.expr, err)
		}
		input, err := match.Decode([]byte(tc.input))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		got, ok, err := prog.String(input)
		if err != nil {
			t.Errorf("%s over %s: %v", tc.expr, tc.input, err)
			continue
		}
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s over %s = (%q, %t), want (%q, %t)", tc.expr, tc.input, got, ok, tc.want, tc.ok)
		}
	}
}

// TestEncodeKeepsAStringAsItself: a text item must read the way the source
// would have delivered it, not as a quoted JSON string.
func TestEncodeKeepsAStringAsItself(t *testing.T) {
	t.Parallel()
	if got := string(match.Encode("disk full")); got != "disk full" {
		t.Errorf("Encode(string) = %q, want the bytes themselves", got)
	}
	if got := string(match.Encode(map[string]any{"a": 1})); got != `{"a":1}` {
		t.Errorf("Encode(object) = %q, want compact JSON", got)
	}
}

func TestDecodeRejectsNonJSON(t *testing.T) {
	t.Parallel()
	if _, err := match.Decode([]byte("not json")); err == nil {
		t.Error("Decode accepted a non-JSON body")
	}
	if _, err := match.Decode(nil); err == nil {
		t.Error("Decode accepted an empty body")
	}
}

// TestProgramReportsARuntimeError: iterating a thing that is not a list is the
// mistake --items makes, and it must be reported with the expression in it.
func TestProgramReportsARuntimeError(t *testing.T) {
	t.Parallel()
	prog, err := match.CompileProgram("items", ".messages[]")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if _, err := prog.Outputs(map[string]any{"messages": "nope"}); err == nil {
		t.Error("iterating a string succeeded")
	} else if !strings.Contains(err.Error(), ".messages[]") {
		t.Errorf("error does not quote the expression: %v", err)
	}
}

func TestRenderMatchesExtractedRendering(t *testing.T) {
	t.Parallel()
	if got := match.Render([]any{1.0, 2.0}); got != "[1,2]" {
		t.Errorf("Render(list) = %q, want compact JSON", got)
	}
	if got := match.Render("x"); got != "x" {
		t.Errorf("Render(string) = %q", got)
	}
}
