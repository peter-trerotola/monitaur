package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/config"
	"github.com/peter-trerotola/montitaur/internal/engine"
	"github.com/peter-trerotola/montitaur/internal/event"
	"github.com/peter-trerotola/montitaur/internal/match"
	"github.com/peter-trerotola/montitaur/internal/source/filesrc"
)

// --- a client that speaks the protocol -------------------------------------

// reply is a response as the client sees it: the result left as raw JSON so a
// test can decode only the shape it cares about.
type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// session is an in-process client connected to a server over two pipes, which
// is the same arrangement a real client gets over stdio.
type session struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Reader
	errc chan error
	id   int
}

func newSession(t *testing.T, run RunFunc) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	srv := New(run, "test")
	errc := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		// Closing the read side unblocks a client still reading.
		_ = outW.Close()
		errc <- err
	}()

	s := &session{t: t, in: inW, out: bufio.NewReader(outR), errc: errc}
	t.Cleanup(func() {
		s.closeStdin()
		s.waitForExit()
	})
	return s
}

func (s *session) closeStdin() { _ = s.in.Close() }

// waitForExit asserts the server returned, which is what a client disconnect
// must cause.
func (s *session) waitForExit() {
	s.t.Helper()
	select {
	case err := <-s.errc:
		if err != nil {
			s.t.Errorf("Serve returned %v, want nil after stdin EOF", err)
		}
	case <-time.After(2 * time.Second):
		s.t.Error("Serve did not return after stdin EOF")
	}
}

func (s *session) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatalf("write request: %v", err)
	}
}

func (s *session) request(method string, params any) json.RawMessage {
	s.t.Helper()
	s.id++
	msg := map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal request: %v", err)
	}
	s.send(string(raw))
	return json.RawMessage(raw)
}

func (s *session) read() reply {
	s.t.Helper()
	line, err := s.out.ReadBytes('\n')
	if err != nil {
		s.t.Fatalf("read response: %v (line %q)", err, line)
	}
	var r reply
	if err := json.Unmarshal(line, &r); err != nil {
		s.t.Fatalf("decode response %q: %v", line, err)
	}
	if r.JSONRPC != "2.0" {
		s.t.Errorf("response jsonrpc = %q, want \"2.0\"", r.JSONRPC)
	}
	return r
}

// call sends a request and reads its reply.
func (s *session) call(method string, params any) reply {
	s.t.Helper()
	s.request(method, params)
	return s.read()
}

// notify sends a notification, which must never be answered.
func (s *session) notify(method string, params any) {
	s.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, _ := json.Marshal(msg)
	s.send(string(raw))
}

func (s *session) handshake() {
	s.t.Helper()
	r := s.call("initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "0"},
	})
	if r.Error != nil {
		s.t.Fatalf("initialize failed: %+v", r.Error)
	}
	s.notify("notifications/initialized", nil)
}

