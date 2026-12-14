// Package wssrc observes a websocket endpoint and turns every received
// message into a [source.Observation].
//
// Unlike internal/source/ssesrc, the wire protocol here is not hand-rolled:
// websocket framing, masking, close handshakes and pong replies are exactly
// the kind of fiddly, security-relevant detail a library should own, so this
// package is a thin adapter over github.com/coder/websocket.
//
// # Liveness
//
// A websocket that has gone quiet is indistinguishable from a healthy one that
// has nothing to say, and a half-open TCP connection can stay readable
// forever. So this package pings on [Config.PingInterval] and waits at most
// [Config.PingTimeout] for the pong, both measured on the injected
// [clock.Clock] so tests can drive hours of liveness checking instantly. A
// ping that fails or times out is treated exactly like the stream dropping.
//
// # Reconnection
//
// As in ssesrc, there is no backoff policy here — the engine owns that. A
// dropped stream is reconnected immediately exactly once per [Source.Run],
// re-sending [Config.Send] so the new connection is subscribed to the same
// thing. If that reconnect does not survive either, the error is returned
// plain so the engine applies its backoff and calls Run again.
package wssrc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/peter-trerotola/montitaur/internal/clock"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// SourceKind is the value every observation carries in [source.Observation.Source].
const SourceKind = "ws"

// TokenPlaceholder is the substring replaced by [Config.TokenValue] in every
// header value, so a secret can be configured out of band and never has to
// appear in a header template, an identity string or observation metadata.
const TokenPlaceholder = "{token}"

// DefaultPingInterval is how often a ping goes out when [Config.PingInterval]
// is zero.
const DefaultPingInterval = 30 * time.Second

// DefaultPingTimeout is how long a ping waits for its pong when
// [Config.PingTimeout] is zero.
const DefaultPingTimeout = 10 * time.Second

// DefaultReadLimit is the largest message accepted when [Config.ReadLimit] is
// zero.
const DefaultReadLimit int64 = 10 << 20 // 10MiB

// ErrStreamEnded reports that the peer closed the connection. A websocket
// source is meant to stay open, so a clean close is treated as a drop rather
// than as a clean stop.
var ErrStreamEnded = errors.New("wssrc: stream ended")

// ErrPingTimeout reports that a ping went unanswered within
// [Config.PingTimeout]. The connection is then dropped and reconnected like
// any other failure.
var ErrPingTimeout = errors.New("wssrc: ping timed out")

// Config describes the endpoint to stream from.
type Config struct {
	// URL is the absolute ws or wss URL to connect to.
	URL string
	// Headers are extra handshake request headers. Every value has
	// [TokenPlaceholder] replaced by TokenValue, so a template such as
	// {"Authorization": "Bearer {token}"} keeps the secret out of the
	// config.
	Headers map[string]string
	// TokenValue is the secret substituted into Headers. It is never
	// reported in [Source.Identity] or in observation metadata.
	TokenValue string
	// Send is an optional message written once immediately after each
	// successful handshake — a subscribe frame, typically. It is re-sent on
	// every reconnect, because a fresh connection is subscribed to nothing.
	Send string
	// PingInterval is how often to ping for liveness. Zero means
	// [DefaultPingInterval]; negative disables pinging entirely.
	PingInterval time.Duration
	// PingTimeout is how long a ping waits for its pong before the
	// connection is considered dead. Zero means [DefaultPingTimeout].
	PingTimeout time.Duration
	// ReadLimit is the largest message accepted, in bytes. Zero means
	// [DefaultReadLimit]. A larger message fails the connection.
	ReadLimit int64
	// Clock supplies observation timestamps and liveness scheduling. Zero
	// means the wall clock.
	Clock clock.Clock
	// HTTPClient performs the handshake. Zero means a client with no
	// timeout, which is what a long-lived stream needs.
	HTTPClient *http.Client
}

// Source streams one websocket endpoint. It satisfies [source.Source].
type Source struct {
	cfg     Config
	clk     clock.Clock
	client  *http.Client
	headers http.Header

	pingInterval time.Duration
	pingTimeout  time.Duration
	readLimit    int64

	// mu guards state that outlives a single connection.
	mu       sync.Mutex
	lastLive time.Time
	conns    int
}

