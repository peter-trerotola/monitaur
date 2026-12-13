package match

import "strconv"

// CompareCursors orders two cursor values, the high-water marks a --cursor
// expression extracts.
//
// It lives beside [Program] because this package already owns the other half of
// the job: a cursor is whatever a jq program rendered out of an item, and
// comparing two of those renderings is the same question asked one step later.
// Keeping the ordering here is what lets the engine's live new-only filter and
// `monitaurus match --cursor-from`, which simulates that filter offline, agree
// by construction rather than by two authors remembering the same rules.
//
// Two integers are compared numerically, so "9" precedes "10" — a sequence
// number is the obvious cursor and must not be ordered as text. Everything else
// is compared lexicographically, which is what an RFC 3339 timestamp, a ULID
// and a fixed-width decimal like a Slack `ts` all want, and which cannot lose
// precision the way reading them as floats would. An empty value is below
// everything, so a caller with no cursor expression degenerates cleanly into
// identity-only tracking.
func CompareCursors(a, b string) int {
	if a == b {
		return 0
	}
	switch {
	case a == "":
		return -1
	case b == "":
		return 1
	}
	ai, aErr := strconv.ParseInt(a, 10, 64)
	bi, bErr := strconv.ParseInt(b, 10, 64)
	if aErr == nil && bErr == nil {
		switch {
		case ai < bi:
			return -1
		case ai > bi:
			return 1
		default:
			return 0
		}
	}
	if a < b {
		return -1
	}
	return 1
}