// structured decodes a tools/call reply's structuredContent.
func (s *session) structured(r reply) (map[string]json.RawMessage, bool) {
	s.t.Helper()
	if r.Error != nil {
		s.t.Fatalf("tools/call failed at the protocol level: %+v", r.Error)
	}
	var res struct {
		Content           []contentBlock             `json:"content"`
		StructuredContent map[string]json.RawMessage `json:"structuredContent"`
		IsError           bool                       `json:"isError"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		s.t.Fatalf("decode tool result %s: %v", r.Result, err)
	}
	if len(res.Content) == 0 {
		s.t.Error("a tool result must carry at least one content block")
	}
	return res.StructuredContent, res.IsError
}

func (s *session) callTool(name string, args any) (map[string]json.RawMessage, bool) {
	s.t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	return s.structured(s.call("tools/call", params))
}

func str(t *testing.T, m map[string]json.RawMessage, key string) string {
	t.Helper()
	var v string
	if err := json.Unmarshal(m[key], &v); err != nil {
		t.Fatalf("field %q is not a string (%s): %v", key, m[key], err)
	}
	return v
}

func num(t *testing.T, m map[string]json.RawMessage, key string) int {
	t.Helper()
	var v int
	if err := json.Unmarshal(m[key], &v); err != nil {
		t.Fatalf("field %q is not a number (%s): %v", key, m[key], err)
	}
	return v
}

// --- a runner that runs real file waits ------------------------------------

// fileRunner assembles a run the way the command layer does, but for the one
// source a test can drive deterministically. It keeps `wait` semantics: the
// first match satisfies the run.
func fileRunner() RunFunc {
	return func(ctx context.Context, f *config.File, enc *event.Encoder) (engine.Result, error) {
		names := make([]string, 0, len(f.Conditions))
		for name := range f.Conditions {
			names = append(names, name)
		}
		sort.Strings(names)

		conds := make([]engine.Condition, 0, len(names))
		for _, name := range names {
			c := f.Conditions[name]
			src, err := filesrc.New(filesrc.Config{Path: c.Path, Mode: filesrc.ModeLines})
			if err != nil {
				return engine.Result{ExitCode: engine.ExitUsage, Reason: err.Error()}, err
			}
			var matchers []match.Matcher
			if c.Regex != "" {
				m, err := match.CompileAll([]match.Spec{{Kind: match.KindRegex, Pattern: c.Regex}})
				if err != nil {
					return engine.Result{ExitCode: engine.ExitUsage, Reason: err.Error()}, err
				}
				matchers = m
			}
			conds = append(conds, engine.Condition{Name: name, Source: src, Matchers: matchers})
		}

		return engine.Run(ctx, engine.Options{
			Conditions:     conds,
			Timeout:        f.Defaults.Timeout.Duration(),
			Count:          1,
			Encoder:        enc,
			IncludePayload: true,
		})
	}
}

// blockingRunner never finishes on its own, so a test can observe a running
// watch and cancel it.
func blockingRunner() RunFunc {
	return func(ctx context.Context, _ *config.File, _ *event.Encoder) (engine.Result, error) {
		<-ctx.Done()
		return engine.Result{ExitCode: engine.ExitMatched, Reason: "canceled"}, nil
	}
}

// fileCondition is the inline condition object an agent would pass.
func fileCondition(path, regex string) map[string]any {
	return map[string]any{"source": "file", "path": path, "regex": regex}
}

// tempLog creates an empty file for a wait to watch.
func tempLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create log: %v", err)
	}
	return path
}

// appendUntil keeps appending line to path until stop is closed. The file
// source starts watching asynchronously, so one append could land before the
// watch is armed; repeating removes the race without a sleep.
func appendUntil(t *testing.T, path, line string, stop <-chan struct{}) {
	t.Helper()
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = f.WriteString(line)
				_ = f.Close()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

// --- lifecycle -------------------------------------------------------------

func TestInitializeHandshake(t *testing.T) {
	s := newSession(t, blockingRunner())
	r := s.call("initialize", map[string]any{"protocolVersion": ProtocolVersion})
	if r.Error != nil {
		t.Fatalf("initialize: %+v", r.Error)
	}
	var got initializeResult
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if got.ProtocolVersion != "2025-06-18" {
		t.Errorf("protocolVersion = %q, want 2025-06-18", got.ProtocolVersion)
	}
	if got.ServerInfo.Name != ServerName || got.ServerInfo.Version != "test" {
		t.Errorf("serverInfo = %+v", got.ServerInfo)
	}
	if _, ok := got.Capabilities["tools"]; !ok {
		t.Errorf("capabilities = %v, want a tools capability", got.Capabilities)
	}

	// The initialized notification is accepted and unanswered; a ping
	// afterwards proves the session is still in step.
	s.notify("notifications/initialized", nil)
	if r := s.call("ping", nil); r.Error != nil {
		t.Errorf("ping: %+v", r.Error)
	}
}

func TestUnknownNotificationIsIgnored(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()
	s.notify("notifications/somethingNew", map[string]any{"x": 1})
	s.notify("$/cancelRequest", nil)
	// Neither produced a reply, so the next reply read is the ping's.
	r := s.call("ping", nil)
	if r.Error != nil {
		t.Fatalf("ping after unknown notifications: %+v", r.Error)
	}
	// initialize was id 1 and the notifications carry none, so the ping is
	// id 2: any other id would mean something answered that must not.
	if string(r.ID) != "2" {
		t.Errorf("reply id = %s, want the ping's id 2", r.ID)
	}
}

func TestUnknownMethodIsMethodNotFound(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()
	r := s.call("resources/list", nil)
	if r.Error == nil {
		t.Fatal("an unknown method must be an error")
	}
	if r.Error.Code != codeMethodNotFound {
		t.Errorf("error code = %d, want %d", r.Error.Code, codeMethodNotFound)
	}
}

func TestMalformedMessagesDoNotKillTheSession(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()

	s.send("this is not JSON at all")
	r := s.read()
	if r.Error == nil || r.Error.Code != codeParse {
		t.Errorf("want a parse error, got %+v", r.Error)
	}
	if string(r.ID) != "null" {
		t.Errorf("a parse error must answer with a null id, got %s", r.ID)
	}

	s.send(`{"jsonrpc":"2.0","id":99}`)
	r = s.read()
	if r.Error == nil || r.Error.Code != codeInvalidRequest {
		t.Errorf("want an invalid-request error, got %+v", r.Error)
	}

	s.send("")
	s.send("   ")
	if r := s.call("ping", nil); r.Error != nil {
		t.Errorf("the session must survive malformed input, got %+v", r.Error)
	}
}

// --- tools/list ------------------------------------------------------------

func TestToolsListSchemas(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()

	r := s.call("tools/list", nil)
	if r.Error != nil {
		t.Fatalf("tools/list: %+v", r.Error)
	}
	var got struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                     `json:"type"`
				Properties           map[string]json.RawMessage `json:"properties"`
				Required             []string                   `json:"required"`
				AdditionalProperties bool                       `json:"additionalProperties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}

	// The snapshot: tool name -> sorted property names -> required names.
	want := map[string]struct {
		props    []string
		required []string
	}{
		ToolWatchStart:  {props: []string{"config", "timeout"}, required: []string{"config"}},
		ToolWatchResult: {props: []string{"wait", "watch_id"}, required: []string{"watch_id"}},
		ToolWatchCancel: {props: []string{"watch_id"}, required: []string{"watch_id"}},
		ToolWatchList:   {props: []string{}, required: []string{}},
	}
	if len(got.Tools) != len(want) {
		t.Fatalf("tools/list returned %d tools, want %d", len(got.Tools), len(want))
	}
	for _, tl := range got.Tools {
		exp, ok := want[tl.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tl.Name)
			continue
		}
		if tl.Description == "" {
			t.Errorf("tool %q has no description", tl.Name)
		}
		if tl.InputSchema.Type != "object" {
			t.Errorf("tool %q schema type = %q, want object", tl.Name, tl.InputSchema.Type)
		}
		if tl.InputSchema.AdditionalProperties {
			t.Errorf("tool %q must refuse unknown properties", tl.Name)
		}
		props := make([]string, 0, len(tl.InputSchema.Properties))
		for p := range tl.InputSchema.Properties {
			props = append(props, p)
		}
		sort.Strings(props)
		if strings.Join(props, ",") != strings.Join(exp.props, ",") {
			t.Errorf("tool %q properties = %v, want %v", tl.Name, props, exp.props)
		}
		req := append([]string{}, tl.InputSchema.Required...)
		sort.Strings(req)
		if strings.Join(req, ",") != strings.Join(exp.required, ",") {
			t.Errorf("tool %q required = %v, want %v", tl.Name, req, exp.required)
		}
		delete(want, tl.Name)
	}
	for name := range want {
		t.Errorf("tool %q is missing from tools/list", name)
	}
}