// New validates cfg and returns the source. A URL that is not ws or wss can
// never work, so it is rejected here rather than at the first dial.
func New(cfg Config) (*Source, error) {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return nil, source.Fatal(errors.New("wssrc: URL is required"))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("wssrc: invalid URL %q: %w", raw, err))
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, source.Fatal(fmt.Errorf("wssrc: URL %q must be ws or wss", raw))
	}
	if u.Host == "" {
		return nil, source.Fatal(fmt.Errorf("wssrc: URL %q has no host", raw))
	}
	cfg.URL = raw

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	client := cfg.HTTPClient
	if client == nil {
		// No Timeout: it would cap the lifetime of the stream itself.
		client = &http.Client{}
	}

	headers := make(http.Header, len(cfg.Headers))
	for k, v := range cfg.Headers {
		headers.Set(k, strings.ReplaceAll(v, TokenPlaceholder, cfg.TokenValue))
	}

	s := &Source{
		cfg:          cfg,
		clk:          clk,
		client:       client,
		headers:      headers,
		pingInterval: cfg.PingInterval,
		pingTimeout:  cfg.PingTimeout,
		readLimit:    cfg.ReadLimit,
	}
	if s.pingInterval == 0 {
		s.pingInterval = DefaultPingInterval
	}
	if s.pingTimeout <= 0 {
		s.pingTimeout = DefaultPingTimeout
	}
	if s.readLimit <= 0 {
		s.readLimit = DefaultReadLimit
	}
	return s, nil
}

// Identity returns "ws:<url>". It never contains the token.
func (s *Source) Identity() string { return SourceKind + ":" + s.cfg.URL }

// LastLive returns when the source last received a message, or the zero time
// if it has received none. Pongs do not count: they prove the transport is
// alive, which pinging already tracks.
func (s *Source) LastLive() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastLive
}

// Connections returns how many successful handshakes this source has made
// across all Run calls. It exists so tests and operators can see reconnects.
func (s *Source) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// Run streams until ctx is cancelled. A dropped connection is reconnected
// immediately once, re-sending [Config.Send]; if that reconnect does not
// survive either, the error is returned for the engine to back off on.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	reconnected := false
	for {
		err := s.stream(ctx, out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = ErrStreamEnded
		}
		if source.IsFatal(err) || reconnected {
			return err
		}
		// One immediate reconnect. Backoff beyond this is the engine's.
		reconnected = true
	}
}

// stream makes one connection and emits observations until it ends.
func (s *Source) stream(ctx context.Context, out chan<- source.Observation) error {
	conn, err := s.dial(ctx)
	if err != nil {
		return err
	}
	// connCtx is cancelled when the liveness check gives up, which is what
	// unblocks the read below.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(s.readLimit)

	s.mu.Lock()
	s.conns++
	s.mu.Unlock()

	if s.cfg.Send != "" {
		if err := conn.Write(connCtx, websocket.MessageText, []byte(s.cfg.Send)); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("wssrc: send to %s: %w", s.cfg.URL, err)
		}
	}

	// liveErr carries the reason the liveness check tore the connection
	// down, so the read error that follows can be reported as the real
	// cause. It must be recorded *before* anything cancels the connection,
	// or the read loop would win the race and report the symptom
	// ("use of closed network connection") instead.
	var (
		liveMu  sync.Mutex
		liveErr error
	)
	fail := func(err error) {
		liveMu.Lock()
		defer liveMu.Unlock()
		if liveErr == nil {
			liveErr = err
		}
	}
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		if err := s.pingLoop(connCtx, conn, fail); err != nil {
			fail(err)
			cancelConn()
		}
	}()
	defer func() {
		cancelConn()
		<-pingDone
	}()

	for {
		typ, msg, err := conn.Read(connCtx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			liveMu.Lock()
			le := liveErr
			liveMu.Unlock()
			if le != nil {
				return le
			}
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				// A clean close still loses the stream, so it
				// is reported as a drop, not as success.
				return fmt.Errorf("%w: %s closed with %s", ErrStreamEnded, s.cfg.URL, ce.Code)
			}
			return fmt.Errorf("wssrc: read %s: %w", s.cfg.URL, err)
		}
		if err := s.emit(ctx, out, typ, msg); err != nil {
			return err
		}
	}
}

