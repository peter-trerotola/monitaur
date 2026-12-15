package mcpsrc_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
)

// writeConfig writes an agent configuration file and returns a reference to
// one of its servers.
func writeConfig(t *testing.T, name, body, server string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path + "#" + server
}

func TestParseRef(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ref        string
		path       string
		server     string
		wantErr    string
		wantErrStr bool
	}{
		{ref: "~/.claude.json#linear", path: "~/.claude.json", server: "linear"},
		{ref: ".mcp.json#my-server", path: ".mcp.json", server: "my-server"},
		// The file name may contain a '#', so the last one splits.
		{ref: "./odd#name/.mcp.json#linear", path: "./odd#name/.mcp.json", server: "linear"},
		{ref: ".mcp.json", wantErr: "needs a server name", wantErrStr: true},
		{ref: ".mcp.json#", wantErr: "names no server", wantErrStr: true},
		{ref: "#linear", wantErr: "names no file", wantErrStr: true},
	}
	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			t.Parallel()
			path, server, err := mcpsrc.ParseRef(tc.ref)
			if tc.wantErrStr {
				if err == nil {
					t.Fatalf("ParseRef(%q) accepted it", tc.ref)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q does not mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRef(%q): %v", tc.ref, err)
			}
			if path != tc.path || server != tc.server {
				t.Errorf("ParseRef(%q) = %q, %q; want %q, %q", tc.ref, path, server, tc.path, tc.server)
			}
		})
	}
}

// claudeCodeGlobal is the shape of a project's .mcp.json and of the global
// map in ~/.claude.json.
const claudeCodeGlobal = `{
  "mcpServers": {
    "linear": {
      "command": "npx",
      "args": ["-y", "linear-mcp-server"],
      "env": {"LINEAR_API_KEY": "lin_api_xxx"}
    },
    "selfhosted": {
      "type": "http",
      "url": "https://mcp.internal.example.com/mcp",
      "headers": {"Authorization": "Bearer abc"}
    }
  }
}`

func TestLoadConfigRefReadsAStdioServer(t *testing.T) {
	t.Parallel()
	ref := writeConfig(t, ".mcp.json", claudeCodeGlobal, "linear")

	spec, err := mcpsrc.LoadConfigRef(ref)
	if err != nil {
		t.Fatalf("LoadConfigRef: %v", err)
	}
	if !spec.Stdio() {
		t.Fatal("the entry names a command but Stdio() is false")
	}
	if spec.Name != "linear" || spec.Command != "npx" {
		t.Errorf("spec = %+v, want the linear command", spec)
	}
	if len(spec.Argv) != 2 || spec.Argv[1] != "linear-mcp-server" {
		t.Errorf("Argv = %v, want the file's args", spec.Argv)
	}
	if spec.Env["LINEAR_API_KEY"] != "lin_api_xxx" {
		t.Errorf("Env = %v, want the file's env", spec.Env)
	}
}

func TestLoadConfigRefReadsAnHTTPServer(t *testing.T) {
	t.Parallel()
	ref := writeConfig(t, "mcp.json", claudeCodeGlobal, "selfhosted")

	spec, err := mcpsrc.LoadConfigRef(ref)
	if err != nil {
		t.Fatalf("LoadConfigRef: %v", err)
	}
	if spec.Stdio() {
		t.Error("an http entry reports itself as stdio")
	}
	if spec.URL != "https://mcp.internal.example.com/mcp" {
		t.Errorf("URL = %q, want the file's url", spec.URL)
	}
	if spec.Headers["Authorization"] != "Bearer abc" {
		t.Errorf("Headers = %v, want the file's headers", spec.Headers)
	}
}

func TestLoadConfigRefReadsAProjectScope(t *testing.T) {
	t.Parallel()
	// ~/.claude.json keeps per-project servers under projects.<path>.
	body := `{
  "projects": {
    "/home/dev/app": {
      "mcpServers": {"grafana": {"command": "mcp-grafana", "args": ["--stdio"]}}
    }
  }
}`
	ref := writeConfig(t, ".claude.json", body, "grafana")

	spec, err := mcpsrc.LoadConfigRef(ref)
	if err != nil {
		t.Fatalf("LoadConfigRef: %v", err)
	}
	if spec.Command != "mcp-grafana" {
		t.Errorf("Command = %q, want mcp-grafana", spec.Command)
	}
}

func TestLoadConfigRefPrefersTheGlobalScope(t *testing.T) {
	t.Parallel()
	body := `{
  "mcpServers": {"linear": {"command": "global-linear"}},
  "projects": {
    "/a": {"mcpServers": {"linear": {"command": "project-linear"}}}
  }
}`
	ref := writeConfig(t, ".claude.json", body, "linear")

	spec, err := mcpsrc.LoadConfigRef(ref)
	if err != nil {
		t.Fatalf("LoadConfigRef: %v", err)
	}
	if spec.Command != "global-linear" {
		t.Errorf("Command = %q; the global map should win over a project's", spec.Command)
	}
}