// --- the tools -------------------------------------------------------------

func TestWatchStartReportsTheMatch(t *testing.T) {
	path := tempLog(t)
	s := newSession(t, fileRunner())
	s.handshake()

	out, isErr := s.callTool(ToolWatchStart, map[string]any{
		"config":  fileCondition(path, `ERROR code=(?P<code>\d+)`),
		"timeout": "4s",
	})
	if isErr {
		t.Fatalf("watch_start failed: %v", out)
	}
	id := str(t, out, "watch_id")
	if id == "" {
		t.Fatal("watch_start must return a watch id")
	}

	stop := make(chan struct{})
	appendUntil(t, path, "ERROR code=42 boom\n", stop)
	defer close(stop)

	out, isErr = s.callTool(ToolWatchResult, map[string]any{"watch_id": id, "wait": true})
	if isErr {
		t.Fatalf("watch_result failed: %v", out)
	}
	if got := str(t, out, "status"); got != statusDone {
		t.Fatalf("status = %q, want done (result %v)", got, out)
	}
	if got := num(t, out, "exit_code"); got != engine.ExitMatched {
		t.Errorf("exit_code = %d, want %d (reason %q)", got, engine.ExitMatched, str(t, out, "reason"))
	}
	if got := str(t, out, "reason"); got != "matched" {
		t.Errorf("reason = %q, want matched", got)
	}

	var events []event.Event
	if err := json.Unmarshal(out["events"], &events); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("a satisfied wait must report the match event")
	}
	ev := events[0]
	if ev.Event != event.KindMatch {
		t.Errorf("event kind = %q, want match", ev.Event)
	}
	if ev.Condition != "default" {
		t.Errorf("condition = %q, want default (an inline condition is named default)", ev.Condition)
	}
	if ev.Source != "file" {
		t.Errorf("source = %q, want file", ev.Source)
	}
	if ev.Extracted["code"] != "42" {
		t.Errorf("extracted = %v, want code=42", ev.Extracted)
	}
}

