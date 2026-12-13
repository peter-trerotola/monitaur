package match

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/itchyny/gojq"
)

// Program is a compiled jq program evaluated against a decoded JSON value.
//
// It is the matcher package's jq engine offered on its own, without a
// [Verdict] wrapped around it. The engine's item splitting ("--items"), item
// identity ("--key") and cursor extraction ("--cursor") are all jq programs
// that answer a question about a value rather than about an observation, and
// this is what lets them be compiled once at startup — the same promise
// [Compile] makes for matchers — without the engine learning jq itself.
type Program struct {
	what string
	expr string
	code *gojq.Code
}

// CompileProgram compiles expr, reporting a program that does not parse or
// compile. The what string names the program's role in the error message, so
// a bad --cursor is not reported as a bad --key.
func CompileProgram(what, expr string) (*Program, error) {
	if expr == "" {
		return nil, fmt.Errorf("%s: empty expression", what)
	}
	code, err := compileJQCode(what, expr)
	if err != nil {
		return nil, err
	}
	return &Program{what: what, expr: expr, code: code}, nil
}

// Expr returns the program's source text, for diagnostics that quote it.
func (p *Program) Expr() string {
	if p == nil {
		return ""
	}
	return p.expr
}

// Outputs runs the program and collects every value it yields.
//
// A program that yields nothing returns an empty slice and no error, which is
// how `.messages[]?` over a payload with no messages reports "no items" rather
// than failing. A `halt` with no value ends the output early, as it does in jq
// itself.
func (p *Program) Outputs(input any) ([]any, error) {
	if p == nil {
		return nil, nil
	}
	var out []any
	iter := p.code.Run(input)
	for {
		v, ok := iter.Next()
		if !ok {
			return out, nil
		}
		if err, isErr := v.(error); isErr {
			var halt *gojq.HaltError
			if errors.As(err, &halt) && halt.Value() == nil {
				return out, nil
			}
			return nil, fmt.Errorf("%s %q: %w", p.what, p.expr, err)
		}
		out = append(out, v)
	}
}

// First runs the program and returns its first output. The second result is
// false when the program yielded nothing, or yielded null — both of which mean
// "this value has no such field", which a caller needs to tell apart from the
// empty string.
func (p *Program) First(input any) (any, bool, error) {
	out, err := p.Outputs(input)
	if err != nil {
		return nil, false, err
	}
	if len(out) == 0 || out[0] == nil {
		return nil, false, nil
	}
	return out[0], true, nil
}

// String runs the program and renders its first output as a single string, the
// way an extracted field is rendered. The second result is false when there
// was no output to render.
func (p *Program) String(input any) (string, bool, error) {
	v, ok, err := p.First(input)
	if err != nil || !ok {
		return "", false, err
	}
	return Render(v), true, nil
}

// Render renders a decoded JSON value as one string: a string as itself, a
// number or boolean in its JSON spelling, and a composite as compact JSON.
// It is the same rendering [Verdict].Extracted uses, exported so that values
// the engine carries on an event read the same as values a matcher extracted.
func Render(v any) string {
	s, _ := flatten(v)
	return s
}

// Decode parses raw as JSON into the value a [Program] takes as input. It is
// here so that a caller holding an observation body has one obvious way to
// reach a program's input, with one error message for a body that is not JSON.
func Decode(raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, &NotJSON{What: "--items expression"}
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, &NotJSON{What: "--items expression", Body: raw, Err: err}
	}
	return v, nil
}

// Encode renders a decoded JSON value back into the bytes an observation body
// carries: a string becomes its own bytes, so that a text item reads the way
// the source would have delivered it, and everything else becomes compact
// JSON.
func Encode(v any) []byte {
	if s, ok := v.(string); ok {
		return []byte(s)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		// A value jq produced but encoding/json cannot render is still
		// worth delivering; Go's own formatting is the fallback, the
		// same one flatten makes.
		return []byte(fmt.Sprint(v)) //nolint:nilerr // deliberate best-effort rendering fallback
	}
	return raw
}
