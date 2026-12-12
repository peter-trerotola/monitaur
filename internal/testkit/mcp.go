package testkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPStubEnv is the environment variable carrying a fake MCP server's script.
// Its presence tells [RunMCPStub] that this process was started as a server
// rather than as a test run.
const MCPStubEnv = "MONITAURUS_MCP_STUB"

// MCPResult is one scripted answer to a tools/call.
type MCPResult struct {
	// Text is returned as a single text content block.
	Text string `json:"text,omitempty"`
	// Structured is returned as structuredContent. It takes precedence
	// over Text in what a client sees, which is exactly the precedence the
	// mcp source documents.
	Structured json.RawMessage `json:"structured,omitempty"`
	// IsError marks the result as a tool-level failure: a result, not a
	// protocol error.
	IsError bool `json:"is_error,omitempty"`
	// Error, when set, makes the handler return a protocol-level error
	// with this message instead of a result.
	Error string `json:"error,omitempty"`
}

// MCPScript describes how a fake MCP server should behave.
//
// It is JSON so that the same description can configure an in-process server,
// a subprocess speaking stdio, and an HTTP endpoint — the three shapes the mcp
// source has to be tested against.
type MCPScript struct {
	// ServerName is the name the server reports at initialize. Empty means
	// "fake-mcp".
	ServerName string `json:"server_name,omitempty"`
	// Tools are the tool names advertised by tools/list. Empty means one
	// tool called "probe".
	Tools []string `json:"tools,omitempty"`
	// Results are returned by successive calls to any tool: the first call
	// gets Results[0], the second Results[1], and so on. The last entry
	// repeats forever, so a one-entry script is a server that always says
	// the same thing. An empty script returns empty text.
	Results []MCPResult `json:"results,omitempty"`
	// Token, when set, is the bearer credential the HTTP server requires.
	// A request without it is answered 401, which is what the source's
	// re-resolution path needs to see.
	Token string `json:"token,omitempty"`
	// RequireEnv names environment variables the stdio server refuses to
	// start without, which is how --env is proved to reach the child.
	RequireEnv map[string]string `json:"require_env,omitempty"`
	// Grow makes successive calls return a *growing* array, which is what a
	// chat history or an issue list actually does. It takes precedence over
	// Results. See [MCPGrow].
	Grow *MCPGrow `json:"grow,omitempty"`
}

// MCPGrow describes a tool whose answer accumulates: the first call returns
// some of the items, a later call returns those plus more.
//
// Scripting this with [MCPScript.Results] would mean writing every page out in
// full, and the page is the thing under test — a wait that must not replay the
// first page and must report exactly what the second one added.
type MCPGrow struct {
	// Field is the object key the items are returned under. Empty means
	// "messages".
	Field string `json:"field,omitempty"`
	// Items are the items in the order they come into existence.
	Items []json.RawMessage `json:"items,omitempty"`
	// Counts is how many items are visible on each successive call: the
	// first call shows Counts[0] of them, the second Counts[1], and so on,
	// with the last entry repeating for ever. Empty means one more item per
	// call.
	Counts []int `json:"counts,omitempty"`
}

// pageAt renders the answer to call number n, counting from zero.
func (g *MCPGrow) pageAt(n int) string {
	field := g.Field
	if field == "" {
		field = "messages"
	}

	visible := n + 1
	if len(g.Counts) > 0 {
		if n < len(g.Counts) {
			visible = g.Counts[n]
		} else {
			visible = g.Counts[len(g.Counts)-1]
		}
	}
	visible = min(max(visible, 0), len(g.Items))

	var b strings.Builder
	b.WriteString(`{"`)
	b.WriteString(field)
	b.WriteString(`":[`)
	for i, item := range g.Items[:visible] {
		if i > 0 {
			b.WriteString(",")
		}
		b.Write(item)
	}
	b.WriteString(`]}`)
	return b.String()
}

// DefaultMCPTool is the tool name a script with no tools advertises.
const DefaultMCPTool = "probe"

