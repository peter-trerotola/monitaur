// Package webhooksrc opens an HTTP listener and turns every POST it accepts
// into a [source.Observation]. It is monitaurus's second push source: nothing
// here polls, and the far end decides when something happened.
//
// # Why a listener is a source
//
// Most sources reach out; this one waits to be reached. That inversion is the
// whole point — a CI system, a git forge or an alertmanager already knows the
// instant an event occurs, and asking it to tell us is cheaper and faster than
// asking it repeatedly whether it has. The source still holds no policy: it
// observes requests and emits raw bytes, and matchers decide what any of it
// means.
//
// # Answer first, deliver second
//
// A webhook sender is not a consumer of our pipeline and must never be made to
// wait on one. So the handler writes its 200 before it attempts to hand the
// observation to the engine: the response goes out immediately even when the
// engine's channel has no reader yet, and the observation is delivered as soon
// as it can be (or dropped if the run is cancelled first). The alternative —
// blocking the HTTP response on channel capacity — would turn a slow matcher
// into sender-visible timeouts and retries.
//
// # Security posture
//
// An open listener is an attack surface, so the defaults are deliberately
// timid and the verification is deliberately strict:
//
//   - The default listen address is loopback only ([DefaultListen]). Binding a
//     public interface is something the operator has to ask for.
//   - Request bodies are read through [http.MaxBytesReader] with a [BodyLimit]
//     cap, so an unauthenticated caller cannot make this process allocate
//     without bound.
//   - When [Config.HMACSecret] is set, the body must carry a matching
//     HMAC-SHA256 signature, compared with [hmac.Equal] so the comparison
//     cannot be turned into an oracle by timing it. A request that fails
//     verification is answered 401 and is never an observation — it is not
//     "an event that happened to be unsigned", it is not an event at all.
//   - Neither the secret nor the expected digest ever appears in
//     [Source.Identity], in an announced line, or in a response body. The only
//     thing a rejected caller learns is that it was rejected.
//
// Verification failures are announced rather than returned, because a bad
// signature is an observation about the outside world, not a fault in this
// source: the listener keeps serving.
package webhooksrc

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in [source.Observation.Source].
const SourceKind = "webhook"

// DefaultListen is the address used when [Config.Listen] is empty. It is
// loopback with an ephemeral port: the safe thing by default, and the port the
// operator learns from the announcement rather than having to reserve.
const DefaultListen = "127.0.0.1:0"

// DefaultPath is the request path used when [Config.Path] is empty.
const DefaultPath = "/hook"

// DefaultHMACHeader is the signature header used when [Config.HMACHeader] is
// empty. It is GitHub's, which most webhook senders have copied.
const DefaultHMACHeader = "X-Hub-Signature-256"

// BodyLimit caps how many bytes of a request body are read into an
// observation. It is generous — real webhook payloads are kilobytes — but it
// is finite, because the body of an unauthenticated request is attacker
// controlled and a signature cannot be checked until the body is in hand.
const BodyLimit = 8 << 20

// ShutdownGrace bounds how long Run waits for in-flight handlers after
// cancellation before closing their connections. A webhook handler does no
// long work, so a request still running after this is stuck, not busy.
const ShutdownGrace = 2 * time.Second

// SignaturePrefix is the scheme marker senders put in front of the hex digest.
const SignaturePrefix = "sha256="

// Config describes the listener to open.
type Config struct {
	// Listen is the host:port to bind. Empty means [DefaultListen]. A zero
	// port is allowed and usual: the real port is announced once bound and
	// reported by [Source.Addr].
	Listen string
	// Path is the single request path that produces observations. Empty
	// means [DefaultPath]. Anything else is a 404, so a stray scan does
	// not become an event.
	Path string
	// HMACSecret is the already-resolved shared secret. Resolution happens
	// above this layer, so this is a plain string. Empty disables
	// verification entirely, which is only reasonable on a loopback
	// listener.
	HMACSecret string
	// HMACHeader is the header carrying the signature. Empty means
	// [DefaultHMACHeader].
	HMACHeader string
	// Clock stamps observations. Nil means the wall clock.
	Clock clock.Clock
	// Announce, when non-nil, is called with human-readable progress the
	// source cannot emit itself: the bound address, and every rejected
	// request. The engine owns the event stream, so a source reports
	// through this callback rather than inventing events of its own.
	Announce func(string)
}

// Source serves one webhook listener. It satisfies [source.Source].
type Source struct {
	listen string
	path   string
	secret []byte
	header string
	clk    clock.Clock

	// mu guards everything the handler goroutines and the caller both
	// touch. The handler runs on many goroutines at once, and Addr is read
	// from whichever goroutine wanted the port, so none of this may be
	// plain fields.
	mu       sync.Mutex
	addr     string
	announce func(string)
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes. It binds nothing:
// construction stays offline so a misconfigured source fails before the engine
// starts anything, and so the port is held for exactly as long as Run runs.
func New(cfg Config) (*Source, error) {
	listen := strings.TrimSpace(cfg.Listen)
	if listen == "" {
		listen = DefaultListen
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return nil, fmt.Errorf("webhooksrc: invalid Listen %q: %w", listen, err)
	}

	path := strings.TrimSpace(cfg.Path)
	if path == "" {
		path = DefaultPath
	}
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("webhooksrc: Path %q must begin with /", path)
	}

	header := strings.TrimSpace(cfg.HMACHeader)
	if header == "" {
		header = DefaultHMACHeader
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}

	return &Source{
		listen:   listen,
		path:     path,
		secret:   []byte(cfg.HMACSecret),
		header:   header,
		clk:      clk,
		announce: cfg.Announce,
	}, nil
}

