// Package docs_test runs the documentation.
//
// Every command fence in cookbook.md that is preceded by a
// `<!-- test: name [mode] -->` marker is executed or validated here, so the
// cookbook cannot drift from the binary. Two modes:
//
//	run      the fence is executed verbatim against a local fake and must
//	         produce the documented exit code and NDJSON
//	syntax   the fence needs real credentials or the public internet, so it
//	         is only parsed: every flag it names must exist
//
// A fence written in YAML is a fixture rather than a command: its first line
// names the file it should be written to, and a recipe refers to it by marker
// name.
package docs_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// binDir holds the monitaur binary built once for the whole package, on a
// PATH of its own so that a fence can say `monitaur` and mean this build.
var binDir string

// recipeTimeout bounds one recipe. The documented timeouts are realistic
// (30m), so a recipe that stops matching must be killed by the test rather
// than by the flag it documents.
const recipeTimeout = 20 * time.Second

// mcpFakeName is the scripted MCP server built alongside the binary, which the
// mcp recipes are run against.
var mcpFakeName = func() string {
	if runtime.GOOS == "windows" {
		return "mcpfake.exe"
	}
	return "mcpfake"
}()

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "monitaur-docs")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}
	name := "monitaur"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	build := exec.Command("go", "build", "-o", filepath.Join(dir, name), "../cmd/monitaur")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
	fake := exec.Command("go", "build", "-o", filepath.Join(dir, mcpFakeName), "../internal/testkit/mcpfake")
	fake.Stderr = os.Stderr
	if err := fake.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build mcpfake:", err)
		os.Exit(1)
	}
	binDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// --- the cookbook, parsed -------------------------------------------------

type fence struct {
	name string
	mode string // run, syntax, or "" for an unmarked fence
	lang string
	body string
	line int
}

var markerRE = regexp.MustCompile(`^<!--\s*test:\s*([a-z0-9-]+)(?:\s+([a-z]+))?\s*-->$`)

// parseFences reads a markdown file into its fenced code blocks, carrying the
// marker that precedes a block onto it.
func parseFences(t *testing.T, path string) []fence {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	var out []fence
	var pendingName, pendingMode string
	var cur *fence
	var body strings.Builder

	for i, line := range strings.Split(string(raw), "\n") {
		if cur != nil {
			if strings.HasPrefix(line, "```") {
				cur.body = body.String()
				out = append(out, *cur)
				cur, body = nil, strings.Builder{}
				continue
			}
			body.WriteString(line)
			body.WriteString("\n")
			continue
		}
		if m := markerRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			pendingName, pendingMode = m[1], m[2]
			if pendingMode == "" {
				pendingMode = "run"
			}
			continue
		}
		if strings.HasPrefix(line, "```") {
			cur = &fence{
				name: pendingName,
				mode: pendingMode,
				lang: strings.TrimSpace(strings.TrimPrefix(line, "```")),
				line: i + 1,
			}
			pendingName, pendingMode = "", ""
			continue
		}
	}
	if cur != nil {
		t.Fatalf("%s: unterminated code fence opened at line %d", path, cur.line)
	}
	return out
}

func cookbookPath() string { return filepath.Join("cookbook.md") }

// --- fixtures -------------------------------------------------------------

// fixture says how to run one marked fence: what to stand up in place of the
// world, what to rewrite in the command line, and what to expect back.
type fixture struct {
	// setup prepares the fake and returns the literal rewrites to apply to
	// the fence before running it. Only targets are ever rewritten; every
	// flag and matcher runs exactly as documented.
	setup func(t *testing.T, dir string) map[string]string
	// files names YAML fixture fences to write into the working directory,
	// by marker name.
	files []string
	// wantExit is the exit code the recipe must produce.
	wantExit int
	// wantNDJSON requires every stdout line to be a monitaur event.
	wantNDJSON bool
	// wantMatch requires at least one match event on stdout.
	wantMatch bool
	// wantStdout is a substring stdout must contain.
	wantStdout string
	// wantStderr is a substring stderr must contain.
	wantStderr string
}

