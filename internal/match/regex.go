package match

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/peter-trerotola/montitaur/internal/source"
)

// RegexSpec describes a [RegexMatcher].
type RegexSpec struct {
	// Pattern is an RE2 regular expression, tested against the
	// observation's body.
	Pattern string
	// Extractors name extra fields, each Expr being a capture group name or
	// a 1-based group index of Pattern.
	Extractors []NamedExtractor
}

// RegexMatcher matches a regular expression against [source.Observation.Body].
// Named capture groups populate [Verdict].Extracted automatically.
type RegexMatcher struct {
	re      *regexp.Regexp
	names   []string
	extract []regexGroup
}

type regexGroup struct {
	name  string
	index int
}

// CompileRegex compiles spec into a ready matcher, reporting invalid patterns
// and extractors that name a group the pattern does not have.
func CompileRegex(spec RegexSpec) (*RegexMatcher, error) {
	if spec.Pattern == "" {
		return nil, fmt.Errorf("regex matcher: empty pattern")
	}
	re, err := regexp.Compile(spec.Pattern)
	if err != nil {
		return nil, fmt.Errorf("regex matcher: %w", err)
	}
	if err := validateExtractorNames(KindRegex, spec.Extractors); err != nil {
		return nil, err
	}
	names := re.SubexpNames()
	groups := make([]regexGroup, 0, len(spec.Extractors))
	for _, ne := range spec.Extractors {
		idx := -1
		if n, convErr := strconv.Atoi(ne.Expr); convErr == nil {
			if n < 1 || n >= len(names) {
				return nil, fmt.Errorf("regex matcher: extractor %q: no capture group %d in pattern", ne.Name, n)
			}
			idx = n
		} else {
			for i, gn := range names {
				if i > 0 && gn == ne.Expr {
					idx = i
					break
				}
			}
			if idx < 0 {
				return nil, fmt.Errorf("regex matcher: extractor %q: no capture group named %q in pattern", ne.Name, ne.Expr)
			}
		}
		groups = append(groups, regexGroup{name: ne.Name, index: idx})
	}
	return &RegexMatcher{re: re, names: names, extract: groups}, nil
}

// Match implements [Matcher]. A nil body is treated as empty, so a pattern
// that matches the empty string still matches.
func (m *RegexMatcher) Match(obs source.Observation) (Verdict, error) {
	sub := m.re.FindSubmatch(obs.Body)
	if sub == nil {
		return Verdict{}, nil
	}
	var extracted map[string]string
	for i, name := range m.names {
		if i == 0 || name == "" || sub[i] == nil {
			continue
		}
		extracted = setExtracted(extracted, name, string(sub[i]))
	}
	for _, g := range m.extract {
		if g.index < len(sub) && sub[g.index] != nil {
			extracted = setExtracted(extracted, g.name, string(sub[g.index]))
		}
	}
	return Verdict{Matched: true, Extracted: extracted}, nil
}
