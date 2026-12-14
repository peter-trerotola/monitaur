package wssrc_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/wssrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// testTimeout keeps every test well inside the two-second budget: a test that
// has not finished by now is hung, not slow.
const testTimeout = time.Second

// endpoint is a scripted websocket server. handle runs per accepted
// connection; the server records how many connections it saw and every message
// a client sent it.
type endpoint struct {
	*httptest.Server

	handle func(t *testing.T, conn int, c *websocket.Conn)

	mu       sync.Mutex
	conns    int
	received []string
	headers  []http.Header
}

func newEndpoint(t *testing.T, handle func(t *testing.T, conn int, c *websocket.Conn)) *endpoint {
	t.Helper()
	e := &endpoint{handle: handle}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()

		e.mu.Lock()
		e.conns++
		n := e.conns
		e.headers = append(e.headers, r.Header.Clone())
		e.mu.Unlock()

		e.handle(t, n, c)
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *endpoint) wsURL() string { return "ws" + strings.TrimPrefix(e.URL, "http") }

func (e *endpoint) conncount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.conns
}

func (e *endpoint) record(msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.received = append(e.received, msg)
}

func (e *endpoint) got() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.received...)
}

func (e *endpoint) header(i int, key string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i >= len(e.headers) {
		return ""
	}
	return e.headers[i].Get(key)
}

// newSource builds a source with a manual clock and fails the test if the
// config is rejected.
func newSource(t *testing.T, cfg wssrc.Config) (*wssrc.Source, *testkit.Clock) {
	t.Helper()
	clk := testkit.NewClock(time.Time{})
	if cfg.Clock == nil {
		cfg.Clock = clk
	}
	src, err := wssrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return src, clk
}

// run starts src in a goroutine, returning the observation channel and a
// channel carrying Run's single return value.
func run(t *testing.T, ctx context.Context, src *wssrc.Source) (chan source.Observation, chan error) {
	t.Helper()
	out := make(chan source.Observation, 16)
	errc := make(chan error, 1)
	go func() { errc <- src.Run(ctx, out) }()
	return out, errc
}

// recv waits for one observation.
func recv(t *testing.T, out <-chan source.Observation) source.Observation {
	t.Helper()
	select {
	case obs := <-out:
		return obs
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for an observation")
		return source.Observation{}
	}
}

// waitErr waits for Run to return.
func waitErr(t *testing.T, errc <-chan error) error {
	t.Helper()
	select {
	case err := <-errc:
		return err
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for Run to return")
		return nil
	}
}

// pumpClock advances clk past every timer that appears, so liveness scheduling
// runs as fast as the test can drive it. It stops when done is closed.
func pumpClock(clk *testkit.Clock, done <-chan struct{}) {
	go func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			clk.BlockUntil(1)
			select {
			case <-done:
				return
			default:
			}
			clk.Advance(time.Hour)
		}
	}()
}

func TestNewRejectsBadConfig(t *testing.T) {
	tests := map[string]wssrc.Config{
		"empty URL":     {},
		"blank URL":     {URL: "   "},
		"no scheme":     {URL: "example.com/stream"},
		"http scheme":   {URL: "http://example.com/stream"},
		"https scheme":  {URL: "https://example.com/stream"},
		"no host":       {URL: "ws:///stream"},
		"unparseable":   {URL: "ws://%zz"},
		"control chars": {URL: "ws://example.com/\x7f"},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := wssrc.New(cfg)
			if err == nil {
				t.Fatal("New = nil error, want a validation error")
			}
			if !source.IsFatal(err) {
				t.Errorf("New error %v is not fatal; a bad URL can never start working", err)
			}
		})
	}
}

func TestNewAcceptsWSAndWSS(t *testing.T) {
	for _, u := range []string{"ws://example.com/stream", "wss://example.com/stream"} {
		if _, err := wssrc.New(wssrc.Config{URL: u}); err != nil {
			t.Errorf("New(%q) = %v, want nil", u, err)
		}
	}
}

func TestIdentity(t *testing.T) {
	src, _ := newSource(t, wssrc.Config{
		URL:        "wss://example.com/stream",
		Headers:    map[string]string{"Authorization": "Bearer " + wssrc.TokenPlaceholder},
		TokenValue: "s3cret",
	})
	if got, want := src.Identity(), "ws:wss://example.com/stream"; got != want {
		t.Errorf("Identity = %q, want %q", got, want)
	}
	if strings.Contains(src.Identity(), "s3cret") {
		t.Error("Identity leaks the token")
	}
}