func TestWatchResultRunningThenCancel(t *testing.T) {
	path := tempLog(t)
	s := newSession(t, blockingRunner())
	s.handshake()

	out, _ := s.callTool(ToolWatchStart, map[string]any{"config": fileCondition(path, "never")})
	id := str(t, out, "watch_id")

	out, isErr := s.callTool(ToolWatchResult, map[string]any{"watch_id": id})
	if isErr {
		t.Fatalf("watch_result failed: %v", out)
	}
	if got := str(t, out, "status"); got != statusRunning {
		t.Errorf("status = %q, want running", got)
	}
	if got := num(t, out, "events_so_far"); got != 0 {
		t.Errorf("events_so_far = %d, want 0", got)
	}
	if _, reported := out["events"]; reported {
		t.Error("a running watch reports a count, not an event list")
	}

	out, isErr = s.callTool(ToolWatchCancel, map[string]any{"watch_id": id})
	if isErr {
		t.Fatalf("watch_cancel failed: %v", out)
	}
	if got := str(t, out, "status"); got != statusDone {
		t.Errorf("status after cancel = %q, want done", got)
	}
	if got := str(t, out, "reason"); got != "canceled" {
		t.Errorf("reason after cancel = %q, want canceled", got)
	}

	// A second result call agrees with the cancellation.
	out, _ = s.callTool(ToolWatchResult, map[string]any{"watch_id": id})
	if got := str(t, out, "status"); got != statusDone {
		t.Errorf("status = %q, want done", got)
	}
}

