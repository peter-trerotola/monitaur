package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/config"
)

const sample = `
version: 1
defaults:
  timeout: 15m
  mode: all
  interval: 10s
conditions:
  ci-green:
    source: http
    url: https://api.example.com/runs/42
    jq: .conclusion == "success"
  artifact:
    source: file
    path: ./dist/app.tar.gz
    interval: 2s
`

func TestParse(t *testing.T) {
	f, err := config.Parse([]byte(sample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Version != 1 {
		t.Errorf("Version = %d, want 1", f.Version)
	}
	if got := f.Defaults.Timeout.Duration(); got != 15*time.Minute {
		t.Errorf("Defaults.Timeout = %s, want 15m", got)
	}
	if f.Defaults.Mode != "all" {
		t.Errorf("Defaults.Mode = %q, want all", f.Defaults.Mode)
	}
	if got := f.Defaults.Interval.Duration(); got != 10*time.Second {
		t.Errorf("Defaults.Interval = %s, want 10s", got)
	}
	if len(f.Conditions) != 2 {
		t.Fatalf("got %d conditions, want 2", len(f.Conditions))
	}

	ci := f.Conditions["ci-green"]
	if ci.Source != "http" || ci.URL != "https://api.example.com/runs/42" {
		t.Errorf("ci-green = %+v", ci)
	}
	if ci.JQ != `.conclusion == "success"` {
		t.Errorf("ci-green jq = %q", ci.JQ)
	}
	if got := f.Conditions["artifact"].Interval.Duration(); got != 2*time.Second {
		t.Errorf("artifact interval = %s, want 2s", got)
	}
}

// TestParseEmptyDocument records the deliberate change from wave 0: an empty
// document is no longer an empty config but an error, because a run with no
// conditions would wait for nothing.
func TestParseEmptyDocument(t *testing.T) {
	err := parseErr(t, "")
	if !strings.Contains(err.Error(), "at least one condition") {
		t.Errorf("error = %q, want it to mention the missing conditions", err)
	}
}

func TestParseRejectsMalformedYAML(t *testing.T) {
	if _, err := config.Parse([]byte("conditions:\n  - [unclosed")); err == nil {
		t.Error("Parse must report malformed YAML")
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitaurus.yaml")
	if err := os.WriteFile(path, []byte(sample), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(f.Conditions) != 2 {
		t.Errorf("got %d conditions, want 2", len(f.Conditions))
	}
}

// TestLoadNamesTheFile keeps the path in the message: a run may load a config
// whose name the user never typed.
func TestLoadNamesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(path, []byte("conditions:\n  ci:\n    source: nope\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := config.Load(path)
	if err == nil {
		t.Fatal("Load must reject an unknown source")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error = %q, want it to name %s", err, path)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := config.Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Error("Load must report a missing file")
	}
}

// TestLoadJSONByExtension checks that the extension picks the syntax.
func TestLoadJSONByExtension(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitaurus.json")
	body := `{"conditions":{"ready":{"source":"file","path":"/tmp/ready"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if f.Conditions["ready"].Path != "/tmp/ready" {
		t.Errorf("conditions = %+v", f.Conditions)
	}
}

// TestSniffJSONWithoutExtension exercises the content sniffer, which is what
// an extensionless or oddly named config falls back to.
func TestSniffJSONWithoutExtension(t *testing.T) {
	raw := "\n\n{\"conditions\":{\"r\":{\"source\":\"file\",\"path\":\"/tmp/r\"}}}"
	f, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if f.Conditions["r"].Path != "/tmp/r" {
		t.Errorf("conditions = %+v", f.Conditions)
	}
}

func TestErrorListIsTyped(t *testing.T) {
	err := parseErr(t, "conditions:\n  ci:\n    source: http\n    nope: 1\n")
	var list config.ErrorList
	if !errors.As(err, &list) {
		t.Fatalf("error %T is not an ErrorList", err)
	}
	if len(list) == 0 {
		t.Fatal("empty ErrorList")
	}
	if list[0].Path != "conditions.ci.nope" {
		t.Errorf("Path = %q, want conditions.ci.nope", list[0].Path)
	}
}

func TestDefaultsApplication(t *testing.T) {
	f, err := config.Parse([]byte(`
defaults:
  interval: 1m
  timeout: 10m
conditions:
  inherits:
    source: file
    path: /tmp/a
  overrides:
    source: file
    path: /tmp/b
    interval: 2s
    timeout: 30s
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := f.Conditions["inherits"].Interval.Duration(); got != time.Minute {
		t.Errorf("inherits.Interval = %s, want 1m", got)
	}
	if got := f.Conditions["inherits"].Timeout.Duration(); got != 10*time.Minute {
		t.Errorf("inherits.Timeout = %s, want 10m", got)
	}
	if got := f.Conditions["overrides"].Interval.Duration(); got != 2*time.Second {
		t.Errorf("overrides.Interval = %s, want 2s", got)
	}
	if got := f.Conditions["overrides"].Timeout.Duration(); got != 30*time.Second {
		t.Errorf("overrides.Timeout = %s, want 30s", got)
	}
	if f.Defaults.Mode != "all" {
		t.Errorf("Defaults.Mode = %q, want the default \"all\"", f.Defaults.Mode)
	}
}

func TestDurationForms(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		want time.Duration
	}{
		{`interval: 90s`, 90 * time.Second},
		{`interval: 1h30m`, 90 * time.Minute},
		{`interval: 250ms`, 250 * time.Millisecond},
		{`interval: 5`, 5 * time.Second},
		{`interval: 0`, 0},
		{`interval: "0.5"`, 500 * time.Millisecond},
	} {
		doc := "defaults:\n  " + tc.doc + "\nconditions:\n  c:\n    source: file\n    path: /tmp/x\n"
		f, err := config.Parse([]byte(doc))
		if err != nil {
			t.Errorf("%s: Parse: %v", tc.doc, err)
			continue
		}
		if got := f.Defaults.Interval.Duration(); got != tc.want {
			t.Errorf("%s: interval = %s, want %s", tc.doc, got, tc.want)
		}
	}
}

func TestCmdScalarAndList(t *testing.T) {
	scalar, err := config.Parse([]byte("conditions:\n  b:\n    source: exec\n    cmd: make build\n    regex: ok\n"))
	if err != nil {
		t.Fatalf("scalar cmd: %v", err)
	}
	if got := scalar.Conditions["b"].Cmd; len(got) != 1 || got[0] != "make build" {
		t.Errorf("scalar cmd = %q", got)
	}
	list, err := config.Parse([]byte("conditions:\n  b:\n    source: exec\n    cmd: [make, build]\n    regex: ok\n"))
	if err != nil {
		t.Fatalf("list cmd: %v", err)
	}
	if got := list.Conditions["b"].Cmd; len(got) != 2 || got[1] != "build" {
		t.Errorf("list cmd = %q", got)
	}
}

func TestIsCredentialRef(t *testing.T) {
	for _, ref := range []string{
		"env:GITHUB_TOKEN", "file:/run/secrets/tok", "cmd:pass show gh",
		"keychain:api", "keyring:api", "stdin:", "stdin:token", "literal:abc",
	} {
		if !config.IsCredentialRef(ref) {
			t.Errorf("IsCredentialRef(%q) = false, want true", ref)
		}
	}
	for _, notRef := range []string{"", "hunter2", "env:", "Bearer abc", "https://example.com/"} {
		if config.IsCredentialRef(notRef) {
			t.Errorf("IsCredentialRef(%q) = true, want false", notRef)
		}
	}
}

func TestIsTemplate(t *testing.T) {
	if !config.IsTemplate("Bearer {{env:TOK}}") {
		t.Error("a {{...}} value must read as a template")
	}
	if config.IsTemplate("{{unterminated") {
		t.Error("an unterminated template must not read as one")
	}
}

// TestSecretHeuristicAcceptsOrdinaryValues guards the false-positive side of
// the heuristic: a config full of normal header values must still load.
func TestSecretHeuristicAcceptsOrdinaryValues(t *testing.T) {
	ordinary := []string{
		"application/vnd.github.v3+json",
		"build-2024-01-02-release-candidate",
		"no-cache",
		"a-very-long-lowercase-header-value-without-digits",
		"monitaurus-integration-test-run-0001",
	}
	for i, v := range ordinary {
		doc := "conditions:\n  c:\n    source: http\n    url: https://example.com/\n    regex: ok\n    headers:\n      X-Test: '" + v + "'\n"
		if _, err := config.Parse([]byte(doc)); err != nil {
			t.Errorf("case %d: header %q was rejected: %v", i, v, err)
		}
	}
}

func TestSecretHeuristicRejectsLiterals(t *testing.T) {
	literals := []string{
		"ghp_AbCdEf0123456789AbCdEf0123456789",
		"github_pat_11ABCDEFG0aBcDeFgHiJkLmNoP",
		"xoxb-notarealtoken-abcdefghijklmnop",
		"sk-proj-AbCdEf0123456789AbCdEf01",
		"Zk3Qp9vXbN2mLr7TyW4sCd8HgFj6Ae0U",
	}
	for _, v := range literals {
		doc := "conditions:\n  c:\n    source: http\n    url: https://example.com/\n    regex: ok\n    headers:\n      Authorization: '" + v + "'\n"
		err := parseErr(t, doc)
		if !strings.Contains(err.Error(), "credential reference") {
			t.Errorf("header %q: error = %q, want credential-reference advice", v, err)
		}
	}
}

// TestSecretHeuristicAcceptsExecCommands pins the fix for a reported false
// positive: a two-field exec command line was read as "scheme token", so
// "/tmp/pr-checks-json.sh <sha>" was refused while the same command run
// through "sh" was accepted. The reduction past the first field now applies
// only to real credential scheme words, so both forms load.
func TestSecretHeuristicAcceptsExecCommands(t *testing.T) {
	for _, cmd := range []string{
		"/tmp/pr-checks-json.sh 5d9a3c3b8bbc203005b102f84344e013710490fb",
		"sh /tmp/pr-checks-json.sh 5d9a3c3b8bbc203005b102f84344e013710490fb",
		"/tmp/pr-head-json.sh 341",
		"sh /tmp/pr-head-json.sh 341",
	} {
		doc := "conditions:\n  c:\n    source: exec\n    cmd: '" + cmd + "'\n    jq: '.pending == 0'\n"
		if _, err := config.Parse([]byte(doc)); err != nil {
			t.Errorf("cmd %q was rejected: %v", cmd, err)
		}
	}
}

// TestSecretHeuristicStillRejectsCredentialPositions keeps the guard strong
// where it matters: the two-field reduction narrowing must not let a real
// token through behind a scheme word, and a bare generated literal in a
// credential position is still refused.
func TestSecretHeuristicStillRejectsCredentialPositions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		pattern string
		prefix  string
	}{
		{"bearer provider token", "Bearer ghp_0123456789abcdefghijklmnopqrstuvwxyz", `provider token prefix "ghp_"`, "ghp_0123…"},
		{"bare provider token", "ghp_0123456789abcdefghijklmnopqrstuvwxyz", `provider token prefix "ghp_"`, "ghp_0123…"},
		{"bare hex literal", "5d9a3c3b8bbc203005b102f84344e013710490fb", "high-entropy hex literal (40 chars,", "5d9a3c3b…"},
		{"mixed-case token", "Zk3Qp9vXbN2mLr7TyW4sCd8HgFj6Ae0U", "high-entropy mixed-case token (32 chars,", "Zk3Qp9vX…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := "conditions:\n  c:\n    source: github\n    repo: o/r\n    jq: .ok\n    token: '" + tc.value + "'\n"
			err := parseErr(t, doc)
			got := err.Error()
			if !strings.Contains(got, tc.pattern) {
				t.Errorf("error = %q, want it to name the matched pattern %q", got, tc.pattern)
			}
			if !strings.Contains(got, tc.prefix) {
				t.Errorf("error = %q, want the truncated substring %q", got, tc.prefix)
			}
			if !strings.Contains(got, "credential reference") {
				t.Errorf("error = %q, want the remediation advice kept as the tail", got)
			}
			// The live value must never be echoed in full.
			if strings.Contains(got, tc.value) {
				t.Errorf("error = %q, must not print the suspected secret in full", got)
			}
		})
	}
}

// TestCredentialReferenceForms accepts the shapes an author legitimately
// writes in a credential position.
func TestCredentialReferenceForms(t *testing.T) {
	for _, v := range []string{
		"env:GITHUB_TOKEN",
		"Bearer env:GITHUB_TOKEN",
		"Bearer {{env:GITHUB_TOKEN}}",
		"{{env:GITHUB_TOKEN}}",
		"file:/run/secrets/gh",
		"keychain:github",
	} {
		doc := "conditions:\n  c:\n    source: http\n    url: https://example.com/\n    regex: ok\n    headers:\n      Authorization: '" + v + "'\n"
		if _, err := config.Parse([]byte(doc)); err != nil {
			t.Errorf("Authorization: %q was rejected: %v", v, err)
		}
	}
}

func parseErr(t *testing.T, doc string) error {
	t.Helper()
	_, err := config.Parse([]byte(doc))
	if err == nil {
		t.Fatalf("Parse must reject:\n%s", doc)
	}
	return err
}

func TestValidateCollectsEveryProblem(t *testing.T) {
	err := parseErr(t, `
conditions:
  a:
    source: http
  b:
    source: nope
`)
	var list config.ErrorList
	if !errors.As(err, &list) {
		t.Fatalf("error %T is not an ErrorList", err)
	}
	if len(list) < 3 {
		t.Errorf("got %d problems, want every one of them reported at once:\n%v", len(list), err)
	}
}

func TestFlagConfig(t *testing.T) {
	f, err := config.FlagConfig(config.FlagInput{
		Source:   "http",
		Target:   "https://example.com/health",
		Status:   "2xx",
		Interval: "5s",
		Timeout:  "2m",
		Headers:  map[string]string{"Authorization": "env:TOKEN"},
	})
	if err != nil {
		t.Fatalf("FlagConfig: %v", err)
	}
	c, ok := f.Conditions["default"]
	if !ok {
		t.Fatalf("conditions = %v, want a \"default\" condition", f.Conditions)
	}
	if c.URL != "https://example.com/health" {
		t.Errorf("URL = %q", c.URL)
	}
	if got := c.Interval.Duration(); got != 5*time.Second {
		t.Errorf("Interval = %s, want 5s inherited from the flag defaults", got)
	}
	if got := c.Timeout.Duration(); got != 2*time.Minute {
		t.Errorf("Timeout = %s, want 2m", got)
	}
	if f.Defaults.Mode != "all" {
		t.Errorf("Mode = %q, want all", f.Defaults.Mode)
	}
	if f.Version != config.Version {
		t.Errorf("Version = %d, want %d", f.Version, config.Version)
	}
}

func TestFlagConfigRoutesTarget(t *testing.T) {
	for _, tc := range []struct {
		source string
		target string
		get    func(config.Condition) string
	}{
		{"http", "https://example.com/", func(c config.Condition) string { return c.URL }},
		{"sse", "https://example.com/e", func(c config.Condition) string { return c.URL }},
		{"ws", "wss://example.com/s", func(c config.Condition) string { return c.URL }},
		{"file", "/tmp/ready", func(c config.Condition) string { return c.Path }},
		{"exec", "make build", func(c config.Condition) string { return strings.Join(c.Cmd, " ") }},
		{"grpc", "svc:443", func(c config.Condition) string { return c.Addr }},
		{"mcp", "list_issues", func(c config.Condition) string { return c.Tool }},
		{"github", "owner/repo", func(c config.Condition) string { return c.Repo }},
	} {
		in := config.FlagInput{Name: "it", Source: tc.source, Target: tc.target, Regex: "ok"}
		switch tc.source {
		case "grpc":
			in.Method = "pkg.Svc/Method"
		case "mcp":
			in.ServerCmd = "npx -y some-mcp-server"
		}
		f, err := config.FlagConfig(in)
		if err != nil {
			t.Errorf("%s: FlagConfig: %v", tc.source, err)
			continue
		}
		if got := tc.get(f.Conditions["it"]); got != tc.target {
			t.Errorf("%s: target landed as %q, want %q", tc.source, got, tc.target)
		}
	}
}

func TestFlagConfigErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   config.FlagInput
		want string
	}{
		{"no source", config.FlagInput{Target: "x"}, "--source"},
		{"unknown source", config.FlagInput{Source: "telnet", Target: "x"}, "unknown source"},
		{"no target", config.FlagInput{Source: "http"}, "needs url"},
		{"bad duration", config.FlagInput{Source: "file", Target: "/tmp/x", Interval: "10 secs"}, "--interval"},
		{"negative duration", config.FlagInput{Source: "file", Target: "/tmp/x", Timeout: "-1s"}, "--timeout"},
		{"two matchers", config.FlagInput{Source: "http", Target: "https://x/", Regex: "a", JQ: ".b"}, "only one of"},
		{"no matcher", config.FlagInput{Source: "http", Target: "https://x/"}, "needs a matcher"},
		{"bad name", config.FlagInput{Name: "has space", Source: "file", Target: "/tmp/x"}, "invalid condition name"},
		{"literal secret", config.FlagInput{Source: "github", Target: "o/r", Regex: "ok", Token: "ghp_AbCdEf0123456789AbCdEf0123456789"}, "credential reference"},
		{"bad mode", config.FlagInput{Source: "file", Target: "/tmp/x", Mode: "either"}, "defaults.mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.FlagConfig(tc.in)
			if err == nil {
				t.Fatalf("FlagConfig(%+v) must fail", tc.in)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestFormatString(t *testing.T) {
	for f, want := range map[config.Format]string{
		config.FormatAuto: "auto",
		config.FormatYAML: "yaml",
		config.FormatJSON: "json",
	} {
		if got := f.String(); got != want {
			t.Errorf("Format(%d) = %q, want %q", f, got, want)
		}
	}
}

func TestDurationString(t *testing.T) {
	f, err := config.Parse([]byte("defaults:\n  timeout: 90s\nconditions:\n  c:\n    source: file\n    path: /tmp/x\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := f.Defaults.Timeout.String(); got != "1m30s" {
		t.Errorf("String() = %q, want 1m30s", got)
	}
}
