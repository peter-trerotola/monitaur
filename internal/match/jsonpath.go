package match

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ohler55/ojg/jp"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// JSONPathSpec describes a [JSONPathMatcher].
type JSONPathSpec struct {
	// Path is a JSONPath expression evaluated against the JSON-decoded
	// body. The observation matches when the path selects at least one
	// value.
	Path string
	// Extractors name extra fields, each Expr being its own JSONPath
	// expression.
	Extractors []NamedExtractor
}

// JSONPathMatcher matches a JSONPath expression against a JSON body. When it
// matches, the first selected value is stored in [Verdict].Extracted under
// [ScalarExtractField].
type JSONPathMatcher struct {
	expr    jp.Expr
	extract []namedPath
}

type namedPath struct {
	name string
	expr jp.Expr
}

func compilePath(what, expr string) (jp.Expr, error) {
	x, err := jp.ParseString(expr)
	if err != nil {
		return nil, fmt.Errorf("jsonpath matcher: %s %q: %w", what, expr, err)
	}
	return x, nil
}

// CompileJSONPath compiles spec into a ready matcher, reporting invalid paths.
func CompileJSONPath(spec JSONPathSpec) (*JSONPathMatcher, error) {
	if strings.TrimSpace(spec.Path) == "" {
		return nil, fmt.Errorf("jsonpath matcher: empty path")
	}
	x, err := compilePath("path", spec.Path)
	if err != nil {
		return nil, err
	}
	if err := validateExtractorNames(KindJSONPath, spec.Extractors); err != nil {
		return nil, err
	}
	m := &JSONPathMatcher{expr: x}
	for _, ne := range spec.Extractors {
		px, pErr := compilePath("extractor "+ne.Name, ne.Expr)
		if pErr != nil {
			return nil, pErr
		}
		m.extract = append(m.extract, namedPath{name: ne.Name, expr: px})
	}
	return m, nil
}

// Match implements [Matcher]. A body that is empty or is not valid JSON is an
// error: the matcher cannot reach a decision about it.
func (m *JSONPathMatcher) Match(obs source.Observation) (Verdict, error) {
	if len(obs.Body) == 0 {
		return Verdict{}, &NotJSON{What: "jsonpath matcher"}
	}
	var input any
	if err := json.Unmarshal(obs.Body, &input); err != nil {
		return Verdict{}, &NotJSON{What: "jsonpath matcher", Body: obs.Body, Err: err}
	}
	results := m.expr.Get(input)
	if len(results) == 0 {
		return Verdict{}, nil
	}
	first, err := flatten(results[0])
	if err != nil {
		return Verdict{}, err
	}
	extracted := setExtracted(nil, ScalarExtractField, first)
	for _, np := range m.extract {
		vals := np.expr.Get(input)
		if len(vals) == 0 {
			continue
		}
		s, fErr := flatten(vals[0])
		if fErr != nil {
			return Verdict{}, fErr
		}
		extracted = setExtracted(extracted, np.name, s)
	}
	return Verdict{Matched: true, Extracted: extracted}, nil
}
