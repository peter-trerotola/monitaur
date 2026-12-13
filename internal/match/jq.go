package match

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/itchyny/gojq"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// ScalarExtractField is the key a non-object jq or JSONPath extract result is
// stored under in [Verdict].Extracted.
const ScalarExtractField = "value"

// JQSpec describes a [JQMatcher].
type JQSpec struct {
	// Expr is a jq program evaluated against the JSON-decoded body. The
	// observation matches when any output is truthy, that is anything other
	// than false, null and no output at all.
	Expr string
	// Extract is an optional second jq program whose result populates
	// [Verdict].Extracted: an object contributes one field per key, any
	// other value is stored under [ScalarExtractField].
	Extract string
	// Extractors name extra fields, each Expr being its own jq program.
	Extractors []NamedExtractor
}

// JQMatcher evaluates jq programs against a JSON body.
type JQMatcher struct {
	code    *gojq.Code
	extract *gojq.Code
	named   []namedCode
}

type namedCode struct {
	name string
	code *gojq.Code
}

func compileJQCode(what, expr string) (*gojq.Code, error) {
	query, err := gojq.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("jq matcher: %s %q: %w", what, expr, err)
	}
	code, err := gojq.Compile(query)
	if err != nil {
		return nil, fmt.Errorf("jq matcher: %s %q: %w", what, expr, err)
	}
	return code, nil
}

// CompileJQ compiles spec into a ready matcher, reporting any jq program that
// does not parse or compile.
func CompileJQ(spec JQSpec) (*JQMatcher, error) {
	if spec.Expr == "" {
		return nil, fmt.Errorf("jq matcher: empty expression")
	}
	code, err := compileJQCode("expression", spec.Expr)
	if err != nil {
		return nil, err
	}
	m := &JQMatcher{code: code}
	if spec.Extract != "" {
		if m.extract, err = compileJQCode("extract expression", spec.Extract); err != nil {
			return nil, err
		}
	}
	if err := validateExtractorNames(KindJQ, spec.Extractors); err != nil {
		return nil, err
	}
	for _, ne := range spec.Extractors {
		c, cErr := compileJQCode("extractor "+ne.Name, ne.Expr)
		if cErr != nil {
			return nil, cErr
		}
		m.named = append(m.named, namedCode{name: ne.Name, code: c})
	}
	return m, nil
}

// Match implements [Matcher]. A body that is empty or is not valid JSON is an
// error: the matcher cannot reach a decision about it.
func (m *JQMatcher) Match(obs source.Observation) (Verdict, error) {
	if len(obs.Body) == 0 {
		return Verdict{}, &NotJSON{What: "jq matcher"}
	}
	var input any
	if err := json.Unmarshal(obs.Body, &input); err != nil {
		return Verdict{}, &NotJSON{What: "jq matcher", Body: obs.Body, Err: err}
	}

	matched, err := jqTruthy(m.code, input)
	if err != nil || !matched {
		return Verdict{}, err
	}

	var extracted map[string]string
	if m.extract != nil {
		fields, xErr := jqExtract(m.extract, input)
		if xErr != nil {
			return Verdict{}, xErr
		}
		extracted = mergeExtracted(extracted, fields)
	}
	for _, nc := range m.named {
		fields, xErr := jqExtract(nc.code, input)
		if xErr != nil {
			return Verdict{}, xErr
		}
		if v, ok := fields[ScalarExtractField]; ok && len(fields) == 1 {
			extracted = setExtracted(extracted, nc.name, v)
			continue
		}
		extracted = mergeExtracted(extracted, fields)
	}
	return Verdict{Matched: true, Extracted: extracted}, nil
}

// jqTruthy reports whether code yields any truthy output for input.
func jqTruthy(code *gojq.Code, input any) (bool, error) {
	iter := code.Run(input)
	truthy := false
	for {
		v, ok := iter.Next()
		if !ok {
			return truthy, nil
		}
		if err, isErr := v.(error); isErr {
			var halt *gojq.HaltError
			if errors.As(err, &halt) && halt.Value() == nil {
				return truthy, nil
			}
			return false, fmt.Errorf("jq matcher: %w", err)
		}
		switch v {
		case nil, false:
		default:
			truthy = true
		}
	}
}

// jqExtract renders the first output of code as a set of extracted fields.
func jqExtract(code *gojq.Code, input any) (map[string]string, error) {
	// Only the first output is ever consulted, so this reads one value
	// rather than looping: a loop here would be unconditionally terminated
	// on its first pass.
	v, ok := code.Run(input).Next()
	if !ok {
		return nil, nil
	}
	if err, isErr := v.(error); isErr {
		var halt *gojq.HaltError
		if errors.As(err, &halt) && halt.Value() == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("jq matcher: extract: %w", err)
	}
	return fieldsFromValue(v)
}

// fieldsFromValue turns a decoded JSON value into extracted fields: an object
// contributes one field per key, anything else lands under
// [ScalarExtractField]. Nested composites are rendered as compact JSON.
func fieldsFromValue(v any) (map[string]string, error) {
	if obj, ok := v.(map[string]any); ok {
		out := make(map[string]string, len(obj))
		for k, val := range obj {
			s, err := flatten(val)
			if err != nil {
				return nil, err
			}
			out[k] = s
		}
		return out, nil
	}
	s, err := flatten(v)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	return map[string]string{ScalarExtractField: s}, nil
}

// flatten renders a decoded JSON value as a single string.
func flatten(v any) (string, error) {
	if s, ok := stringify(v); ok {
		return s, nil
	}
	if v == nil {
		return "", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		// Intentional: a value jq produced but encoding/json cannot
		// render is still worth reporting, and an unrenderable
		// extracted field must never fail the whole match. Go's own
		// formatting is the fallback.
		return fmt.Sprint(v), nil //nolint:nilerr // deliberate best-effort rendering fallback
	}
	return string(b), nil
}