// NewMCPServer builds the fake server one script describes. It is exported so
// that a test can connect to it over an in-memory transport, with no process
// and no socket involved.
func NewMCPServer(script MCPScript) *mcpsdk.Server {
	name := script.ServerName
	if name == "" {
		name = "fake-mcp"
	}
	tools := script.Tools
	if len(tools) == 0 {
		tools = []string{DefaultMCPTool}
	}

	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "0.0.1"}, nil)

	var mu sync.Mutex
	calls := 0
	handler := func(_ context.Context, _ *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		mu.Lock()
		n := calls
		calls++
		mu.Unlock()

		if script.Grow != nil {
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: script.Grow.pageAt(n)}},
			}, nil
		}

		res := scriptResult(script.Results, n)

		if res.Error != "" {
			return nil, errors.New(res.Error)
		}
		out := &mcpsdk.CallToolResult{IsError: res.IsError}
		if len(res.Structured) > 0 {
			var v any
			if err := json.Unmarshal(res.Structured, &v); err != nil {
				return nil, fmt.Errorf("testkit: bad structured result: %w", err)
			}
			out.StructuredContent = v
		}
		if res.Text != "" || out.StructuredContent == nil {
			out.Content = []mcpsdk.Content{&mcpsdk.TextContent{Text: res.Text}}
		}
		return out, nil
	}

	for _, tool := range tools {
		srv.AddTool(&mcpsdk.Tool{
			Name:        tool,
			Description: "a scripted tool",
			InputSchema: map[string]any{"type": "object"},
		}, handler)
	}
	return srv
}

// scriptResult picks the answer for call number n, repeating the last entry.
func scriptResult(results []MCPResult, n int) MCPResult {
	switch {
	case len(results) == 0:
		return MCPResult{}
	case n < len(results):
		return results[n]
	default:
		return results[len(results)-1]
	}
}

// MCPStub is a scripted stand-in for a stdio MCP server.
//
// Like [ExecStub] it works by re-executing the test binary with [MCPStubEnv]
// set, which keeps it fully cross-platform: no shell, no shebang, no temporary
// scripts. A package using it must call [RunMCPStub] at the top of its
// TestMain:
//
//	func TestMain(m *testing.M) {
//		testkit.RunMCPStub()
//		os.Exit(m.Run())
//	}
type MCPStub struct {
	// Path is the executable to run: this test binary.
	Path string
	// Env is the environment to run it with, including [MCPStubEnv].
	Env []string
	// Script is the behaviour it will perform.
	Script MCPScript
}

// NewMCPStub returns a stdio server stub that behaves as script describes.
func NewMCPStub(t *testing.T, script MCPScript) *MCPStub {
	t.Helper()
	raw, err := json.Marshal(script)
	if err != nil {
		t.Fatalf("testkit: marshal mcp script: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("testkit: locate test binary: %v", err)
	}
	return &MCPStub{
		Path:   self,
		Env:    append(os.Environ(), MCPStubEnv+"="+string(raw)),
		Script: script,
	}
}

// Argv returns the command and arguments that run the stub, for a source's
// server-argv configuration.
func (s *MCPStub) Argv() []string { return []string{s.Path} }

// EnvMap returns the environment entries a source must set on the child for
// the stub to recognise itself.
//
// It is given as explicit values rather than as names to forward, because a
// source that strips the parent environment — which is the behaviour worth
// having — would not pass the script through, and a test binary re-executed
// without its script runs the whole suite again. One such accident forks until
// the kernel says no, so this is the only supported way to start the stub.
func (s *MCPStub) EnvMap() map[string]string {
	raw, err := json.Marshal(s.Script)
	if err != nil {
		return nil
	}
	return map[string]string{MCPStubEnv: string(raw)}
}

// Command returns a command that runs the stub, for a caller that drives the
// transport itself.
func (s *MCPStub) Command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.Path)
	cmd.Env = s.Env
	return cmd
}

// RunMCPStub checks whether this process was started as a fake MCP server
// and, if so, serves the scripted protocol on stdio until its client goes
// away. It returns normally when the process is an ordinary test run, so it is
// safe to call unconditionally from TestMain.
func RunMCPStub() {
	raw, ok := os.LookupEnv(MCPStubEnv)
	if !ok {
		return
	}
	var script MCPScript
	if err := json.Unmarshal([]byte(raw), &script); err != nil {
		fmt.Fprintf(os.Stderr, "testkit: bad mcp script: %v\n", err)
		os.Exit(99)
	}
	for name, want := range script.RequireEnv {
		if got := os.Getenv(name); got != want {
			fmt.Fprintf(os.Stderr, "testkit: fake mcp server wants %s=%q, got %q\n", name, want, got)
			os.Exit(98)
		}
	}
	if err := NewMCPServer(script).Run(context.Background(), &mcpsdk.StdioTransport{}); err != nil {
		fmt.Fprintf(os.Stderr, "testkit: fake mcp server: %v\n", err)
		os.Exit(97)
	}
	os.Exit(0)
}

// MCPHTTPServer stands up the fake server on the streamable-HTTP transport and
// returns its endpoint. When the script names a token, a request without that
// bearer credential is answered 401 before the protocol is reached.
func MCPHTTPServer(t *testing.T, script MCPScript) string {
	t.Helper()
	srv := NewMCPServer(script)
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil)

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if script.Token != "" && r.Header.Get("Authorization") != "Bearer "+script.Token {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fake"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL
}
