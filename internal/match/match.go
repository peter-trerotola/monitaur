// Package match defines the frozen contract for deciding whether an
// observation satisfies a condition.
//
// Only the interface and its result type live here. Concrete matchers (jq,
// CSS selector, regex, glob, status-code checks and so on) are added in later
// waves, in this package or subpackages of it.
package match

import "github.com/peter-trerotola/montitaur/internal/source"

// Verdict is a matcher's decision about a single observation.
type Verdict struct {
	// Matched reports whether the observation satisfied the matcher.
	Matched bool
	// Extracted carries named values pulled out of the observation, such as
	// a captured regex group or the result of a jq expression. It is only
	// meaningful when Matched is true, and may be nil.
	Extracted map[string]string
}

// Matcher decides whether an observation satisfies a condition.
//
// Implementations must be safe for concurrent use and must not mutate the
// observation they are given. A returned error means the matcher could not
// reach a decision (a malformed payload, for instance); it is distinct from a
// confident "no", which is a [Verdict] with Matched false and a nil error.
type Matcher interface {
	Match(obs source.Observation) (Verdict, error)
}
