package match

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// Extracted field names used by the glob matcher.
const (
	// TargetField holds the observation target a glob matched.
	TargetField = "target"
	// LineField holds the first body line a glob matched.
	LineField = "line"
)

// GlobSpec describes a [GlobMatcher].
type GlobSpec struct {
	// Pattern is a doublestar glob tested against
	// [source.Observation.Target].
	Pattern string
	// MatchBodyLines additionally tests every line of the body, so an
	// observation matches when its target or any of its lines does.
	MatchBodyLines bool
	// Extractors are not supported by this matcher.
	Extractors []NamedExtractor
}

// GlobMatcher matches a glob against an observation's target and, optionally,
// against each line of its body.
type GlobMatcher struct {
	pattern   string
	bodyLines bool
}

// CompileGlob compiles spec into a ready matcher, reporting malformed globs.
func CompileGlob(spec GlobSpec) (*GlobMatcher, error) {
	if spec.Pattern == "" {
		return nil, fmt.Errorf("glob matcher: empty pattern")
	}
	if !doublestar.ValidatePattern(spec.Pattern) {
		return nil, fmt.Errorf("glob matcher: invalid pattern %q", spec.Pattern)
	}
	if err := rejectExtractors(KindGlob, spec.Extractors); err != nil {
		return nil, err
	}
	return &GlobMatcher{pattern: spec.Pattern, bodyLines: spec.MatchBodyLines}, nil
}

// Match implements [Matcher].
func (m *GlobMatcher) Match(obs source.Observation) (Verdict, error) {
	if obs.Target != "" {
		ok, err := doublestar.Match(m.pattern, obs.Target)
		if err != nil {
			return Verdict{}, fmt.Errorf("glob matcher: %w", err)
		}
		if ok {
			return Verdict{Matched: true, Extracted: map[string]string{TargetField: obs.Target}}, nil
		}
	}
	if !m.bodyLines || len(obs.Body) == 0 {
		return Verdict{}, nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(obs.Body))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		ok, err := doublestar.Match(m.pattern, line)
		if err != nil {
			return Verdict{}, fmt.Errorf("glob matcher: %w", err)
		}
		if ok {
			return Verdict{Matched: true, Extracted: map[string]string{LineField: line}}, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return Verdict{}, fmt.Errorf("glob matcher: reading body: %w", err)
	}
	return Verdict{}, nil
}