// TestReceivesTextAndBinary pins the observation shape for both frame kinds.
func TestReceivesTextAndBinary(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, _ int, c *websocket.Conn) {
		ctx := context.Background()
		if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
			return
		}
		if err := c.Write(ctx, websocket.MessageBinary, []byte{0x00, 0x01, 0x02}); err != nil {
			return
		}
		<-ctx.Done()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, clk := newSource(t, wssrc.Config{URL: e.wsURL()})
	out, _ := run(t, ctx, src)

	text := recv(t, out)
	if text.Source != "ws" {
		t.Errorf("Source = %q, want %q", text.Source, "ws")
	}
	if text.Target != e.wsURL() {
		t.Errorf("Target = %q, want %q", text.Target, e.wsURL())
	}
	if text.ID != "" {
		t.Errorf("ID = %q, want empty: a frame carries no id to dedupe on", text.ID)
	}
	if string(text.Body) != "hello" {
		t.Errorf("Body = %q, want %q", text.Body, "hello")
	}
	if got, want := text.Meta["message_type"], "text"; got != want {
		t.Errorf("Meta[message_type] = %q, want %q", got, want)
	}
	if got, want := text.Meta["bytes"], strconv.Itoa(len("hello")); got != want {
		t.Errorf("Meta[bytes] = %q, want %q", got, want)
	}
	if !text.At.Equal(clk.Now()) {
		t.Errorf("At = %v, want the injected clock's %v", text.At, clk.Now())
	}

	bin := recv(t, out)
	if string(bin.Body) != "\x00\x01\x02" {
		t.Errorf("Body = %q, want the binary payload", bin.Body)
	}
	if got, want := bin.Meta["message_type"], "binary"; got != want {
		t.Errorf("Meta[message_type] = %q, want %q", got, want)
	}
	if got, want := bin.Meta["bytes"], "3"; got != want {
		t.Errorf("Meta[bytes] = %q, want %q", got, want)
	}

	if src.LastLive().IsZero() {
		t.Error("LastLive is zero after receiving messages")
	}
}

// TestSendIsWrittenAfterConnect checks the subscribe frame reaches the server.
func TestSendIsWrittenAfterConnect(t *testing.T) {
	var e *endpoint
	e = newEndpoint(t, func(t *testing.T, _ int, c *websocket.Conn) {
		ctx := context.Background()
		_, msg, err := c.Read(ctx)
		if err != nil {
			return
		}
		e.record(string(msg))
		_ = c.Write(ctx, websocket.MessageText, []byte("ack"))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL(), Send: `{"subscribe":"ticks"}`})
	out, _ := run(t, ctx, src)

	if got := string(recv(t, out).Body); got != "ack" {
		t.Fatalf("first observation = %q, want %q", got, "ack")
	}
	if got := e.got(); len(got) != 1 || got[0] != `{"subscribe":"ticks"}` {
		t.Errorf("server received %q, want the subscribe message once", got)
	}
}

// TestHeadersCarryTokenButObservationsDoNot pins the substitution convention:
// the secret reaches the wire and nowhere else.
func TestHeadersCarryTokenButObservationsDoNot(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, _ int, c *websocket.Conn) {
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte("tick"))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{
		URL:        e.wsURL(),
		Headers:    map[string]string{"Authorization": "Bearer " + wssrc.TokenPlaceholder},
		TokenValue: "s3cret",
	})
	out, _ := run(t, ctx, src)

	obs := recv(t, out)
	if got, want := e.header(0, "Authorization"), "Bearer s3cret"; got != want {
		t.Errorf("Authorization header = %q, want %q", got, want)
	}
	for k, v := range obs.Meta {
		if strings.Contains(v, "s3cret") {
			t.Errorf("Meta[%q] = %q leaks the token", k, v)
		}
	}
	if strings.Contains(obs.Target, "s3cret") || strings.Contains(src.Identity(), "s3cret") {
		t.Error("the token leaked into Target or Identity")
	}
}

// TestDropReconnectsOnce is the heart of the reconnect contract: the first
// connection dies, exactly one immediate reconnect happens, Send is re-sent,
// and observations keep flowing on the new connection.
func TestDropReconnectsOnce(t *testing.T) {
	var e *endpoint
	e = newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		_, msg, err := c.Read(ctx)
		if err != nil {
			return
		}
		e.record(string(msg))
		if conn == 1 {
			_ = c.Write(ctx, websocket.MessageText, []byte("before"))
			// Drop without a close handshake.
			_ = c.CloseNow()
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte("after"))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL(), Send: "sub"})
	out, errc := run(t, ctx, src)

	if got := string(recv(t, out).Body); got != "before" {
		t.Fatalf("first observation = %q, want %q", got, "before")
	}
	if got := string(recv(t, out).Body); got != "after" {
		t.Fatalf("second observation = %q, want %q", got, "after")
	}
	select {
	case err := <-errc:
		t.Fatalf("Run returned %v, want it still streaming after one reconnect", err)
	default:
	}
	if got := e.conncount(); got != 2 {
		t.Errorf("server saw %d connections, want 2", got)
	}
	if got := src.Connections(); got != 2 {
		t.Errorf("Connections = %d, want 2", got)
	}
	if got := e.got(); len(got) != 2 || got[0] != "sub" || got[1] != "sub" {
		t.Errorf("server received %q, want the subscribe message on both connections", got)
	}
}