// Identity returns "webhook:<listen><path>". It reports the configured listen
// address rather than the bound one, because the contract requires an identity
// that does not change over the value's lifetime — and it never contains the
// secret.
func (s *Source) Identity() string { return SourceKind + ":" + s.listen + s.path }

// Addr returns the address the listener actually bound, or "" before Run has
// bound one. With a zero port configured this is the only way to learn the
// port, so it is safe to call from another goroutine while Run serves.
func (s *Source) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Run binds the listener and serves until ctx is cancelled.
//
// A bind failure is wrapped in [source.Fatal]: no amount of retrying frees a
// port another process holds or grants a privilege the process lacks, so
// retrying would only hide the misconfiguration behind a backoff loop.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	ln, err := net.Listen("tcp", s.listen)
	if err != nil {
		return source.Fatal(fmt.Errorf("webhooksrc: listen on %s: %w", s.listen, err))
	}

	addr := ln.Addr().String()
	s.mu.Lock()
	s.addr = addr
	s.mu.Unlock()
	// Announced the moment it is bound, before serving: this is what makes
	// a zero port usable, since the caller cannot send to a port it has no
	// way of discovering.
	s.say(fmt.Sprintf("%s: listening on %s%s", SourceKind, addr, s.path))

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.handle(ctx, w, r, out)
	})
	srv := &http.Server{
		Handler: mux,
		// Read deadlines belong on an open listener: a connection that
		// dribbles a header forever otherwise costs a goroutine for
		// free.
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("webhooksrc: serve %s: %w", addr, err)
	case <-ctx.Done():
		// Cancellation is a clean stop, so drain in-flight handlers
		// before dropping their connections, and report nil rather
		// than the context error.
		shutCtx, cancel := context.WithTimeout(context.Background(), ShutdownGrace)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	}
}

// handle turns one request into at most one observation.
func (s *Source) handle(ctx context.Context, w http.ResponseWriter, r *http.Request, out chan<- source.Observation) {
	if r.URL.Path != s.path {
		s.say(fmt.Sprintf("%s: ignored request for %s from %s", SourceKind, r.URL.Path, r.RemoteAddr))
		http.Error(w, "not found\n", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		s.say(fmt.Sprintf("%s: ignored %s request from %s", SourceKind, r.Method, r.RemoteAddr))
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed\n", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, BodyLimit))
	if err != nil {
		s.say(fmt.Sprintf("%s: unreadable body from %s: %v", SourceKind, r.RemoteAddr, err))
		http.Error(w, "bad request\n", http.StatusBadRequest)
		return
	}

	if len(s.secret) > 0 && !s.verify(body, r.Header.Get(s.header)) {
		// The announcement names the remote address and nothing else:
		// neither the offered signature nor the expected digest, since
		// either would help an attacker who can read our logs.
		s.say(fmt.Sprintf("%s: signature did not verify, rejected request from %s", SourceKind, r.RemoteAddr))
		http.Error(w, "unauthorized\n", http.StatusUnauthorized)
		return
	}

	obs := source.Observation{
		Source: SourceKind,
		Target: s.path,
		At:     s.clk.Now(),
		Body:   body,
		Meta:   requestMeta(r, s.path),
	}

	// Answer first. The sender's retry policy must not be driven by how
	// busy our pipeline is.
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	select {
	case out <- obs:
	case <-ctx.Done():
		// The run is over; the sender already has its 200, which is
		// the honest answer — we did accept the request.
	}
}

// verify reports whether offered is a valid HMAC-SHA256 signature of body.
//
// The accepted form is GitHub's, "sha256=<lowercase hex>". A bare hex digest
// with no prefix is accepted too, because several senders (and most hand-rolled
// ones) omit the scheme marker, and refusing them would buy no security: the
// prefix is a label, not part of the proof.
func (s *Source) verify(body []byte, offered string) bool {
	offered = strings.TrimSpace(offered)
	if offered == "" {
		return false
	}
	offered = strings.TrimPrefix(offered, SignaturePrefix)

	got, err := hex.DecodeString(offered)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(body)
	// hmac.Equal rather than bytes.Equal: a comparison that short-circuits
	// on the first differing byte leaks, one byte at a time, how close a
	// guess was.
	return hmac.Equal(got, mac.Sum(nil))
}

// requestMeta flattens the request into observation metadata.
//
// Every header is carried through, because a webhook's routing information
// (the event type, the delivery id) lives in headers that differ per sender and
// this package refuses to guess which ones matter. Repeated values are joined
// with ", " as the HTTP grammar allows, so a matcher sees one string per name.
func requestMeta(r *http.Request, path string) map[string]string {
	meta := make(map[string]string, len(r.Header)+3)
	for name, values := range r.Header {
		meta[name] = strings.Join(values, ", ")
	}
	// Set after the headers so a sender cannot shadow the facts we
	// observed ourselves with a header of the same name.
	meta["method"] = r.Method
	meta["remote_addr"] = r.RemoteAddr
	meta["path"] = path
	return meta
}

// say reports a line through the configured callback, if there is one.
func (s *Source) say(line string) {
	s.mu.Lock()
	announce := s.announce
	s.mu.Unlock()
	if announce != nil {
		announce(line)
	}
}
