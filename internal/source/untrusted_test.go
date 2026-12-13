package source_test

import (
	"testing"

	"github.com/peter-trerotola/monitaurus/internal/source"
)

// TestUntrustedClassifiesEverySourceKind is the security classification table.
//
// It is written out in full, one row per source kind, because the point of the
// classification is that somebody decided it: a source added without a row
// here falls into the cautious default and is marked untrusted, which is the
// right accident to have, but the row is how the decision is recorded.
func TestUntrustedClassifiesEverySourceKind(t *testing.T) {
	tests := []struct {
		kind string
		want bool
		why  string
	}{
		{"mcp", true, "a tool result is whatever the server's users wrote: Slack messages, Linear comments"},
		{"webhook", true, "the body comes from anyone who can reach the port"},
		{"pg", true, "a NOTIFY payload, and a row, are written by whoever can write to the database"},
		{"ws", true, "a frame is authored by the server, or by other clients of it"},
		{"sse", true, "an event is authored by the server"},
		{"http", true, "a response body is authored by whatever answered"},
		{"github", true, "comments, review bodies and check output are written by third parties"},
		{"grpc", true, "a response message is authored by whatever answered"},

		// The two that are not marked. This is not a claim that they are
		// safe — see the doc comment on Untrusted — it is a claim that
		// monitaurus cannot tell, because the operator chose the target.
		{"file", false, "the operator chose the path; monitaurus cannot say whose words the file holds"},
		{"exec", false, "the operator wrote the command line; monitaurus cannot say whose words it prints"},

		// The default for anything unrecognised is the cautious answer.
		{"something-added-later", true, "an unclassified kind is treated as untrusted"},
		{"", true, "so is an empty kind"},
	}

	for _, tc := range tests {
		t.Run(tc.kind, func(t *testing.T) {
			if got := source.Untrusted(tc.kind); got != tc.want {
				t.Errorf("Untrusted(%q) = %t, want %t: %s", tc.kind, got, tc.want, tc.why)
			}
		})
	}
}
