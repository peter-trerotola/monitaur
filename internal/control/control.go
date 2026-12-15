// Package control is the local supervision channel for a running wait.
//
// A run that keeps state under a run id also listens on a unix socket next to
// its state file, and `monitaur poke`, `ps` and `resume` talk to it. The
// socket is the ONLY control path: nothing a source observes — no payload, no
// webhook body, no chat message — can ever trigger a control action. Payloads
// are data; the operator's own socket is the instruction channel.
//
// The socket lives in the state directory, is created with mode 0600, and a
// client refuses to speak to a socket owned by another user or reachable by
// one. Both ends are the same uid on the same machine, which is the whole
// trust model: there is no network listener and no authentication token,
// because filesystem ownership already answers the question.
package control

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Op names one supervision action.
type Op string

// The complete set of control operations.
const (
	// OpCheck asks every polling condition to poll now, skipping what is
	// left of its interval.
	OpCheck Op = "check"
	// OpStop asks the run to stop gracefully, keeping its state so it can
	// be resumed; the run exits 75.
	OpStop Op = "stop"
	// OpReset asks the run to forget its delivery cursors, so the next
	// poll re-baselines. Destructive, so the CLI demands confirmation.
	OpReset Op = "reset"
	// OpInject hands the run a synthetic payload to evaluate. The
	// resulting event is marked synthetic and never advances a cursor.
	OpInject Op = "inject"
	// OpStatus asks the run to describe itself; `ps` liveness is this.
	OpStatus Op = "status"
)

// Request is one line of JSON a client writes to the socket.
type Request struct {
	// Op is the action requested.
	Op Op `json:"op"`
	// Condition optionally names the condition an inject targets. Empty
	// means the run's first condition.
	Condition string `json:"condition,omitempty"`
	// Payload carries the synthetic body for an inject.
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Response is the single line of JSON the run answers with.
type Response struct {
	// OK reports whether the action was carried out.
	OK bool `json:"ok"`
	// Message explains the outcome in one human-readable line.
	Message string `json:"message,omitempty"`
	// Data carries op-specific structured results, such as a status
	// snapshot or how many conditions a check reached.
	Data map[string]any `json:"data,omitempty"`
}

// dialTimeout bounds how long a client waits for a run to answer. A live run
// answers from its main loop, so anything slower than this is wedged or gone.
const dialTimeout = 3 * time.Second

// maxSocketPath is the longest socket path used as-is. A unix socket path is
// capped by sun_path — about 104 bytes on macOS and the BSDs, 108 on Linux —
// and binding past it fails with EINVAL, so the limit is honoured rather than
// discovered.
const maxSocketPath = 96

// SocketPath returns where runID's control socket lives: beside the state
// file, unless that path would overflow sun_path, in which case a
// deterministic per-user name under the system temp directory stands in. The
// rule is a pure function of dir and runID, so the run and every poke compute
// the same answer. The fallback stays private the same way the primary does:
// created 0600 and ownership-checked by the client before a byte is spoken.
func SocketPath(dir, runID string) string {
	p := filepath.Join(dir, runID+".sock")
	if len(p) <= maxSocketPath {
		return p
	}
	sum := sha256.Sum256([]byte(p))
	return filepath.Join(os.TempDir(),
		fmt.Sprintf("monitaur-%d-%s.sock", os.Getuid(), hex.EncodeToString(sum[:8])))
}

// Handler answers one control request. It is called from the server's
// connection goroutine and must be safe for concurrent use.
type Handler func(Request) Response

// Server is a run's listening control socket.
type Server struct {
	ln   net.Listener
	path string

	mu     sync.Mutex
	closed bool
	inwork sync.WaitGroup
}

// drainWait bounds how long Close waits for in-flight answers to be written.
const drainWait = 2 * time.Second

// Listen binds runID's control socket in dir and serves h on it.
//
// A socket file left behind by a crashed run is taken over: if nothing
// answers on it, it is removed and rebound. If something does answer, a
// second run under the same id is refused, because two processes claiming one
// run id would corrupt its state.
func Listen(dir, runID string, h Handler) (*Server, error) {
	path := SocketPath(dir, runID)
	if _, err := os.Lstat(path); err == nil {
		if _, err := Poke(dir, runID, Request{Op: OpStatus}); err == nil {
			return nil, fmt.Errorf("run %q is already live on %s; two runs must not share a run id", runID, path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("replace stale control socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("bind control socket: %w", err)
	}
	// 0600 before anything can connect: the socket is the control path, so
	// it is private to the uid that owns the run.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("restrict control socket: %w", err)
	}
	s := &Server{ln: ln, path: path}
	go s.serve(h)
	return s, nil
}

// Path returns the socket's location.
func (s *Server) Path() string { return s.path }

// Close stops listening and removes the socket file. It first lets answers
// already in flight reach their callers (bounded by [drainWait]): a stop
// request is answered just before the process exits, and without this the
// caller sees a closed connection instead of the reply.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
	_ = os.Remove(s.path)

	drained := make(chan struct{})
	go func() { s.inwork.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(drainWait):
	}
}

func (s *Server) serve(h Handler) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.inwork.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.inwork.Done()
			answer(conn, h)
		}()
	}
}

// answer handles one connection: one request line in, one response line out.
func answer(conn net.Conn, h Handler) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))

	var req Request
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 4<<10), 1<<20)
	if !sc.Scan() {
		return
	}
	resp := Response{OK: false, Message: "malformed control request"}
	if err := json.Unmarshal(sc.Bytes(), &req); err == nil {
		resp = h(req)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	_, _ = conn.Write(raw)
}

// Poke sends one request to runID's socket and returns the run's answer.
//
// Before a byte travels, the socket file itself is checked: it must belong to
// the calling user and be reachable by nobody else. A socket that fails the
// check is refused, never spoken to.
func Poke(dir, runID string, req Request) (Response, error) {
	path := SocketPath(dir, runID)
	if err := checkOwned(path); err != nil {
		return Response{}, err
	}
	d := net.Dialer{Timeout: dialTimeout}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return Response{}, fmt.Errorf("no live wait is answering for run id %q: %w", runID, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))

	raw, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("encode control request: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := conn.Write(raw); err != nil {
		return Response{}, fmt.Errorf("send control request: %w", err)
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 4<<10), 1<<20)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return Response{}, fmt.Errorf("read control response: %w", err)
		}
		return Response{}, errors.New("the run closed the control connection without answering")
	}
	var resp Response
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		return Response{}, fmt.Errorf("parse control response: %w", err)
	}
	return resp, nil
}

// Alive reports whether a run under runID is answering on its socket, and the
// status it reported when it is.
func Alive(dir, runID string) (Response, bool) {
	resp, err := Poke(dir, runID, Request{Op: OpStatus})
	return resp, err == nil && resp.OK
}
