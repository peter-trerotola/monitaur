package match_test

import (
	"errors"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/match"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// substring is the minimal conforming matcher, present to keep the frozen
// interface honest: if its signature changes, this stops compiling.
type substring struct {
	want string
	key  string
}

func (s substring) Match(obs source.Observation) (match.Verdict, error) {
	if obs.Body == nil {
		return match.Verdict{}, errors.New("no body to match against")
	}
	if !contains(string(obs.Body), s.want) {
		return match.Verdict{}, nil
	}
	return match.Verdict{
		Matched:   true,
		Extracted: map[string]string{s.key: s.want},
	}, nil
}

func contains(haystack, needle string) bool {
	return len(needle) == 0 || len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

var _ match.Matcher = substring{}

func TestMatcherContract(t *testing.T) {
	m := substring{want: "ready", key: "state"}

	tests := []struct {
		name        string
		obs         source.Observation
		wantMatched bool
		wantErr     bool
	}{
		{
			name:        "a confident yes",
			obs:         source.Observation{Body: []byte(`{"status":"ready"}`)},
			wantMatched: true,
		},
		{
			name: "a confident no is not an error",
			obs:  source.Observation{Body: []byte(`{"status":"starting"}`)},
		},
		{
			name:    "an undecidable observation is an error",
			obs:     source.Observation{},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := m.Match(tc.obs)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if v.Matched != tc.wantMatched {
				t.Errorf("Matched = %v, want %v", v.Matched, tc.wantMatched)
			}
			if tc.wantMatched && v.Extracted["state"] != "ready" {
				t.Errorf("Extracted = %v, want the captured value", v.Extracted)
			}
			if !tc.wantMatched && len(v.Extracted) != 0 {
				t.Errorf("Extracted = %v, want nothing extracted without a match", v.Extracted)
			}
		})
	}
}

func TestZeroVerdictIsANo(t *testing.T) {
	var v match.Verdict
	if v.Matched {
		t.Error("the zero Verdict must mean no match")
	}
	if v.Extracted != nil {
		t.Error("the zero Verdict must extract nothing")
	}
}

func TestMatcherDoesNotMutateTheObservation(t *testing.T) {
	body := []byte(`{"status":"ready"}`)
	obs := source.Observation{Body: body, Meta: map[string]string{"status": "200"}}

	if _, err := (substring{want: "ready", key: "state"}).Match(obs); err != nil {
		t.Fatalf("Match: %v", err)
	}
	if string(obs.Body) != `{"status":"ready"}` {
		t.Errorf("body was mutated: %s", obs.Body)
	}
	if len(obs.Meta) != 1 || obs.Meta["status"] != "200" {
		t.Errorf("meta was mutated: %v", obs.Meta)
	}
}
