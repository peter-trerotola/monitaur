package match

import "github.com/peter-trerotola/montitaur/internal/source"

// NegateMatcher inverts another matcher's verdict.
type NegateMatcher struct {
	inner Matcher
}

// Negate wraps inner so that its Matched result is inverted. Errors pass
// through unchanged — an inverted non-decision is still a non-decision — and
// the inverted verdict carries no extracted fields, since nothing was matched.
func Negate(inner Matcher) *NegateMatcher {
	return &NegateMatcher{inner: inner}
}

// Match implements [Matcher].
func (m *NegateMatcher) Match(obs source.Observation) (Verdict, error) {
	v, err := m.inner.Match(obs)
	if err != nil {
		return Verdict{}, err
	}
	return Verdict{Matched: !v.Matched}, nil
}

// AllMatcher ANDs a list of matchers.
type AllMatcher struct {
	inner []Matcher
}

// All wraps matchers so that an observation matches only when every one of
// them matches. Evaluation short-circuits on the first non-match or error, and
// the extracted fields of the matchers that ran are merged in order, so a
// later matcher's value for a given name wins.
//
// All with no matchers matches everything, which makes it a safe identity when
// a caller assembles the list dynamically; [Compile] refuses an empty
// [KindAll] spec, where emptiness is a configuration mistake instead.
func All(matchers ...Matcher) *AllMatcher {
	return &AllMatcher{inner: matchers}
}

// Match implements [Matcher].
func (m *AllMatcher) Match(obs source.Observation) (Verdict, error) {
	var extracted map[string]string
	for _, inner := range m.inner {
		v, err := inner.Match(obs)
		if err != nil {
			return Verdict{}, err
		}
		if !v.Matched {
			return Verdict{}, nil
		}
		extracted = mergeExtracted(extracted, v.Extracted)
	}
	return Verdict{Matched: true, Extracted: extracted}, nil
}
