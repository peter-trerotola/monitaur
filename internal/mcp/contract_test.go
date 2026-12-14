package mcp_test

// The MCP surface is a contract about a process, not a function: an agent
// spawns `montitaur serve` and talks newline-delimited JSON-RPC to its stdin
// and stdout. These tests drive the real binary that way, so the wiring the
// in-process tests stub out — the command, the config path, the engine, the
// encoder — is exercised end to end.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "montitaur-mcp-bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}
	binPath = filepath.Join(dir, "montitaur")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	build := exec.Command("go", "build", "-o", binPath, "github.com/peter-trerotola/montitaur/cmd/montitaur")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// server is a running `montitaur serve` process with its streams attached.
type server struct {
	t    *testing.T
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Reader
	id   int
	done chan error
}

func start(t *testing.T) *server {
	t.Helper()
	cmd := exec.Command(binPath, "serve")
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+t.TempDir())
	cmd.Stderr = os.Stderr

	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}

	s := &server{t: t, cmd: cmd, in: in, out: bufio.NewReader(out), done: make(chan error, 1)}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return s
}

// call sends one request and returns its decoded reply.
func (s *server) call(method string, params any) map[string]json.RawMessage {
	s.t.Helper()
	s.id++
	msg := map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	line, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal %s: %v", method, err)
	}
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		s.t.Fatalf("write %s: %v", method, err)
	}
	return s.read()
}

func (s *server) notify(method string) {
	s.t.Helper()
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		s.t.Fatalf("write %s: %v", method, err)
	}
}

func (s *server) read() map[string]json.RawMessage {
	s.t.Helper()
	line, err := s.out.ReadBytes('\n')
	if err != nil {
		s.t.Fatalf("read reply: %v (got %q)", err, line)
	}
	var reply map[string]json.RawMessage
	if err := json.Unmarshal(line, &reply); err != nil {
		s.t.Fatalf("decode reply %q: %v", line, err)
	}
	if rerr, bad := reply["error"]; bad {
		s.t.Fatalf("server replied with an error: %s", rerr)
	}
	return reply
}

// callTool returns the structuredContent of a tools/call reply.
func (s *server) callTool(name string, args any) map[string]json.RawMessage {
	s.t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	reply := s.call("tools/call", params)
	var res struct {
		StructuredContent map[string]json.RawMessage `json:"structuredContent"`
		IsError           bool                       `json:"isError"`
	}
	if err := json.Unmarshal(reply["result"], &res); err != nil {
		s.t.Fatalf("decode tool result %s: %v", reply["result"], err)
	}
	if res.IsError {
		s.t.Fatalf("tool %s failed: %s", name, reply["result"])
	}
	return res.StructuredContent
}

// TestRealBinarySatisfiesAWait is the whole contract in one script: hand
// shake, list the tools, start a wait on a file, write the line it is waiting
// for, and read the match back out of watch_result.
func TestRealBinarySatisfiesAWait(t *testing.T) {
	s := start(t)

	reply := s.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "contract", "version": "0"},
	})
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(reply["result"], &init); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if init.ProtocolVersion != "2025-06-18" || init.ServerInfo.Name != "montitaur" {
		t.Errorf("initialize result = %s", reply["result"])
	}
	s.notify("notifications/initialized")

	reply = s.call("tools/list", nil)
	var tools struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	if err := json.Unmarshal(reply["result"], &tools); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(tools.Tools) != 4 {
		t.Errorf("tools/list returned %d tools, want 4: %s", len(tools.Tools), reply["result"])
	}

	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create log: %v", err)
	}

	out := s.callTool("watch_start", map[string]any{
		"config": map[string]any{
			"source": "file",
			"path":   path,
			"regex":  `deploy (?P<env>\w+) ok`,
		},
		"timeout": "10s",
	})
	var watchID string
	if err := json.Unmarshal(out["watch_id"], &watchID); err != nil {
		t.Fatalf("decode watch_id: %v", err)
	}

	// The source arms its watch asynchronously, so keep writing until the
	// wait is satisfied rather than sleeping a guessed interval.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("deploy staging ok\n")
				_ = f.Close()
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	out = s.callTool("watch_result", map[string]any{"watch_id": watchID, "wait": true})
	var got struct {
		Status   string `json:"status"`
		ExitCode int    `json:"exit_code"`
		Reason   string `json:"reason"`
		Events   []struct {
			Event     string            `json:"event"`
			Source    string            `json:"source"`
			Condition string            `json:"condition"`
			Extracted map[string]string `json:"extracted"`
		} `json:"events"`
	}
	raw, _ := json.Marshal(out)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode watch_result: %v", err)
	}
	if got.Status != "done" || got.ExitCode != 0 || got.Reason != "matched" {
		t.Fatalf("watch_result = %s", raw)
	}
	if len(got.Events) == 0 {
		t.Fatal("a satisfied wait must report its match event")
	}
	ev := got.Events[0]
	if ev.Event != "match" || ev.Source != "file" || ev.Condition != "default" {
		t.Errorf("event = %+v", ev)
	}
	if ev.Extracted["env"] != "staging" {
		t.Errorf("extracted = %v, want env=staging", ev.Extracted)
	}

	// watch_list sees the finished wait.
	out = s.callTool("watch_list", nil)
	if string(out["watches"]) == "[]" {
		t.Error("watch_list must report the wait")
	}
}

// TestRealBinaryExitsZeroOnDisconnect pins the lifecycle: closing stdin ends
// the session, and a wait still running does not keep the process alive.
func TestRealBinaryExitsZeroOnDisconnect(t *testing.T) {
	s := start(t)
	s.call("initialize", map[string]any{"protocolVersion": "2025-06-18"})

	path := filepath.Join(t.TempDir(), "quiet.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create log: %v", err)
	}
	s.callTool("watch_start", map[string]any{
		"config": map[string]any{"source": "file", "path": path, "regex": "never happens"},
	})

	// An unknown method is answered, not fatal, so the session is still
	// usable when stdin closes.
	s.id++
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": "resources/list"})
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err := s.out.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var reply struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if reply.Error == nil || reply.Error.Code != -32601 {
		t.Errorf("unknown method reply = %s, want error -32601", raw)
	}

	if err := s.in.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- s.cmd.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("serve exited with %v, want 0 on client disconnect", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not exit after its client disconnected")
	}
}
