package match_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/peter-trerotola/montitaur/internal/match"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// binaryBody is a short run of non-UTF-8 bytes, standing in for the payloads
// sources hand matchers when a target turns out not to be text at all.
var binaryBody = []byte{0x00, 0xff, 0xfe, 0x01, 0x80, 0x0a, 0x00}

func obsBody(body []byte) source.Observation {
	return source.Observation{Source: "http", Target: "https://example.com/x", Body: body}
}

func mustCompile(t *testing.T, spec match.Spec) match.Matcher {
	t.Helper()
	m, err := match.Compile(spec)
	if err != nil {
		t.Fatalf("Compile(%+v) failed: %v", spec, err)
	}
	return m
}

type matchCase struct {
	name      string
	obs       source.Observation
	want      bool
	wantErr   bool
	extracted map[string]string // nil means "do not check"
}

func runMatchCases(t *testing.T, m match.Matcher, cases []matchCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := m.Match(tc.obs)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Match() error = nil, want an error")
				}
				if v.Matched {
					t.Errorf("Match() Matched = true alongside an error, want false")
				}
				return
			}
			if err != nil {
				t.Fatalf("Match() error = %v, want nil", err)
			}
			if v.Matched != tc.want {
				t.Errorf("Match() Matched = %v, want %v", v.Matched, tc.want)
			}
			if tc.extracted != nil && !reflect.DeepEqual(v.Extracted, tc.extracted) {
				t.Errorf("Match() Extracted = %v, want %v", v.Extracted, tc.extracted)
			}
		})
	}
}

func TestCompileRegexInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec match.RegexSpec
	}{
		{"empty pattern", match.RegexSpec{}},
		{"unbalanced paren", match.RegexSpec{Pattern: "foo("}},
		{"bad repetition", match.RegexSpec{Pattern: "a{2,1}"}},
		{"unknown named group", match.RegexSpec{
			Pattern:    `status=(?P<code>\d+)`,
			Extractors: []match.NamedExtractor{{Name: "c", Expr: "nope"}},
		}},
		{"group index out of range", match.RegexSpec{
			Pattern:    `(\d+)`,
			Extractors: []match.NamedExtractor{{Name: "c", Expr: "4"}},
		}},
		{"duplicate extractor name", match.RegexSpec{
			Pattern: `(\d+)-(\w+)`,
			Extractors: []match.NamedExtractor{
				{Name: "c", Expr: "1"},
				{Name: "c", Expr: "2"},
			},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := match.CompileRegex(tc.spec); err == nil {
				t.Fatalf("CompileRegex(%+v) error = nil, want an error", tc.spec)
			}
		})
	}
}

func TestRegexMatcher(t *testing.T) {
	if _, err := match.CompileRegex(match.RegexSpec{
		Pattern:    `version (?P<major>\d+)\.(?P<minor>\d+)`,
		Extractors: []match.NamedExtractor{{Name: "whole", Expr: "0x"}},
	}); err == nil {
		t.Fatalf("CompileRegex with a non-numeric, non-named group expr should fail")
	}
	m, err := match.CompileRegex(match.RegexSpec{
		Pattern:    `version (?P<major>\d+)\.(?P<minor>\d+)`,
		Extractors: []match.NamedExtractor{{Name: "patch_source", Expr: "2"}},
	})
	if err != nil {
		t.Fatalf("CompileRegex failed: %v", err)
	}
	runMatchCases(t, m, []matchCase{
		{
			name: "named groups extracted",
			obs:  obsBody([]byte("app version 2.17 ready")),
			want: true,
			extracted: map[string]string{
				"major":        "2",
				"minor":        "17",
				"patch_source": "17",
			},
		},
		{name: "no match", obs: obsBody([]byte("app is ready")), want: false, extracted: nil},
		{name: "empty body", obs: obsBody([]byte{}), want: false},
		{name: "nil body", obs: obsBody(nil), want: false},
		{name: "binary body", obs: obsBody(binaryBody), want: false},
	})

	anchored, err := match.CompileRegex(match.RegexSpec{Pattern: `^$`})
	if err != nil {
		t.Fatalf("CompileRegex failed: %v", err)
	}
	v, err := anchored.Match(obsBody(nil))
	if err != nil || !v.Matched {
		t.Errorf("empty-matching pattern on nil body = (%v, %v), want (matched, nil)", v, err)
	}
}

func TestCompileJQInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec match.JQSpec
	}{
		{"empty expression", match.JQSpec{}},
		{"syntax error", match.JQSpec{Expr: ".foo |"}},
		{"unknown function", match.JQSpec{Expr: "nosuchfunc"}},
		{"bad extract expression", match.JQSpec{Expr: ".", Extract: "{"}},
		{"bad extractor expression", match.JQSpec{
			Expr:       ".",
			Extractors: []match.NamedExtractor{{Name: "a", Expr: ".["}},
		}},
		{"duplicate extractor name", match.JQSpec{
			Expr: ".",
			Extractors: []match.NamedExtractor{
				{Name: "a", Expr: ".x"},
				{Name: "a", Expr: ".y"},
			},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := match.CompileJQ(tc.spec); err == nil {
				t.Fatalf("CompileJQ(%+v) error = nil, want an error", tc.spec)
			}
		})
	}
}

func TestJQMatcher(t *testing.T) {
	m, err := match.CompileJQ(match.JQSpec{
		Expr:    `.status == "red"`,
		Extract: `{service: .name, status: .status}`,
		Extractors: []match.NamedExtractor{
			{Name: "count", Expr: ".alerts | length"},
			{Name: "first", Expr: ".alerts[0]"},
		},
	})
	if err != nil {
		t.Fatalf("CompileJQ failed: %v", err)
	}
	runMatchCases(t, m, []matchCase{
		{
			name: "truthy with extracts",
			obs:  obsBody([]byte(`{"name":"db","status":"red","alerts":["disk","cpu"]}`)),
			want: true,
			extracted: map[string]string{
				"service": "db",
				"status":  "red",
				"count":   "2",
				"first":   "disk",
			},
		},
		{name: "falsy", obs: obsBody([]byte(`{"name":"db","status":"green"}`)), want: false, extracted: nil},
		{name: "empty body", obs: obsBody([]byte{}), wantErr: true},
		{name: "nil body", obs: obsBody(nil), wantErr: true},
		{name: "binary body", obs: obsBody(binaryBody), wantErr: true},
		{name: "not json", obs: obsBody([]byte("<html></html>")), wantErr: true},
	})

	t.Run("runtime error surfaces", func(t *testing.T) {
		bad, cErr := match.CompileJQ(match.JQSpec{Expr: `.foo | length`})
		if cErr != nil {
			t.Fatalf("CompileJQ failed: %v", cErr)
		}
		if _, err := bad.Match(obsBody([]byte(`{"foo":true}`))); err == nil {
			t.Fatalf("Match() error = nil, want a jq runtime error")
		}
	})

	t.Run("scalar extract lands under value", func(t *testing.T) {
		sm, cErr := match.CompileJQ(match.JQSpec{Expr: `.n > 1`, Extract: `.n`})
		if cErr != nil {
			t.Fatalf("CompileJQ failed: %v", cErr)
		}
		v, mErr := sm.Match(obsBody([]byte(`{"n":42}`)))
		if mErr != nil {
			t.Fatalf("Match() error = %v", mErr)
		}
		if got := v.Extracted[match.ScalarExtractField]; got != "42" {
			t.Errorf("Extracted[%q] = %q, want %q", match.ScalarExtractField, got, "42")
		}
	})

	t.Run("no output is not a match", func(t *testing.T) {
		em, cErr := match.CompileJQ(match.JQSpec{Expr: `.items[]? | select(. == "x")`})
		if cErr != nil {
			t.Fatalf("CompileJQ failed: %v", cErr)
		}
		v, mErr := em.Match(obsBody([]byte(`{"items":["a","b"]}`)))
		if mErr != nil || v.Matched {
			t.Errorf("Match() = (%v, %v), want (no match, nil)", v, mErr)
		}
	})
}

func TestCompileCSSInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec match.CSSSpec
	}{
		{"empty selector", match.CSSSpec{}},
		{"blank selector", match.CSSSpec{Selector: "   "}},
		{"syntax error", match.CSSSpec{Selector: "div##"}},
		{"unclosed attribute", match.CSSSpec{Selector: "a[href"}},
		{"bad extractor selector", match.CSSSpec{
			Selector:   "div",
			Extractors: []match.NamedExtractor{{Name: "a", Expr: "p[["}},
		}},
		{"extractor with empty attr", match.CSSSpec{
			Selector:   "div",
			Extractors: []match.NamedExtractor{{Name: "a", Expr: "a@"}},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := match.CompileCSS(tc.spec); err == nil {
				t.Fatalf("CompileCSS(%+v) error = nil, want an error", tc.spec)
			}
		})
	}
}

func TestCSSMatcher(t *testing.T) {
	const page = `<html><body>
	<h1 class="title"> Hello  </h1>
	<a id="link" href="/next">next page</a>
	</body></html>`

	m, err := match.CompileCSS(match.CSSSpec{
		Selector: "h1.title",
		Extractors: []match.NamedExtractor{
			{Name: "href", Expr: "a#link@href"},
			{Name: "link_text", Expr: "a#link"},
			{Name: "absent", Expr: "span.nope"},
		},
	})
	if err != nil {
		t.Fatalf("CompileCSS failed: %v", err)
	}
	runMatchCases(t, m, []matchCase{
		{
			name: "selector hits",
			obs:  obsBody([]byte(page)),
			want: true,
			extracted: map[string]string{
				match.ScalarExtractField: "Hello",
				"href":                   "/next",
				"link_text":              "next page",
			},
		},
		{name: "selector misses", obs: obsBody([]byte(`<p>nothing</p>`)), want: false, extracted: nil},
		{name: "empty body", obs: obsBody([]byte{}), want: false, extracted: nil},
		{name: "nil body", obs: obsBody(nil), want: false, extracted: nil},
		{name: "binary body", obs: obsBody(binaryBody), want: false},
	})
}

func TestCompileJSONPathInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec match.JSONPathSpec
	}{
		{"empty path", match.JSONPathSpec{}},
		{"syntax error", match.JSONPathSpec{Path: "$.["}},
		{"bad filter", match.JSONPathSpec{Path: "$.items[?(@.x"}},
		{"bad extractor path", match.JSONPathSpec{
			Path:       "$.a",
			Extractors: []match.NamedExtractor{{Name: "x", Expr: "$.["}},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := match.CompileJSONPath(tc.spec); err == nil {
				t.Fatalf("CompileJSONPath(%+v) error = nil, want an error", tc.spec)
			}
		})
	}
}

func TestJSONPathMatcher(t *testing.T) {
	m, err := match.CompileJSONPath(match.JSONPathSpec{
		Path: "$.items[0].id",
		Extractors: []match.NamedExtractor{
			{Name: "title", Expr: "$.items[0].title"},
			{Name: "missing", Expr: "$.items[0].nope"},
		},
	})
	if err != nil {
		t.Fatalf("CompileJSONPath failed: %v", err)
	}
	runMatchCases(t, m, []matchCase{
		{
			name: "path hits",
			obs:  obsBody([]byte(`{"items":[{"id":7,"title":"first"}]}`)),
			want: true,
			extracted: map[string]string{
				match.ScalarExtractField: "7",
				"title":                  "first",
			},
		},
		{name: "path misses", obs: obsBody([]byte(`{"items":[]}`)), want: false, extracted: nil},
		{name: "empty body", obs: obsBody([]byte{}), wantErr: true},
		{name: "nil body", obs: obsBody(nil), wantErr: true},
		{name: "binary body", obs: obsBody(binaryBody), wantErr: true},
	})
}

func TestCompileGlobInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec match.GlobSpec
	}{
		{"empty pattern", match.GlobSpec{}},
		{"unterminated class", match.GlobSpec{Pattern: "foo[a-"}},
		{"trailing escape", match.GlobSpec{Pattern: `foo\`}},
		{"extractors unsupported", match.GlobSpec{
			Pattern:    "*.log",
			Extractors: []match.NamedExtractor{{Name: "a", Expr: "x"}},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := match.CompileGlob(tc.spec); err == nil {
				t.Fatalf("CompileGlob(%+v) error = nil, want an error", tc.spec)
			}
		})
	}
}

func TestGlobMatcher(t *testing.T) {
	target, err := match.CompileGlob(match.GlobSpec{Pattern: "/var/log/**/*.log"})
	if err != nil {
		t.Fatalf("CompileGlob failed: %v", err)
	}
	runMatchCases(t, target, []matchCase{
		{
			name:      "target hits",
			obs:       source.Observation{Source: "file", Target: "/var/log/app/today.log"},
			want:      true,
			extracted: map[string]string{match.TargetField: "/var/log/app/today.log"},
		},
		{name: "target misses", obs: source.Observation{Target: "/etc/hosts"}, want: false, extracted: nil},
		{name: "no target", obs: source.Observation{Body: []byte("/var/log/a/b.log")}, want: false, extracted: nil},
	})

	lines, err := match.CompileGlob(match.GlobSpec{Pattern: "ERROR *", MatchBodyLines: true})
	if err != nil {
		t.Fatalf("CompileGlob failed: %v", err)
	}
	runMatchCases(t, lines, []matchCase{
		{
			name:      "body line hits",
			obs:       source.Observation{Target: "/tmp/x", Body: []byte("INFO ok\r\nERROR disk full\nINFO done\n")},
			want:      true,
			extracted: map[string]string{match.LineField: "ERROR disk full"},
		},
		{name: "no line hits", obs: source.Observation{Target: "/tmp/x", Body: []byte("INFO ok\n")}, want: false},
		{name: "empty body", obs: source.Observation{Target: "/tmp/x", Body: []byte{}}, want: false},
		{name: "nil body", obs: source.Observation{Target: "/tmp/x"}, want: false},
		{name: "binary body", obs: source.Observation{Target: "/tmp/x", Body: binaryBody}, want: false},
	})
}

func TestCompileStatusInvalid(t *testing.T) {
	for _, expect := range []string{"", "   ", "abc", "2xx3", "x", "200-abc", "299-200", "200,,201", "20x-30x"} {
		t.Run("expect "+expect, func(t *testing.T) {
			if _, err := match.CompileStatus(match.StatusSpec{Expect: expect}); err == nil {
				t.Fatalf("CompileStatus(%q) error = nil, want an error", expect)
			}
		})
	}
	t.Run("extractors unsupported", func(t *testing.T) {
		_, err := match.CompileStatus(match.StatusSpec{
			Expect:     "2xx",
			Extractors: []match.NamedExtractor{{Name: "a", Expr: "x"}},
		})
		if err == nil {
			t.Fatalf("CompileStatus with extractors error = nil, want an error")
		}
	})
}

func TestStatusMatcher(t *testing.T) {
	tests := []struct {
		name    string
		expect  string
		meta    map[string]string
		want    bool
		wantErr bool
	}{
		{name: "exact http hit", expect: "200", meta: map[string]string{"status": "200"}, want: true},
		{name: "exact http miss", expect: "200", meta: map[string]string{"status": "404"}, want: false},
		{name: "class hit", expect: "2xx", meta: map[string]string{"status": "204"}, want: true},
		{name: "class miss", expect: "2xx", meta: map[string]string{"status": "301"}, want: false},
		{name: "single-x class", expect: "50x", meta: map[string]string{"status": "503"}, want: true},
		{name: "range hit", expect: "400-499", meta: map[string]string{"status": "418"}, want: true},
		{name: "range miss", expect: "400-499", meta: map[string]string{"status": "500"}, want: false},
		{name: "list hit", expect: "200,301,5xx", meta: map[string]string{"status": "502"}, want: true},
		{name: "exit code hit", expect: "0", meta: map[string]string{"exit_code": "0"}, want: true},
		{name: "exit code miss", expect: "0", meta: map[string]string{"exit_code": "2"}, want: false},
		{name: "status wins over exit code", expect: "200", meta: map[string]string{"status": "200", "exit_code": "1"}, want: true},
		{name: "no metadata", expect: "2xx", meta: nil, wantErr: true},
		{name: "blank metadata", expect: "2xx", meta: map[string]string{"status": "  "}, wantErr: true},
		{name: "non-numeric metadata", expect: "2xx", meta: map[string]string{"status": "OK"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := match.CompileStatus(match.StatusSpec{Expect: tc.expect})
			if err != nil {
				t.Fatalf("CompileStatus(%q) failed: %v", tc.expect, err)
			}
			v, err := m.Match(source.Observation{Source: "http", Meta: tc.meta})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Match() error = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Match() error = %v", err)
			}
			if v.Matched != tc.want {
				t.Errorf("Match() Matched = %v, want %v", v.Matched, tc.want)
			}
			if v.Matched && v.Extracted[match.StatusField] == "" {
				t.Errorf("Match() Extracted[%q] is empty, want the observed code", match.StatusField)
			}
		})
	}
}

// stub is a matcher with a fixed verdict, for exercising the wrappers.
type stub struct {
	matched   bool
	extracted map[string]string
	err       error
}

func (s stub) Match(source.Observation) (match.Verdict, error) {
	if s.err != nil {
		return match.Verdict{}, s.err
	}
	return match.Verdict{Matched: s.matched, Extracted: s.extracted}, nil
}

func TestNegate(t *testing.T) {
	sentinel := errors.New("undecidable")
	tests := []struct {
		name    string
		inner   stub
		want    bool
		wantErr error
	}{
		{name: "match becomes no match", inner: stub{matched: true, extracted: map[string]string{"a": "1"}}, want: false},
		{name: "no match becomes match", inner: stub{matched: false}, want: true},
		{name: "error passes through", inner: stub{err: sentinel}, wantErr: sentinel},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := match.Negate(tc.inner).Match(obsBody(nil))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Match() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Match() error = %v", err)
			}
			if v.Matched != tc.want {
				t.Errorf("Match() Matched = %v, want %v", v.Matched, tc.want)
			}
			if v.Extracted != nil {
				t.Errorf("Match() Extracted = %v, want nil for an inverted verdict", v.Extracted)
			}
		})
	}
}

func TestAllMerging(t *testing.T) {
	sentinel := errors.New("undecidable")
	tests := []struct {
		name      string
		inner     []match.Matcher
		want      bool
		wantErr   error
		extracted map[string]string
	}{
		{
			name: "later wins on conflict",
			inner: []match.Matcher{
				stub{matched: true, extracted: map[string]string{"a": "1", "b": "first"}},
				stub{matched: true, extracted: map[string]string{"b": "second", "c": "3"}},
			},
			want:      true,
			extracted: map[string]string{"a": "1", "b": "second", "c": "3"},
		},
		{
			name: "short-circuits on a non-match",
			inner: []match.Matcher{
				stub{matched: true, extracted: map[string]string{"a": "1"}},
				stub{matched: false},
				stub{err: sentinel},
			},
			want:      false,
			extracted: nil,
		},
		{
			name:    "error propagates",
			inner:   []match.Matcher{stub{matched: true}, stub{err: sentinel}},
			wantErr: sentinel,
		},
		{
			name:      "empty list matches everything",
			inner:     nil,
			want:      true,
			extracted: nil,
		},
		{
			name:      "nil extracted stays nil",
			inner:     []match.Matcher{stub{matched: true}, stub{matched: true}},
			want:      true,
			extracted: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := match.All(tc.inner...).Match(obsBody(nil))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Match() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Match() error = %v", err)
			}
			if v.Matched != tc.want {
				t.Errorf("Match() Matched = %v, want %v", v.Matched, tc.want)
			}
			if !reflect.DeepEqual(v.Extracted, tc.extracted) {
				t.Errorf("Match() Extracted = %v, want %v", v.Extracted, tc.extracted)
			}
		})
	}
}

func TestParseExtractors(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		got, err := match.ParseExtractors([]string{"name=.name", " code = .status "})
		if err != nil {
			t.Fatalf("ParseExtractors() error = %v", err)
		}
		want := []match.NamedExtractor{
			{Name: "name", Expr: ".name"},
			{Name: "code", Expr: " .status "},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ParseExtractors() = %+v, want %+v", got, want)
		}
	})
	t.Run("none", func(t *testing.T) {
		got, err := match.ParseExtractors(nil)
		if err != nil || got != nil {
			t.Errorf("ParseExtractors(nil) = (%v, %v), want (nil, nil)", got, err)
		}
	})
	for _, bad := range []string{"noequals", "=expr", "name=", "name=   "} {
		t.Run("invalid "+bad, func(t *testing.T) {
			if _, err := match.ParseExtractors([]string{bad}); err == nil {
				t.Fatalf("ParseExtractors(%q) error = nil, want an error", bad)
			}
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		if _, err := match.ParseExtractors([]string{"a=.x", "a=.y"}); err == nil {
			t.Fatalf("ParseExtractors() error = nil, want a duplicate-name error")
		}
	})
}

func TestCompileSpec(t *testing.T) {
	t.Run("every kind compiles", func(t *testing.T) {
		specs := []match.Spec{
			{Kind: match.KindRegex, Pattern: `ok`},
			{Kind: match.KindJQ, Pattern: `.ok`},
			{Kind: match.KindCSS, Pattern: `div.ok`},
			{Kind: match.KindJSONPath, Pattern: `$.ok`},
			{Kind: match.KindGlob, Pattern: `*.ok`},
			{Kind: match.KindStatus, Pattern: `2xx`},
			{Kind: match.KindAll, Sub: []match.Spec{{Kind: match.KindRegex, Pattern: `ok`}}},
		}
		ms, err := match.CompileAll(specs)
		if err != nil {
			t.Fatalf("CompileAll() error = %v", err)
		}
		if len(ms) != len(specs) {
			t.Fatalf("CompileAll() returned %d matchers, want %d", len(ms), len(specs))
		}
	})

	t.Run("bad kinds and patterns", func(t *testing.T) {
		bad := []match.Spec{
			{},
			{Kind: "nope", Pattern: "x"},
			{Kind: match.KindRegex, Pattern: "("},
			{Kind: match.KindAll},
			{Kind: match.KindAll, Sub: []match.Spec{{Kind: match.KindJQ, Pattern: ".|"}}},
		}
		for i, spec := range bad {
			if _, err := match.Compile(spec); err == nil {
				t.Errorf("Compile(bad spec %d: %+v) error = nil, want an error", i, spec)
			}
		}
		if _, err := match.CompileAll([]match.Spec{{Kind: match.KindRegex, Pattern: "ok"}, {}}); err == nil {
			t.Errorf("CompileAll() error = nil, want an error from the second spec")
		}
	})

	t.Run("negate flag applies", func(t *testing.T) {
		m := mustCompile(t, match.Spec{Kind: match.KindRegex, Pattern: "down", Negate: true})
		v, err := m.Match(obsBody([]byte("all systems up")))
		if err != nil {
			t.Fatalf("Match() error = %v", err)
		}
		if !v.Matched {
			t.Errorf("Match() Matched = false, want true for a negated non-match")
		}
	})

	t.Run("all spec merges extracted", func(t *testing.T) {
		m := mustCompile(t, match.Spec{Kind: match.KindAll, Sub: []match.Spec{
			{Kind: match.KindStatus, Pattern: "2xx"},
			{Kind: match.KindRegex, Pattern: `build (?P<build>\d+)`},
			{Kind: match.KindJQ, Pattern: `true`, Extract: `{build: "overridden"}`},
		}})
		obs := source.Observation{
			Source: "http",
			Target: "https://example.com",
			Body:   []byte(`{"note":"build 42"}`),
			Meta:   map[string]string{"status": "201"},
		}
		v, err := m.Match(obs)
		if err != nil {
			t.Fatalf("Match() error = %v", err)
		}
		want := map[string]string{"status": "201", "build": "overridden"}
		if !v.Matched || !reflect.DeepEqual(v.Extracted, want) {
			t.Errorf("Match() = (%v, %v), want matched with %v", v.Matched, v.Extracted, want)
		}
	})
}