func TestLoadConfigRefRefusesAnAmbiguousProjectScope(t *testing.T) {
	t.Parallel()
	body := `{
  "projects": {
    "/a": {"mcpServers": {"linear": {"command": "a-linear"}}},
    "/b": {"mcpServers": {"linear": {"command": "b-linear"}}}
  }
}`
	ref := writeConfig(t, ".claude.json", body, "linear")

	_, err := mcpsrc.LoadConfigRef(ref)
	if err == nil {
		t.Fatal("an ambiguous reference was accepted")
	}
	for _, want := range []string{"2 projects", "/a", "/b", "--server-cmd"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadConfigRefListsWhatThereIsOnATypo(t *testing.T) {
	t.Parallel()
	ref := writeConfig(t, ".mcp.json", claudeCodeGlobal, "linaer")

	_, err := mcpsrc.LoadConfigRef(ref)
	if err == nil {
		t.Fatal("a misspelled server name was accepted")
	}
	for _, want := range []string{"linaer", "linear", "selfhosted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadConfigRefRefusesAClaudeAIRemoteConnector(t *testing.T) {
	t.Parallel()
	body := `{
  "mcpServers": {
    "linear-connector": {"type": "http", "url": "https://mcp.claude.ai/connectors/linear"}
  }
}`
	ref := writeConfig(t, ".claude.json", body, "linear-connector")

	_, err := mcpsrc.LoadConfigRef(ref)
	if err == nil {
		t.Fatal("a claude.ai remote connector was accepted")
	}
	// The refusal has to say what is wrong and what to do instead, not
	// merely decline.
	for _, want := range []string{"remote connector", "OAuth", "--server-cmd", "--url --token"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadConfigRefRefusesAnSSEServer(t *testing.T) {
	t.Parallel()
	body := `{"mcpServers": {"old": {"type": "sse", "url": "https://example.com/sse"}}}`
	ref := writeConfig(t, ".mcp.json", body, "old")

	_, err := mcpsrc.LoadConfigRef(ref)
	if err == nil {
		t.Fatal("an sse-transport entry was accepted")
	}
	if !strings.Contains(err.Error(), "streamable-http") {
		t.Errorf("error %q does not name the transport monitaur does speak", err)
	}
}

func TestLoadConfigRefRejectsIncoherentEntries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "both",
			body: `{"mcpServers": {"x": {"command": "a", "url": "https://e.example.com/mcp"}}}`,
			want: "both a command and a url",
		},
		{
			name: "neither",
			body: `{"mcpServers": {"x": {"type": "http"}}}`,
			want: "neither a command nor a url",
		},
		{
			name: "not an endpoint",
			body: `{"mcpServers": {"x": {"url": "ftp://example.com/mcp"}}}`,
			want: "not an http or https endpoint",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := mcpsrc.LoadConfigRef(writeConfig(t, ".mcp.json", tc.body, "x"))
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigRefReportsAMissingFile(t *testing.T) {
	t.Parallel()
	_, err := mcpsrc.LoadConfigRef(filepath.Join(t.TempDir(), "nope.json") + "#linear")
	if err == nil {
		t.Fatal("a missing file was accepted")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("error %q does not say the file could not be read", err)
	}
}

func TestLoadConfigRefReportsUnparseableJSON(t *testing.T) {
	t.Parallel()
	_, err := mcpsrc.LoadConfigRef(writeConfig(t, ".mcp.json", "{not json", "x"))
	if err == nil {
		t.Fatal("an unparseable file was accepted")
	}
	if !strings.Contains(err.Error(), "parse") {
		t.Errorf("error %q does not say the file could not be parsed", err)
	}
}

func TestLoadConfigRefReportsAFileWithNoServers(t *testing.T) {
	t.Parallel()
	_, err := mcpsrc.LoadConfigRef(writeConfig(t, ".mcp.json", `{"other": true}`, "x"))
	if err == nil {
		t.Fatal("a file with no servers was accepted")
	}
	if !strings.Contains(err.Error(), "no MCP servers") {
		t.Errorf("error %q does not say the file declares no servers", err)
	}
}

func TestLoadConfigRefReadsAnOAuthClient(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"mcpServers":{"slack":{"type":"http","url":"https://mcp.slack.com/mcp",` +
		`"oauth":{"clientId":"123.456","callbackPort":3118}}}}`)
	path := filepath.Join(t.TempDir(), ".mcp.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := mcpsrc.LoadConfigRef(path + "#slack")
	if err != nil {
		t.Fatal(err)
	}
	if spec.OAuthClientID != "123.456" || spec.OAuthCallbackPort != 3118 {
		t.Errorf("oauth = %q, %d", spec.OAuthClientID, spec.OAuthCallbackPort)
	}
}
