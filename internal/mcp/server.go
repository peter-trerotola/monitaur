package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/peter-trerotola/montitaur/internal/config"
	"github.com/peter-trerotola/montitaur/internal/engine"
	"github.com/peter-trerotola/montitaur/internal/event"
)

// ProtocolVersion is the MCP revision this server implements and reports from
// initialize.
const ProtocolVersion = "2025-06-18"

// ServerName is the implementation name reported from initialize.
const ServerName = "montitaur"

// RunFunc carries out one run described by f, writing its events through enc,
// and returns how it ended. It is supplied by the command layer, which builds
// the run the same way `montitaur wait` does: resolve credentials, register
// them with the encoder's redactor, compile matchers, construct sources.
//
// The returned error accompanies a non-zero exit code. A run cancelled through
// its context must return without error, as the engine does.
type RunFunc func(ctx context.Context, f *config.File, enc *event.Encoder) (engine.Result, error)

// Server is a Model Context Protocol server. One Server serves one session;
// [Server.Serve] may be called only once.
type Server struct {
	run     RunFunc
	version string
	reg     *registry

	// writing serialises the response stream, since requests are handled
	// concurrently: a watch_result that waits must not hold up a ping.
	writing sync.Mutex
	out     io.Writer
}

// New returns a server that starts runs through run and reports version as its
// implementation version.
func New(run RunFunc, version string) *Server {
	return &Server{run: run, version: version, reg: newRegistry()}
}

// Serve reads newline-delimited JSON-RPC messages from in and writes replies
// to out until in reaches EOF or ctx is cancelled.
//
// A client disconnect — stdin at EOF — cancels every run this session started
// and returns nil, so the process exits 0: the agent that asked for the waits
// is gone, and a wait nobody will read is not worth keeping alive.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	s.out = out

	var wg sync.WaitGroup
	defer func() {
		// Order matters: cancelling the session's context unblocks a
		// waiting watch_result, and cancelling the runs ends them, so
		// every handler can finish before Serve returns.
		cancel()
		s.reg.cancelAll()
		wg.Wait()
	}()

	br := bufio.NewReader(in)
	for {
		line, err := readMessage(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if len(line) == 0 {
			continue
		}

		var req rpcRequest
		if uerr := json.Unmarshal(line, &req); uerr != nil {
			// A line that is not JSON at all has no id to answer
			// against, so the reply carries a null one and the
			// session continues.
			s.write(newResponse(nil, nil, errorf(codeParse, "parse error: "+uerr.Error())))
			continue
		}
		if req.Method == "" {
			if req.notification() {
				continue
			}
			s.write(newResponse(req.ID, nil, errorf(codeInvalidRequest, "invalid request: no method")))
			continue
		}

		wg.Add(1)
		go func(req rpcRequest) {
			defer wg.Done()
			s.handle(ctx, req)
		}(req)
	}
}

// readMessage reads one newline-delimited message. A final message with no
// trailing newline is still delivered, and EOF is reported only once there is
// nothing left.
func readMessage(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadBytes('\n')
	line = []byte(strings.TrimSpace(string(line)))
	if err != nil && len(line) > 0 && errors.Is(err, io.EOF) {
		return line, nil
	}
	return line, err
}

// handle dispatches one message and writes its reply, if it has one.
func (s *Server) handle(ctx context.Context, req rpcRequest) {
	result, rerr := s.dispatch(ctx, req)
	if req.notification() {
		// A notification is never answered, not even to report that
		// its method is unknown.
		return
	}
	s.write(newResponse(req.ID, result, rerr))
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return s.initialize(), nil
	case "ping":
		// An empty result object: the point is the round trip.
		return map[string]any{}, nil
	case "tools/list":
		return toolsList(), nil
	case "tools/call":
		return s.callTool(ctx, req.Params)
	}
	if strings.HasPrefix(req.Method, "notifications/") {
		// Every notification is advisory to this server, including the
		// initialized handshake and cancellation.
		return nil, nil
	}
	return nil, errorf(codeMethodNotFound, "unknown method "+req.Method)
}

// initializeResult is the server half of the lifecycle handshake.
type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      serverInfo     `json:"serverInfo"`
	Instructions    string         `json:"instructions,omitempty"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (s *Server) initialize() initializeResult {
	return initializeResult{
		ProtocolVersion: ProtocolVersion,
		// Tools are not listChanged: the set is compiled in.
		Capabilities: map[string]any{"tools": map[string]any{}},
		ServerInfo:   serverInfo{Name: ServerName, Version: s.version},
		Instructions: "Start a wait with watch_start, then poll watch_result " +
			"or call it with wait=true to block until the wait is satisfied.",
	}
}

// write emits one response line. A broken stdout cannot be reported to the
// client it just broke for, so the error is dropped; the next read will see
// EOF and end the session.
func (s *Server) write(resp rpcResponse) {
	line, err := json.Marshal(resp)
	if err != nil {
		line, _ = json.Marshal(newResponse(resp.ID, nil, errorf(codeInternal, "marshal result: "+err.Error())))
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	_, _ = s.out.Write(append(line, '\n'))
}

// startWatch begins a run and registers it. The run's context is derived from
// the session's, so a disconnect ends it even if nobody cancels it explicitly.
func (s *Server) startWatch(ctx context.Context, f *config.File) *watch {
	runCtx, cancel := context.WithCancel(ctx)

	sk := newSink()
	enc := event.NewEncoder(sk, io.Discard)
	if n := f.Defaults.MaxPayload; n > 0 {
		enc.SetMaxPayloadBytes(int(n))
	}

	w := s.reg.add(sk, cancel)
	go func() {
		defer cancel()
		res, err := s.run(runCtx, f, enc)
		w.finish(res, err)
	}()
	return w
}