// TestSecondDropReturnsRetryableError: the one free reconnect is spent, so the
// next drop goes back to the engine for backoff — plain, not fatal.
func TestSecondDropReturnsRetryableError(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte("hi"))
		_ = c.CloseNow()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL()})
	out, errc := run(t, ctx, src)

	_ = recv(t, out)
	err := waitErr(t, errc)
	if err == nil {
		t.Fatal("Run = nil, want a retryable error after the second drop")
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
	if got := e.conncount(); got != 2 {
		t.Errorf("server saw %d connections, want exactly 2 (one reconnect)", got)
	}
}

// TestCleanCloseIsADrop: a websocket source is meant to stay open, so even a
// polite close is a loss of stream.
func TestCleanCloseIsADrop(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		_ = c.Close(websocket.StatusNormalClosure, "bye")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL()})
	_, errc := run(t, ctx, src)

	err := waitErr(t, errc)
	if !errors.Is(err, wssrc.ErrStreamEnded) {
		t.Fatalf("Run = %v, want ErrStreamEnded", err)
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
}

func TestAuthRejectionIsFatal(t *testing.T) {
	for name, code := range map[string]int{
		"unauthorized": http.StatusUnauthorized,
		"forbidden":    http.StatusForbidden,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "nope", code)
			}))
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			src, _ := newSource(t, wssrc.Config{URL: "ws" + strings.TrimPrefix(srv.URL, "http")})
			_, errc := run(t, ctx, src)

			err := waitErr(t, errc)
			if !source.IsFatal(err) {
				t.Fatalf("Run = %v, want a fatal error for HTTP %d", err, code)
			}
		})
	}
}

// TestNonAuthHandshakeRejectionIsRetryable: a 500 at the door is the server
// having a bad day, which backoff can fix.
func TestNonAuthHandshakeRejectionIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	_, errc := run(t, ctx, src)

	err := waitErr(t, errc)
	if err == nil {
		t.Fatal("Run = nil, want an error")
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
}

// TestReadLimitEnforced: an oversized message fails the connection rather than
// being buffered.
func TestReadLimitEnforced(t *testing.T) {
	big := strings.Repeat("x", 4096)
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte("small"))
		_ = c.Write(ctx, websocket.MessageText, []byte(big))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL(), ReadLimit: 64})
	out, errc := run(t, ctx, src)

	if got := string(recv(t, out).Body); got != "small" {
		t.Fatalf("first observation = %q, want %q", got, "small")
	}
	err := waitErr(t, errc)
	if err == nil {
		t.Fatal("Run = nil, want an error once the read limit is exceeded")
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
	// The oversized message must never have become an observation.
	for {
		select {
		case obs := <-out:
			if len(obs.Body) > 64 {
				t.Fatalf("observed a %d-byte body past the 64-byte read limit", len(obs.Body))
			}
			continue
		default:
		}
		break
	}
}

func TestDefaultReadLimitAllowsLargeMessages(t *testing.T) {
	big := strings.Repeat("y", 1<<20)
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte(big))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL()})
	out, _ := run(t, ctx, src)

	if got := len(recv(t, out).Body); got != len(big) {
		t.Errorf("body length = %d, want %d under the %d-byte default limit", got, len(big), wssrc.DefaultReadLimit)
	}
}

// TestContextCancelReturnsPromptly: cancelling must tear the connection down
// now, not at the next read.
func TestContextCancelReturnsPromptly(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte("tick"))
		// Then stay silent forever, so only cancellation can end Run.
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	src, _ := newSource(t, wssrc.Config{URL: e.wsURL()})
	out, errc := run(t, ctx, src)
	_ = recv(t, out)

	cancel()
	start := time.Now()
	err := waitErr(t, errc)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("Run took %v to return after cancel, want prompt", elapsed)
	}
	if got := e.conncount(); got != 1 {
		t.Errorf("server saw %d connections, want 1: cancel must not reconnect", got)
	}
}