func TestWatchList(t *testing.T) {
	path := tempLog(t)
	s := newSession(t, blockingRunner())
	s.handshake()

	out, _ := s.callTool(ToolWatchList, nil)
	var empty []map[string]json.RawMessage
	if err := json.Unmarshal(out["watches"], &empty); err != nil {
		t.Fatalf("decode watches: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("a fresh session has %d watches, want 0", len(empty))
	}

	first, _ := s.callTool(ToolWatchStart, map[string]any{"config": fileCondition(path, "a")})
	second, _ := s.callTool(ToolWatchStart, map[string]any{"config": fileCondition(path, "b")})
	s.callTool(ToolWatchCancel, map[string]any{"watch_id": str(t, second, "watch_id")})

	out, _ = s.callTool(ToolWatchList, nil)
	var listed []map[string]json.RawMessage
	if err := json.Unmarshal(out["watches"], &listed); err != nil {
		t.Fatalf("decode watches: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("watch_list returned %d watches, want 2", len(listed))
	}
	if got := str(t, listed[0], "watch_id"); got != str(t, first, "watch_id") {
		t.Errorf("watches are not in start order: first is %q", got)
	}
	if got := str(t, listed[0], "status"); got != statusRunning {
		t.Errorf("first watch status = %q, want running", got)
	}
	if got := str(t, listed[1], "status"); got != statusDone {
		t.Errorf("cancelled watch status = %q, want done", got)
	}
}

func TestToolErrorsAreReportedInTheResult(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()

	out, isErr := s.callTool(ToolWatchResult, map[string]any{"watch_id": "w404"})
	if !isErr {
		t.Errorf("an unknown watch id must be a tool error, got %v", out)
	}

	if _, isErr := s.callTool(ToolWatchStart, map[string]any{"config": map[string]any{"source": "file"}}); !isErr {
		t.Error("a condition with no path must be rejected")
	}
	if _, isErr := s.callTool(ToolWatchStart, map[string]any{
		"config":  fileCondition("/tmp/x", "y"),
		"timeout": "whenever",
	}); !isErr {
		t.Error("an unparseable timeout must be rejected")
	}
}

func TestProtocolErrorsForBadCalls(t *testing.T) {
	s := newSession(t, blockingRunner())
	s.handshake()

	r := s.call("tools/call", map[string]any{"name": "teleport"})
	if r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Errorf("unknown tool: want %d, got %+v", codeInvalidParams, r.Error)
	}

	r = s.call("tools/call", map[string]any{})
	if r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Errorf("missing tool name: want %d, got %+v", codeInvalidParams, r.Error)
	}

	r = s.call("tools/call", map[string]any{
		"name":      ToolWatchResult,
		"arguments": map[string]any{"watch_id": "w1", "nonsense": true},
	})
	if r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Errorf("unknown argument: want %d, got %+v", codeInvalidParams, r.Error)
	}
}

func TestWatchTimeoutIsReported(t *testing.T) {
	path := tempLog(t)
	s := newSession(t, fileRunner())
	s.handshake()

	out, isErr := s.callTool(ToolWatchStart, map[string]any{
		"config":  fileCondition(path, "nothing will write this"),
		"timeout": "120ms",
	})
	if isErr {
		t.Fatalf("watch_start failed: %v", out)
	}
	out, _ = s.callTool(ToolWatchResult, map[string]any{
		"watch_id": str(t, out, "watch_id"),
		"wait":     true,
	})
	if got := str(t, out, "status"); got != statusDone {
		t.Fatalf("status = %q, want done", got)
	}
	if got := num(t, out, "exit_code"); got != engine.ExitTimeout {
		t.Errorf("exit_code = %d, want %d", got, engine.ExitTimeout)
	}
	if got := str(t, out, "reason"); got != "timeout" {
		t.Errorf("reason = %q, want timeout", got)
	}
}

// --- disconnect ------------------------------------------------------------

func TestStdinEOFCancelsWatchesAndLeaksNoGoroutines(t *testing.T) {
	path := tempLog(t)
	before := runtime.NumGoroutine()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	// A reader that drains everything, so closing stdin cannot deadlock
	// against an unread response.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, outR)
	}()

	ran := make(chan struct{})
	ended := make(chan struct{})
	srv := New(func(ctx context.Context, _ *config.File, _ *event.Encoder) (engine.Result, error) {
		close(ran)
		<-ctx.Done()
		close(ended)
		return engine.Result{ExitCode: engine.ExitMatched, Reason: "canceled"}, nil
	}, "test")

	errc := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
		errc <- err
	}()

	req, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      ToolWatchStart,
			"arguments": map[string]any{"config": fileCondition(path, "x")},
		},
	})
	if _, err := inW.Write(append(req, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("the run never started")
	}

	_ = inW.Close()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve returned %v, want nil on client disconnect", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on client disconnect")
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the run was not cancelled by the disconnect")
	}
	<-drained

	// Goroutines unwind after Serve returns, so settle before counting.
	for i := 0; i < 50; i++ {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("goroutines = %d, started from %d: the session leaked", runtime.NumGoroutine(), before)
}