// fixtures covers every fence in the cookbook whose mode is run. A marked
// fence with no entry here fails the suite, so adding a recipe to the
// documentation forces a decision about testing it.
var fixtures = map[string]fixture{
	// `match` needs no fake at all: the sample is written into the recipe.
	// Its stdout is a verdict rather than an event stream, so wantNDJSON
	// stays off and the documented line is asserted verbatim instead.
	"match-jq": {
		wantStdout: `{"matched":true,"extracted":{"version":"1.4.2"}}`,
	},
	"match-regex": {
		wantStdout: "{\"matched\":true}\nexit 0",
	},
	// --cursor-from simulates a resumed run offline, so this one also
	// needs no fake: the three documented verdict lines are the contract.
	"match-cursor-from": {
		wantStdout: `{"item":2,"key":"m3@2026-12-13T00:00:03Z","cursor":"2026-12-13T00:00:03Z","state":"new","matched":true}`,
	},
	"gh-actions-exec": {
		setup:      fakeGH(`[{"status":"completed","conclusion":"success"}]`, `gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion`),
		wantNDJSON: true,
		wantMatch:  true,
	},
	"gh-actions-exec-green": {
		setup:      fakeGH(`[{"status":"completed","conclusion":"success"}]`, `gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion`),
		wantNDJSON: true,
		wantMatch:  true,
	},
	"deploy-green": {
		setup:      fakeHealth,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"log-errors": {
		setup:      fakeLog,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"sse-deploy": {
		setup:      fakeSSE,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"sse-count": {
		setup:      fakeSSE,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"config-check": {
		files:      []string{"ci-config"},
		wantStdout: "ok, 3 condition(s)",
	},
	"ws-subscribe": {
		setup:      fakeWS,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"ws-check": {
		files:      []string{"ws-config"},
		wantStdout: "ok, 1 condition(s)",
	},
	"grpc-check": {
		files:      []string{"grpc-config"},
		wantStdout: "ok, 1 condition(s)",
	},
	"gh-config-check": {
		files:      []string{"gh-config"},
		wantStdout: "ok, 2 condition(s)",
	},
	"mcp-linear-approval": {
		setup:      fakeMCP,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"mcp-check": {
		files:      []string{"mcp-config"},
		wantStdout: "ok, 2 condition(s)",
	},
	// The chat recipe is the one the new-only mode exists for, so it is run
	// against a server whose comment array really does grow between calls:
	// two comments on the first poll (the baseline, reported as nothing),
	// three from the second poll on. Exactly one match must come out.
	"mcp-chat-new": {
		setup:      growingMCP([]int{2, 3}),
		wantNDJSON: true,
		wantMatch:  true,
	},
	// The escalation recipe polls a page that does *not* change: the same
	// comment, every tick, which is what `seen_count >= 3` is counting.
	"mcp-escalate": {
		setup:      growingMCP([]int{1}),
		wantNDJSON: true,
		wantMatch:  true,
	},
	// The webhook recipes need no fake at all beyond a free port: the fence
	// carries its own sender, so the listener, the socket, the HMAC and the
	// POST are all real. Only the port is rewritten, so two recipes running
	// in the same package cannot collide with each other or with whatever
	// else the machine has bound.
	"webhook-signed": {
		setup:      freePortFor("127.0.0.1:38417"),
		wantNDJSON: true,
		wantMatch:  true,
	},
	// The dead man's switch is the one recipe whose fixture is doing
	// nothing, deliberately: nobody POSTs, the window elapses, and the
	// silence is the match.
	"webhook-heartbeat": {
		setup:      freePortFor("127.0.0.1:38418"),
		wantNDJSON: true,
		wantMatch:  true,
	},
	"rate-alert": {
		setup:      burstyLog(6),
		wantNDJSON: true,
		wantMatch:  true,
	},
	// The supervision recipes drive a real wait from a second process: the
	// fence backgrounds the wait, finds it with `ps --json`, pokes it over
	// its control socket, and (for stop/resume) re-arms it from its record.
	"supervise-check": {
		setup:      healthyAfter(2, "http://127.0.0.1:38491/healthz"),
		wantNDJSON: true,
		wantMatch:  true,
	},
	"supervise-stop-resume": {
		wantNDJSON: true,
		wantMatch:  true,
	},
	// The injected event must be on the wire, marked, and must not satisfy
	// the wait: the recipe has to stop the run itself, so the whole fence
	// exits 75.
	"supervise-inject": {
		wantExit:   75,
		wantNDJSON: true,
		wantMatch:  true,
		wantStdout: `"synthetic":true`,
	},
	"kafka-tail": {
		setup:      fakeKafka,
		wantNDJSON: true,
		wantMatch:  true,
	},
	"temporal-workflow": {
		setup: fakeGH(
			`{"workflowExecutionInfo":{"execution":{"workflowId":"order-4821"},"status":"WORKFLOW_EXECUTION_STATUS_COMPLETED","type":{"name":"OrderWorkflow"}}}`,
			`temporal workflow describe --workflow-id order-4821 -o json`),
		wantNDJSON: true,
		wantMatch:  true,
	},
	"snowflake-mcp": {
		setup: scriptedMCP(mcpScript{
			serverName: "snowflake-mcp-server",
			tool:       "execute_query",
			result:     `{"rows":[{"NAME":"LOAD_ORDERS","STATE":"SUCCEEDED","COMPLETED_TIME":"2026-12-12T04:10:00Z"}]}`,
			env:        "SNOWFLAKE_PAT",
			replacing:  "uvx snowflake-mcp-server",
		}),
		wantNDJSON: true,
		wantMatch:  true,
	},
}

// freePortFor asks the kernel for a port nobody is using and substitutes it
// for the one the recipe documents. The documented address is a concrete
// 127.0.0.1:PORT rather than the source's own `:0` default because the fence
// has to POST to the listener it just started, and a fence cannot read the
// port back out of the log line it has not printed yet.
func freePortFor(documented string) func(*testing.T, string) map[string]string {
	return func(t *testing.T, _ string) map[string]string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve a port: %v", err)
		}
		addr := ln.Addr().String()
		// Closed again immediately: the recipe's own listener is the one
		// that must bind it. The window between here and there is a race
		// only something else binding this exact port could lose, which
		// is why the port is picked per recipe rather than shared.
		if err := ln.Close(); err != nil {
			t.Fatalf("release the reserved port: %v", err)
		}
		return map[string]string{documented: addr}
	}
}

// healthyAfter serves `{"status":"starting"}` until the nth call and
// `{"status":"healthy"}` from then on, substituted for the documented URL. It
// is what makes the poke --check recipe provable: with a ten-minute interval,
// only an immediate poll can see the recovery inside the test's budget.
func healthyAfter(n int, documented string) func(*testing.T, string) map[string]string {
	return func(t *testing.T, _ string) map[string]string {
		t.Helper()
		var mu sync.Mutex
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			ready := calls >= n
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if !ready {
				_, _ = w.Write([]byte(`{"status":"starting"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
		}))
		t.Cleanup(srv.Close)
		return map[string]string{documented: srv.URL + "/healthz"}
	}
}

// burstyLog creates the log file and appends n error lines once the wait is
// watching, which is what a rate alert is counting: lines arriving in a burst
// after the window opened.
func burstyLog(n int) func(*testing.T, string) map[string]string {
	return func(t *testing.T, dir string) map[string]string {
		t.Helper()
		path := filepath.Join(dir, "app.log")
		if err := os.WriteFile(path, []byte("boot ok\n"), 0o600); err != nil {
			t.Fatalf("write log: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(700 * time.Millisecond)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return
			}
			defer func() { _ = f.Close() }()
			for i := 1; i <= n; i++ {
				if _, err := fmt.Fprintf(f, "ERROR upstream timeout %d\n", i); err != nil {
					return
				}
				time.Sleep(150 * time.Millisecond)
			}
		}()
		t.Cleanup(func() { <-done })
		return map[string]string{"/var/log/app/app.log": path}
	}
}

// fakeKafka stands in for `kafka-console-consumer`: a script that prints the
// topic's messages one JSON document per line and exits. The recipe's own
// `>> file` redirect, the file, and the tail of it are all real — the fake
// replaces the broker, not the plumbing.
//
// It exits rather than lingering like a real consumer, because the fence
// backgrounds it and the test's own wait would otherwise sit out its lifetime.
func fakeKafka(t *testing.T, dir string) map[string]string {
	t.Helper()
	script := filepath.Join(dir, "fake-kafka.sh")
	body := `#!/bin/sh
sleep 1
echo '{"event":"deploy.started","service":"web","version":"1.4.2"}'
sleep 1
echo '{"event":"deploy.succeeded","service":"web","version":"1.4.2"}'
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // an executable fake is the point
		t.Fatalf("write fake consumer: %v", err)
	}
	return map[string]string{
		"kafka-console-consumer": script,
		"/tmp/deploys.ndjson":    filepath.Join(dir, "deploys.ndjson"),
	}
}

// mcpScript describes one scripted MCP server: which server the recipe thinks
// it is talking to, which tool it calls, what that tool returns, and the
// credential reference the recipe resolves on the way in.
type mcpScript struct {
	serverName string
	tool       string
	result     string
	env        string
	replacing  string
}

// scriptedMCP stands up the fake MCP server returning one fixed tool result,
// substituted for the documented server command. fakeMCP is the Linear-shaped
// special case of this; anything else that answers a single question — a
// Snowflake query tool, say — needs only the script.
func scriptedMCP(s mcpScript) func(*testing.T, string) map[string]string {
	return func(t *testing.T, dir string) map[string]string {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"server_name": s.serverName,
			"tools":       []string{s.tool},
			"results":     []map[string]string{{"text": s.result}},
		})
		if err != nil {
			t.Fatalf("encode mcp script: %v", err)
		}
		script := filepath.Join(dir, "mcp-"+s.serverName+".json")
		if err := os.WriteFile(script, raw, 0o600); err != nil {
			t.Fatalf("write mcp script: %v", err)
		}
		// The recipe resolves its credential reference before anything
		// starts, so the variable has to exist. The fake authenticates
		// nobody, so the value is never used.
		t.Setenv(s.env, "not-a-real-token")
		return map[string]string{
			s.replacing: filepath.Join(binDir, mcpFakeName) + " -script " + script,
		}
	}
}

// fakeGH stands in for the `gh` CLI: a script printing a fixed JSON document,
// substituted for the documented gh invocation.
func fakeGH(out, replacing string) func(*testing.T, string) map[string]string {
	return func(t *testing.T, dir string) map[string]string {
		script := filepath.Join(dir, "fake-gh.sh")
		body := "#!/bin/sh\ncat <<'JSON'\n" + out + "\nJSON\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatalf("write fake gh: %v", err)
		}
		return map[string]string{replacing: script}
	}
}

// fakeHealth answers 503 twice and then 200, which is what a deploy coming up
// looks like from the outside.
func fakeHealth(t *testing.T, _ string) map[string]string {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		n++
		ready := n >= 3
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"starting"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"healthy","version":"1.4.2"}`))
	}))
	t.Cleanup(srv.Close)
	return map[string]string{"https://app.example.com/healthz": srv.URL + "/healthz"}
}

// fakeLog creates the log file and appends an error line once the wait is
// watching, which is the case the recipe documents: lines appended after the
// wait starts.
func fakeLog(t *testing.T, dir string) map[string]string {
	path := filepath.Join(dir, "app.log")
	if err := os.WriteFile(path, []byte("boot ok\n"), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(700 * time.Millisecond)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		_, _ = f.WriteString("ERROR connection pool exhausted\n")
	}()
	t.Cleanup(func() { <-done })
	return map[string]string{"/var/log/app/app.log": path}
}

// fakeWS stands in for the job-stream websocket: it reads the subscribe frame
// the recipe sends and then pushes the job's progress, so the recipe's --send
// is exercised rather than merely accepted.
func fakeWS(t *testing.T, _ string) map[string]string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()

		ctx := r.Context()
		if _, sub, err := c.Read(ctx); err != nil {
			return
		} else if !strings.Contains(string(sub), `"jobs/4821"`) {
			t.Errorf("the recipe subscribed to %q, which is not the documented topic", sub)
			return
		}
		for _, msg := range []string{
			`{"type":"job.started","job":{"id":"4821"}}`,
			`{"type":"job.progress","job":{"id":"4821","percent":60}}`,
			`{"type":"job.finished","job":{"id":"4821","result":"passed"}}`,
		} {
			if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		<-ctx.Done()
	}))
	t.Cleanup(srv.Close)
	return map[string]string{
		"wss://api.example.com/v1/jobs/stream": "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/jobs/stream",
	}
}

// fakeSSE serves the three-phase deploy stream the recipes describe.
func fakeSSE(t *testing.T, _ string) map[string]string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		for _, data := range []string{
			`{"phase":"building"}`,
			`{"phase":"deploying"}`,
			`{"phase":"succeeded","url":"https://app.example.com"}`,
		} {
			if _, err := fmt.Fprintf(w, "event: deploy\ndata: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return map[string]string{"https://deploy.example.com/events": srv.URL + "/events"}
}

// fakeMCP stands up a real MCP server in a real process, scripted to return
// the approval the recipe waits for, and substitutes it for the documented
// `npx` invocation.
//
// The script is a file rather than an environment variable so that the
// rewritten --server-cmd is self-contained: the recipe's own command line
// carries everything the server needs, which is what lets the fence run
// verbatim.
func fakeMCP(t *testing.T, dir string) map[string]string {
	t.Helper()
	script := filepath.Join(dir, "mcp-script.json")
	body := `{
  "server_name": "linear-mcp-server",
  "tools": ["list_comments", "create_comment"],
  "results": [{"text": "{\"comments\":[{\"id\":\"c-301\",\"body\":\"ship it\",\"createdAt\":\"2026-12-12T05:02:40Z\",\"user\":{\"name\":\"alex\"}}]}"}]
}`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatalf("write mcp script: %v", err)
	}
	// The recipe refers to its credential by reference, and resolution
	// happens before anything starts, so the variable has to exist. Its
	// value is never used: the fake authenticates nobody.
	t.Setenv("LINEAR_API_KEY", "not-a-real-token")
	return map[string]string{
		"npx -y linear-mcp-server": filepath.Join(binDir, mcpFakeName) + " -script " + script,
	}
}

// growingMCP stands up the fake MCP server with a message array that grows
// between calls, which is the one behaviour the new-only recipes are about.
// counts says how many of the messages are visible on each successive call,
// the last entry repeating.
func growingMCP(counts []int) func(*testing.T, string) map[string]string {
	return func(t *testing.T, dir string) map[string]string {
		t.Helper()
		script := filepath.Join(dir, "mcp-grow.json")
		body := `{
  "server_name": "linear-mcp-server",
  "tools": ["list_comments"],
  "grow": {
    "field": "comments",
    "counts": [` + joinInts(counts) + `],
    "items": [
      {"id":"c-301","body":"disk full","createdAt":"2026-12-12T05:02:31Z","user":{"name":"alex"}},
      {"id":"c-302","body":"disk full","createdAt":"2026-12-12T05:02:32Z","user":{"name":"alex"}},
      {"id":"c-303","body":"disk full","createdAt":"2026-12-12T05:02:33Z","user":{"name":"alex"}}
    ]
  }
}`
		if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
			t.Fatalf("write mcp script: %v", err)
		}
		t.Setenv("LINEAR_API_KEY", "not-a-real-token")
		return map[string]string{
			"npx -y linear-mcp-server": filepath.Join(binDir, mcpFakeName) + " -script " + script,
		}
	}
}

func joinInts(ns []int) string {
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		out = append(out, strconv.Itoa(n))
	}
	return strings.Join(out, ",")
}

// --- the suite ------------------------------------------------------------

func TestCookbookRecipes(t *testing.T) {
	fences := parseFences(t, cookbookPath())

	files := map[string]fence{}
	var recipes []fence
	for _, f := range fences {
		switch {
		case f.name == "":
			continue
		case f.lang == "yaml":
			files[f.name] = f
		default:
			recipes = append(recipes, f)
		}
	}
	if len(recipes) < 12 {
		t.Fatalf("found only %d marked recipes in the cookbook; the parser is probably broken", len(recipes))
	}

	seen := map[string]bool{}
	for _, r := range recipes {
		if seen[r.name] {
			t.Errorf("duplicate recipe marker %q (line %d)", r.name, r.line)
		}
		seen[r.name] = true
	}

	for _, r := range recipes {
		t.Run(r.name, func(t *testing.T) {
			switch r.mode {
			case "syntax":
				runSyntax(t, r)
			case "run":
				runRecipe(t, r, files)
			default:
				t.Fatalf("recipe %q: unknown mode %q", r.name, r.mode)
			}
		})
	}

	// Every fixture must correspond to a recipe, so a deleted recipe does
	// not leave dead scaffolding behind.
	for name := range fixtures {
		if !seen[name] {
			t.Errorf("fixture %q has no recipe in the cookbook", name)
		}
	}
	for name := range files {
		if !strings.HasSuffix(name, "-config") {
			t.Errorf("yaml fixture fence %q: name it <thing>-config", name)
		}
	}
}

// runRecipe executes one fence verbatim, modulo the fixture's target rewrites,
// and checks what it produced.
func runRecipe(t *testing.T, r fence, files map[string]fence) {
	t.Helper()
	// A `run` recipe is a POSIX shell command line, and the fakes it runs
	// against are `#!/bin/sh` scripts. Windows has neither: cmd.exe cannot
	// execute an extensionless shell script, so the recipe would wait for
	// a match that can never arrive. The fences themselves are still
	// checked there by the `syntax` mode, which needs no shell.
	if runtime.GOOS == "windows" {
		t.Skip("cookbook recipes are POSIX shell; their fakes are sh scripts")
	}
	fx, ok := fixtures[r.name]
	if !ok {
		t.Fatalf("recipe %q is marked %q but has no fixture; add one to docs/cookbook_test.go "+
			"or mark the recipe `syntax`", r.name, r.mode)
	}

	dir := t.TempDir()
	for _, name := range fx.files {
		f, ok := files[name]
		if !ok {
			t.Fatalf("recipe %q wants fixture file %q, which no yaml fence declares", r.name, name)
		}
		writeFixtureFile(t, dir, f)
	}

	script := r.body
	if fx.setup != nil {
		for from, to := range fx.setup(t, dir) {
			if !strings.Contains(script, from) {
				t.Fatalf("recipe %q does not contain the fixture's target %q; "+
					"the documented command changed", r.name, from)
			}
			script = strings.ReplaceAll(script, from, to)
		}
	}

	res := shell(t, dir, script)
	// Logged so that `go test -v ./docs/...` shows what each recipe really
	// printed, which is how the documented output is kept current.
	t.Logf("exit %d\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	if res.code != fx.wantExit {
		t.Errorf("exit code %d, want %d\nstdout:\n%s\nstderr:\n%s",
			res.code, fx.wantExit, res.stdout, res.stderr)
	}
	if fx.wantStdout != "" && !strings.Contains(res.stdout, fx.wantStdout) {
		t.Errorf("stdout does not contain %q:\n%s", fx.wantStdout, res.stdout)
	}
	if fx.wantStderr != "" && !strings.Contains(res.stderr, fx.wantStderr) {
		t.Errorf("stderr does not contain %q:\n%s", fx.wantStderr, res.stderr)
	}
	if fx.wantNDJSON {
		events := parseNDJSON(t, res.stdout)
		if fx.wantMatch && !hasKind(events, "match") {
			t.Errorf("no match event on stdout:\n%s", res.stdout)
		}
		if !hasKind(events, "done") {
			t.Errorf("no done event on stdout:\n%s", res.stdout)
		}
	}
}

// writeFixtureFile writes a YAML fence to the file its first line names.
func writeFixtureFile(t *testing.T, dir string, f fence) {
	t.Helper()
	first, _, _ := strings.Cut(f.body, "\n")
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "#"))
	if name == "" || !strings.HasSuffix(name, ".yaml") || strings.ContainsAny(name, `/\ `) {
		t.Fatalf("yaml fence %q must open with a `# <name>.yaml` comment, got %q", f.name, first)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(f.body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// runSyntax checks a recipe that cannot run here — it wants a real credential,
// a real repository or the public internet. Appending --help makes cobra parse
// the whole invocation and then print help, so an invented flag or subcommand
// is still caught.
func runSyntax(t *testing.T, r fence) {
	t.Helper()
	cmdText := monitaurInvocation(r.body)
	if cmdText == "" {
		t.Fatalf("recipe %q: no monitaur invocation found in the fence", r.name)
	}
	res := shell(t, t.TempDir(), cmdText+" --help")
	if res.code != 0 {
		t.Errorf("`%s --help` exited %d, want 0\nstdout:\n%s\nstderr:\n%s",
			cmdText, res.code, res.stdout, res.stderr)
	}
	for _, bad := range []string{"unknown flag", "unknown command", "unknown shorthand"} {
		if strings.Contains(res.stderr, bad) || strings.Contains(res.stdout, bad) {
			t.Errorf("`%s --help` reported %q:\n%s%s", cmdText, bad, res.stdout, res.stderr)
		}
	}
}

// monitaurInvocation reduces a fence to the single monitaur command line it
// contains, joining backslash continuations and stopping at the first shell
// operator that is not inside quotes. A jq expression is full of pipes, so the
// scan has to understand quoting to avoid cutting one in half.
func monitaurInvocation(body string) string {
	joined := strings.ReplaceAll(body, "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		line = strings.TrimSpace(line)
		i := strings.Index(line, "monitaur ")
		if i < 0 {
			continue
		}
		line = line[i:]
		var quote rune
		for j, r := range line {
			switch {
			case quote != 0:
				if r == quote {
					quote = 0
				}
			case r == '\'' || r == '"':
				quote = r
			case strings.ContainsRune("|&;><", r):
				return strings.TrimSpace(line[:j])
			}
		}
		return strings.TrimSpace(line)
	}
	return ""
}

// unquoted blanks out every single- or double-quoted run in s, so that flags
// belonging to a command quoted *inside* a monitaur invocation — the `gh`
// line in `--cmd '...'`, a jq expression — are not mistaken for monitaur's
// own.
func unquoted(s string) string {
	var b strings.Builder
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
			b.WriteRune(' ')
		case r == '\'' || r == '"':
			quote = r
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// --- running things -------------------------------------------------------

type result struct {
	stdout string
	stderr string
	code   int
}

// shell runs a fence the way a reader would: through sh, in its own directory,
// with this build's monitaur first on PATH and a private state directory.
func shell(t *testing.T, dir, script string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), recipeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = dir
	// A recipe backgrounds nothing, but `sh` is not the only process in
	// the tree: monitaur is a grandchild holding the same stdout pipe.
	// Killing `sh` on ctx expiry therefore does not close the pipe, and
	// without WaitDelay the Wait below blocks on the copying goroutines
	// forever instead of reporting the timeout.
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_STATE_HOME="+filepath.Join(dir, "state"),
	)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb

	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	switch {
	case err == nil:
	case ctx.Err() != nil, errors.Is(err, exec.ErrWaitDelay):
		t.Fatalf("recipe did not finish within %s; it never matched\nstdout:\n%s\nstderr:\n%s",
			recipeTimeout, res.stdout, res.stderr)
	default:
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run recipe: %v", err)
		}
		res.code = ee.ExitCode()
	}
	return res
}

// parseNDJSON requires every stdout line to be one monitaur event, which is
// the promise the documentation makes about stdout.
func parseNDJSON(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("stdout line is not JSON: %v\n%s", err, line)
		}
		if _, ok := ev["event"].(string); !ok {
			t.Fatalf("stdout line has no event discriminator:\n%s", line)
		}
		if _, ok := ev["ts"].(string); !ok {
			t.Fatalf("stdout line has no ts:\n%s", line)
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stdout: %v", err)
	}
	return out
}

func hasKind(events []map[string]any, kind string) bool {
	for _, ev := range events {
		if ev["event"] == kind {
			return true
		}
	}
	return false
}

// --- every documented flag exists -----------------------------------------

var flagRE = regexp.MustCompile(`--[a-z][a-z0-9-]*`)

// TestDocumentedFlagsExist greps every monitaur command line out of the
// documentation and checks each long flag against the binary's own help, so a
// renamed or removed flag cannot survive in prose.
func TestDocumentedFlagsExist(t *testing.T) {
	known := knownFlags(t)

	docs := []string{"../README.md", "cookbook.md", "schema.md", "security.md"}
	for _, path := range docs {
		for _, f := range parseFences(t, path) {
			joined := strings.ReplaceAll(f.body, "\\\n", " ")
			for _, line := range strings.Split(joined, "\n") {
				cmdText := monitaurInvocation(line)
				if cmdText == "" {
					continue
				}
				for _, flag := range flagRE.FindAllString(unquoted(cmdText), -1) {
					if !known[flag] {
						t.Errorf("%s: %q is not a flag this build has\n  in: %s",
							path, flag, cmdText)
					}
				}
			}
		}
	}
}

// knownFlags walks the command tree and collects every long flag its help
// output mentions.
func knownFlags(t *testing.T) map[string]bool {
	t.Helper()
	commands := [][]string{
		{},
		{"version"}, {"sources"}, {"check"}, {"serve"},
		{"hook"}, {"hook", "stop"}, {"hook", "pretooluse"},
		{"hook", "register"}, {"hook", "ack"}, {"hook", "list"},
		{"wait"}, {"watch"}, {"match"},
		{"poke"}, {"ps"}, {"resume"},
		{"skill"}, {"skill", "install"},
	}
	for _, src := range sourceNames(t) {
		commands = append(commands, []string{"wait", src}, []string{"watch", src})
	}

	known := map[string]bool{"--help": true}
	for _, args := range commands {
		res := shell(t, t.TempDir(), "monitaur "+strings.Join(args, " ")+" --help")
		text := res.stdout + res.stderr
		if !strings.Contains(text, "Usage:") {
			t.Fatalf("`monitaur %s --help` printed no usage:\n%s", strings.Join(args, " "), text)
		}
		for _, flag := range flagRE.FindAllString(text, -1) {
			known[flag] = true
		}
	}
	return known
}

// sourceNames reads the compiled-in source list out of `monitaur sources`,
// which is generated from the registry rather than written down.
func sourceNames(t *testing.T) []string {
	t.Helper()
	res := shell(t, t.TempDir(), "monitaur sources")
	if res.code != 0 {
		t.Fatalf("monitaur sources exited %d: %s", res.code, res.stderr)
	}
	var doc struct {
		Sources []struct {
			Name string `json:"name"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &doc); err != nil {
		t.Fatalf("parse sources: %v\n%s", err, res.stdout)
	}
	if len(doc.Sources) == 0 {
		t.Fatal("monitaur sources listed nothing")
	}
	out := make([]string, 0, len(doc.Sources))
	for _, s := range doc.Sources {
		out = append(out, s.Name)
	}
	return out
}

// TestSourceTableMatchesBinary keeps the README's source table honest about
// which sources this build actually has.
func TestSourceTableMatchesBinary(t *testing.T) {
	raw, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	readme := string(raw)
	for _, name := range sourceNames(t) {
		if !strings.Contains(readme, "| `"+name+"` |") {
			t.Errorf("README's source table has no row for the compiled-in source %q", name)
		}
	}
}
