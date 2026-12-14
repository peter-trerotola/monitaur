package match

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/peter-trerotola/montitaur/internal/source"
)

// Meta keys and extracted field names used by the status matcher.
const (
	// MetaStatus is the observation metadata key holding an HTTP status.
	MetaStatus = "status"
	// MetaExitCode is the observation metadata key holding a process exit
	// code.
	MetaExitCode = "exit_code"
	// StatusField holds the status or exit code a status matcher saw.
	StatusField = "status"
)

// StatusSpec describes a [StatusMatcher].
type StatusSpec struct {
	// Expect is a comma-separated list of accepted codes. Each item is an
	// exact code ("200"), a wildcard class ("2xx", "50x") or an inclusive
	// range ("200-299").
	Expect string
	// Extractors are not supported by this matcher.
	Extractors []NamedExtractor
}

// StatusMatcher compares Meta["status"] (http sources) or Meta["exit_code"]
// (exec sources) against a set of accepted codes.
type StatusMatcher struct {
	raw    string
	ranges []statusRange
}

type statusRange struct {
	lo, hi int
}

// CompileStatus compiles spec into a ready matcher, reporting malformed
// expectations.
func CompileStatus(spec StatusSpec) (*StatusMatcher, error) {
	if strings.TrimSpace(spec.Expect) == "" {
		return nil, fmt.Errorf("status matcher: empty expectation")
	}
	if err := rejectExtractors(KindStatus, spec.Extractors); err != nil {
		return nil, err
	}
	m := &StatusMatcher{raw: spec.Expect}
	for _, item := range strings.Split(spec.Expect, ",") {
		r, err := parseStatusItem(strings.TrimSpace(item))
		if err != nil {
			return nil, err
		}
		m.ranges = append(m.ranges, r)
	}
	return m, nil
}

func parseStatusItem(item string) (statusRange, error) {
	if item == "" {
		return statusRange{}, fmt.Errorf("status matcher: empty item in expectation")
	}
	if lo, hi, ok := strings.Cut(item, "-"); ok {
		l, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			return statusRange{}, fmt.Errorf("status matcher: invalid range %q", item)
		}
		h, err := strconv.Atoi(strings.TrimSpace(hi))
		if err != nil {
			return statusRange{}, fmt.Errorf("status matcher: invalid range %q", item)
		}
		if l > h {
			return statusRange{}, fmt.Errorf("status matcher: inverted range %q", item)
		}
		return statusRange{lo: l, hi: h}, nil
	}
	lower := strings.ToLower(item)
	if n := strings.Count(lower, "x"); n > 0 {
		prefix := strings.TrimRight(lower, "x")
		if len(prefix)+n != len(lower) || prefix == "" {
			return statusRange{}, fmt.Errorf("status matcher: invalid wildcard %q", item)
		}
		base, err := strconv.Atoi(prefix)
		if err != nil {
			return statusRange{}, fmt.Errorf("status matcher: invalid wildcard %q", item)
		}
		span := 1
		for i := 0; i < n; i++ {
			span *= 10
		}
		return statusRange{lo: base * span, hi: base*span + span - 1}, nil
	}
	code, err := strconv.Atoi(lower)
	if err != nil {
		return statusRange{}, fmt.Errorf("status matcher: invalid code %q", item)
	}
	return statusRange{lo: code, hi: code}, nil
}

// Match implements [Matcher]. An observation carrying neither a status nor an
// exit code is an error: there is nothing to compare.
func (m *StatusMatcher) Match(obs source.Observation) (Verdict, error) {
	raw, ok := obs.Meta[MetaStatus]
	if !ok || strings.TrimSpace(raw) == "" {
		raw, ok = obs.Meta[MetaExitCode]
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return Verdict{}, fmt.Errorf("status matcher: observation has no %q or %q metadata", MetaStatus, MetaExitCode)
	}
	raw = strings.TrimSpace(raw)
	code, err := strconv.Atoi(raw)
	if err != nil {
		return Verdict{}, fmt.Errorf("status matcher: metadata %q is not a number", raw)
	}
	for _, r := range m.ranges {
		if code >= r.lo && code <= r.hi {
			return Verdict{Matched: true, Extracted: map[string]string{StatusField: raw}}, nil
		}
	}
	return Verdict{}, nil
}