// --- configuration shapes --------------------------------------------------

func TestParseConfigShapes(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		cond string
	}{
		{
			name: "inline condition is wrapped",
			raw:  `{"source":"file","path":"/tmp/a.log","regex":"x"}`,
			cond: "default",
		},
		{
			name: "whole document is taken as written",
			raw:  `{"version":1,"conditions":{"logs":{"source":"file","path":"/tmp/a.log","regex":"x"}}}`,
			cond: "logs",
		},
		{
			name: "a string is a document body",
			raw:  `"{\"conditions\":{\"logs\":{\"source\":\"file\",\"path\":\"/tmp/a.log\",\"regex\":\"x\"}}}"`,
			cond: "logs",
		},
		{
			name: "a YAML string is a document body too",
			raw:  `"conditions:\n  logs:\n    source: file\n    path: /tmp/a.log\n    regex: x\n"`,
			cond: "logs",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parseConfig(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("parseConfig: %v", err)
			}
			if _, ok := f.Conditions[tc.cond]; !ok {
				t.Errorf("conditions = %v, want one named %q", f.Conditions, tc.cond)
			}
		})
	}

	for _, bad := range []string{`42`, `[1,2]`, `{"source":"nope","path":"/tmp/a"}`, `"not: [valid"`} {
		if _, err := parseConfig(json.RawMessage(bad)); err == nil {
			t.Errorf("parseConfig(%s) must fail", bad)
		}
	}
}

func TestParseTimeout(t *testing.T) {
	d, err := parseTimeout("1m30s")
	if err != nil {
		t.Fatalf("parseTimeout: %v", err)
	}
	if d.Duration() != 90*time.Second {
		t.Errorf("duration = %s, want 1m30s", d.Duration())
	}
	if _, err := parseTimeout("whenever"); err == nil {
		t.Error("an unparseable duration must fail")
	}
	if _, err := parseTimeout("-5s"); err == nil {
		t.Error("a negative duration must fail")
	}
}

// TestSinkKeepsTheLastEvents covers the cap on what a result carries, which
// only a long run would otherwise reach.
func TestSinkKeepsTheLastEvents(t *testing.T) {
	sk := newSink()
	enc := event.NewEncoder(sk, io.Discard)
	total := maxKeptEvents + 10
	for i := 0; i < total; i++ {
		ev := event.New(event.KindMatch, time.Now())
		ev.Seq = i + 1
		if err := enc.Encode(ev); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}
	// A kind that is not a match is not an event the tool reports.
	if err := enc.Encode(event.Done(time.Now(), 0, "matched")); err != nil {
		t.Fatalf("encode done: %v", err)
	}

	events, counted := sk.snapshot()
	if counted != total {
		t.Errorf("total = %d, want %d", counted, total)
	}
	if len(events) != maxKeptEvents {
		t.Fatalf("kept %d events, want %d", len(events), maxKeptEvents)
	}
	if events[len(events)-1].Seq != total {
		t.Errorf("last kept event is seq %d, want the newest (%d)", events[len(events)-1].Seq, total)
	}
}

// TestSinkRedactsThroughTheEncoder pins that a tool result cannot contain a
// credential: the sink reads what the encoder wrote, and the encoder redacts.
func TestSinkRedactsThroughTheEncoder(t *testing.T) {
	sk := newSink()
	enc := event.NewEncoder(sk, io.Discard)
	enc.Redactor().Register("token", "s3cr3t-value")

	ev := event.New(event.KindMatch, time.Now())
	ev.Extracted = map[string]string{"auth": "Bearer s3cr3t-value"}
	if err := enc.Encode(ev); err != nil {
		t.Fatalf("encode: %v", err)
	}
	events, _ := sk.snapshot()
	if len(events) != 1 {
		t.Fatalf("kept %d events, want 1", len(events))
	}
	if strings.Contains(events[0].Extracted["auth"], "s3cr3t-value") {
		t.Errorf("the secret survived into the tool result: %v", events[0].Extracted)
	}
}