// TestPingKeepsHealthyStreamAlive drives the liveness loop on the fake clock
// against a server that answers pongs, and shows the stream survives it.
func TestPingKeepsHealthyStreamAlive(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		ctx := context.Background()
		// Reading is what makes coder/websocket answer pings.
		for {
			typ, msg, err := c.Read(ctx)
			if err != nil {
				return
			}
			if err := c.Write(ctx, typ, msg); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, clk := newSource(t, wssrc.Config{
		URL:          e.wsURL(),
		Send:         "sub",
		PingInterval: 30 * time.Second,
	})
	out, errc := run(t, ctx, src)

	// The echo of "sub" proves we are connected before any clock games.
	if got := string(recv(t, out).Body); got != "sub" {
		t.Fatalf("first observation = %q, want the echoed subscribe", got)
	}

	// A pending timer is the ping schedule, registered on the injected
	// clock rather than on wall time.
	clk.BlockUntil(1)

	// Each cycle: fire the interval timer, then wait for two timers to
	// reappear — the ping's own deadline plus the next interval. That pair
	// only shows up once the pong has come back and the loop has gone
	// round again, so it pins "ping sent on schedule and answered" without
	// a sleep.
	for cycle := range 2 {
		clk.Advance(30 * time.Second)
		clk.BlockUntil(2)
		select {
		case err := <-errc:
			t.Fatalf("cycle %d: Run returned %v, want the stream alive", cycle, err)
		default:
		}
	}

	select {
	case err := <-errc:
		t.Fatalf("Run returned %v while pings were being answered", err)
	default:
	}
	if got := e.conncount(); got != 1 {
		t.Errorf("server saw %d connections, want 1: a healthy ping must not reconnect", got)
	}
}

// TestPingTimeoutDropsStream: a peer that never pongs is dead even though the
// socket is open, so the ping deadline must drop it — and the second timeout
// in one Run returns retryably.
func TestPingTimeoutDropsStream(t *testing.T) {
	e := newEndpoint(t, func(t *testing.T, conn int, c *websocket.Conn) {
		_ = c.Write(context.Background(), websocket.MessageText, []byte("tick"))
		// Never read, so our pings are never answered with a pong.
		select {}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, clk := newSource(t, wssrc.Config{
		URL:          e.wsURL(),
		PingInterval: 30 * time.Second,
		PingTimeout:  5 * time.Second,
	})
	out, errc := run(t, ctx, src)

	if got := string(recv(t, out).Body); got != "tick" {
		t.Fatalf("first observation = %q, want %q", got, "tick")
	}

	done := make(chan struct{})
	pumpClock(clk, done)
	defer close(done)

	err := waitErr(t, errc)
	if !errors.Is(err, wssrc.ErrPingTimeout) {
		t.Fatalf("Run = %v, want ErrPingTimeout", err)
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
	if got := e.conncount(); got != 2 {
		t.Errorf("server saw %d connections, want 2: one reconnect before giving up", got)
	}
}

// TestNegativePingIntervalDisablesPinging lets an operator opt out entirely
// without the loop busy-spinning on a zero-length timer.
func TestNegativePingIntervalDisablesPinging(t *testing.T) {
	e := newEndpoint(t, readFirstOrIdle())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, clk := newSource(t, wssrc.Config{URL: e.wsURL(), Send: "sub", PingInterval: -1})
	_, errc := run(t, ctx, src)

	// Give the connection time to settle, then show nothing is scheduled.
	time.Sleep(50 * time.Millisecond)
	if got := clk.Waiters(); got != 0 {
		t.Errorf("clock has %d pending timers, want 0 with pinging disabled", got)
	}
	select {
	case err := <-errc:
		t.Fatalf("Run returned %v, want it still streaming", err)
	default:
	}
}

func readFirstOrIdle() func(*testing.T, int, *websocket.Conn) {
	return func(t *testing.T, _ int, c *websocket.Conn) {
		ctx := context.Background()
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}
}

// TestDialFailureIsRetryable covers an endpoint that is not listening at all.
func TestDialFailureIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.URL
	srv.Close() // nothing is listening on addr any more

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: "ws" + strings.TrimPrefix(addr, "http")})
	_, errc := run(t, ctx, src)

	err := waitErr(t, errc)
	if err == nil {
		t.Fatal("Run = nil, want a connect error")
	}
	if source.IsFatal(err) {
		t.Errorf("Run error %v is fatal, want retryable", err)
	}
}

// TestFakeWSServer exercises the shared testkit double, so wssrc stays usable
// from the harness other packages' tests reach for.
func TestFakeWSServer(t *testing.T) {
	srv := testkit.NewWSServer(t, "greeting")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src, _ := newSource(t, wssrc.Config{URL: srv.WSURL(), Send: "ping-me"})
	out, _ := run(t, ctx, src)

	// The greeting arrives unprompted; the echo proves Send went out.
	first := recv(t, out)
	if string(first.Body) != "greeting" {
		t.Fatalf("first observation = %q, want %q", first.Body, "greeting")
	}
	second := recv(t, out)
	if string(second.Body) != "ping-me" {
		t.Errorf("second observation = %q, want the echoed Send", second.Body)
	}
	if got := srv.Conns(); got != 1 {
		t.Errorf("Conns = %d, want 1", got)
	}
}