// dial performs one handshake, classifying a credentials rejection as fatal.
func (s *Source) dial(ctx context.Context) (*websocket.Conn, error) {
	conn, resp, err := websocket.Dial(ctx, s.cfg.URL, &websocket.DialOptions{
		HTTPClient: s.client,
		HTTPHeader: s.headers,
	})
	// coder/websocket owns the real handshake body ("You never need to close
	// resp.Body yourself"): on success it is nil, and on failure it has been
	// replaced with the first 1KiB buffered in memory. Closing it here is a
	// no-op that keeps the net/http contract explicit at the call site.
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp != nil && isAuthStatus(resp.StatusCode) {
			return nil, source.Fatal(fmt.Errorf("wssrc: credentials rejected: HTTP %d", resp.StatusCode))
		}
		return nil, fmt.Errorf("wssrc: connect %s: %w", s.cfg.URL, err)
	}
	return conn, nil
}

// isAuthStatus reports whether a rejected handshake was rejected over
// credentials, which no amount of retrying will fix.
func isAuthStatus(code int) bool {
	switch code {
	case http.StatusUnauthorized, http.StatusPaymentRequired,
		http.StatusForbidden, http.StatusProxyAuthRequired:
		return true
	}
	return false
}

// pingLoop pings on the configured interval until ctx is done, returning the
// first failure. A nil return means ctx ended first, which is not a failure.
// fail is called with the cause the moment it is known, before the connection
// is torn down.
func (s *Source) pingLoop(ctx context.Context, conn *websocket.Conn, fail func(error)) error {
	if s.pingInterval < 0 {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.clk.After(s.pingInterval):
		}
		if err := s.ping(ctx, conn, fail); err != nil {
			return err
		}
	}
}

// ping sends one ping and waits for the pong, giving up after PingTimeout on
// the injected clock. coder/websocket answers incoming pings itself and
// resolves our pong from the concurrent Read, so all this has to do is bound
// the wait.
func (s *Source) ping(ctx context.Context, conn *websocket.Conn, fail func(error)) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	timedOut := make(chan struct{})
	go func() {
		select {
		case <-s.clk.After(s.pingTimeout):
			// Record the cause first: cancelling pctx fails the
			// connection, and the read loop reports whatever cause
			// is on record by then.
			fail(ErrPingTimeout)
			close(timedOut)
			cancel()
		case <-pctx.Done():
		}
	}()

	err := conn.Ping(pctx)
	if err == nil {
		return nil
	}
	select {
	case <-timedOut:
		return ErrPingTimeout
	default:
	}
	if ctx.Err() != nil {
		// The connection is going away for an unrelated reason.
		return nil
	}
	return fmt.Errorf("wssrc: ping %s: %w", s.cfg.URL, err)
}

// emit turns one received message into an observation.
func (s *Source) emit(ctx context.Context, out chan<- source.Observation, typ websocket.MessageType, msg []byte) error {
	now := s.clk.Now()
	s.mu.Lock()
	s.lastLive = now
	s.mu.Unlock()

	obs := source.Observation{
		Source: SourceKind,
		Target: s.cfg.URL,
		At:     now,
		// A websocket frame carries no identifier of its own, so there
		// is nothing honest to dedupe on.
		ID:   "",
		Body: msg,
		Meta: map[string]string{
			"message_type": messageType(typ),
			"bytes":        strconv.Itoa(len(msg)),
		},
	}
	select {
	case out <- obs:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// messageType names a frame's payload kind for observation metadata.
func messageType(typ websocket.MessageType) string {
	switch typ {
	case websocket.MessageText:
		return "text"
	case websocket.MessageBinary:
		return "binary"
	default:
		return "unknown"
	}
}

// compile-time assertion that Source satisfies the frozen contract.
var _ source.Source = (*Source)(nil)
