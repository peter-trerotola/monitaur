package httpsrc_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/httpsrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// run starts the source in the background and returns the observation channel
// and a func that stops it and reports the error it returned.
func run(t *testing.T, s *httpsrc.Source) (chan source.Observation, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan source.Observation, 8)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after cancellation")
			return nil
		}
	}
	t.Cleanup(func() { cancel() })
	return out, stop
}

// tickBudget bounds the failsafe loops below. The synchronisation itself is
// deterministic — the clock is only advanced once a timer is actually pending —
// so the budget is never consumed on a healthy machine. It is generous for the
// same reason the engine's failsafes are: a loaded CI runner can stall a
// goroutine for seconds, and a timeout there must report a real stall rather
// than scheduler noise.
const tickBudget = 30 * time.Second

// awaitTimer waits until the source has registered at least n timers on the
// test clock, so an Advance cannot land before there is any timer to fire.
// [testkit.Clock.BlockUntil] would be the direct spelling, but it waits on a
// condition variable with no deadline, which turns a source that never arms a
// timer into a whole-suite hang instead of one failed test.
func awaitTimer(t *testing.T, clk *testkit.Clock, n int) {
	t.Helper()
	deadline := time.Now().Add(tickBudget)
	for time.Now().Before(deadline) {
		if clk.Waiters() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("source registered fewer than %d timers within %s", n, tickBudget)
}

// recvTick moves the test clock forward by d and returns the observation the
// resulting poll produces.
//
// The wait-then-advance order is what makes this deterministic: the source
// registers its next timer just after the previous poll returns, so the test
// waits for that timer to exist before firing it, rather than advancing
// repeatedly and hoping one of the nudges lands.
func recvTick(t *testing.T, clk *testkit.Clock, d time.Duration, out <-chan source.Observation) source.Observation {
	t.Helper()
	awaitTimer(t, clk, 1)
	clk.Advance(d)
	select {
	case obs := <-out:
		return obs
	case <-time.After(tickBudget):
		t.Fatalf("no observation emitted within %s of advancing the clock", tickBudget)
		return source.Observation{}
	}
}

func recv(t *testing.T, out <-chan source.Observation) source.Observation {
	t.Helper()
	select {
	case obs := <-out:
		return obs
	case <-time.After(5 * time.Second):
		t.Fatal("no observation emitted")
		return source.Observation{}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	cases := map[string]httpsrc.Config{
		"no URL":           {Interval: time.Second},
		"blank URL":        {URL: "   ", Interval: time.Second},
		"zero interval":    {URL: "http://x"},
		"negative timeout": {URL: "http://x", Interval: time.Second, PerTryTimeout: -time.Second},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := httpsrc.New(cfg); err == nil {
				t.Fatal("New = nil error, want a validation failure")
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	get, err := httpsrc.New(httpsrc.Config{URL: "https://example.com/health", Interval: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if want := "http:https://example.com/health"; get.Identity() != want {
		t.Errorf("Identity = %q, want %q", get.Identity(), want)
	}
	post, err := httpsrc.New(httpsrc.Config{URL: "https://example.com/x", Method: "post", Interval: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if want := "http:POST https://example.com/x"; post.Identity() != want {
		t.Errorf("Identity = %q, want %q", post.Identity(), want)
	}
}

func TestEmitsObservationWithMeta(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{
		Status: http.StatusOK,
		Body:   `{"ok":true}`,
		Header: map[string]string{"Content-Type": "application/json", "ETag": `"v1"`},
	})
	clk := testkit.NewClock(time.Time{})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)

	if obs.Source != httpsrc.SourceKind {
		t.Errorf("Source = %q, want %q", obs.Source, httpsrc.SourceKind)
	}
	if obs.Target != srv.URL {
		t.Errorf("Target = %q, want %q", obs.Target, srv.URL)
	}
	if string(obs.Body) != `{"ok":true}` {
		t.Errorf("Body = %q", obs.Body)
	}
	if obs.ID != `"v1"` {
		t.Errorf("ID = %q, want the ETag", obs.ID)
	}
	if obs.Meta["status"] != "200" {
		t.Errorf("Meta[status] = %q, want 200", obs.Meta["status"])
	}
	if obs.Meta["content_type"] != "application/json" {
		t.Errorf("Meta[content_type] = %q", obs.Meta["content_type"])
	}
	if obs.Meta["etag"] != `"v1"` {
		t.Errorf("Meta[etag] = %q", obs.Meta["etag"])
	}
	if _, err := strconv.Atoi(obs.Meta["duration_ms"]); err != nil {
		t.Errorf("Meta[duration_ms] = %q, want a number", obs.Meta["duration_ms"])
	}
	if obs.At.IsZero() {
		t.Error("At is zero; the clock was not consulted")
	}
	_ = stop()
}

func TestNonSuccessStatusIsAnObservationNotAnError(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{Status: http.StatusInternalServerError, Body: "boom"})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: testkit.NewClock(time.Time{})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)
	if obs.Meta["status"] != "500" {
		t.Errorf("Meta[status] = %q, want 500", obs.Meta["status"])
	}
	if string(obs.Body) != "boom" {
		t.Errorf("Body = %q, want the error page", obs.Body)
	}
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
}

func TestNotModifiedEmitsNothingAndKeepsState(t *testing.T) {
	var ifNoneMatch atomic.Value
	ifNoneMatch.Store("")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n > 1 {
			ifNoneMatch.Store(r.Header.Get("If-None-Match"))
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2026 07:28:00 GMT")
		_, _ = w.Write([]byte("first"))
	}))
	t.Cleanup(srv.Close)

	clk := testkit.NewClock(time.Time{})
	// The per-try timeout rides on the same clock as the interval, so it
	// has to outlast the step the loop below spins the clock by: an
	// advance landing while a request is in flight would otherwise cancel
	// it, turn the poll into a transport error, and stop Run — leaving the
	// loop waiting for a request that will never be made.
	s, err := httpsrc.New(httpsrc.Config{
		URL:           srv.URL,
		Interval:      time.Minute,
		PerTryTimeout: time.Hour,
		Clock:         clk,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	if obs := recv(t, out); string(obs.Body) != "first" {
		t.Fatalf("first Body = %q, want %q", obs.Body, "first")
	}

	// Drive more polls: every one is a 304, so nothing is emitted.
	waitFor(t, func() bool {
		clk.Advance(time.Minute)
		return calls.Load() >= 3
	}, "conditional requests")
	select {
	case obs := <-out:
		t.Fatalf("304 emitted an observation: %+v", obs)
	case <-time.After(100 * time.Millisecond):
	}
	if got := ifNoneMatch.Load().(string); got != `"v1"` {
		t.Errorf("If-None-Match = %q, want %q", got, `"v1"`)
	}
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
}

func TestConditionalRequestSendsIfModifiedSince(t *testing.T) {
	const stamp = "Wed, 21 Oct 2026 07:28:00 GMT"
	var since atomic.Value
	since.Store("")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			since.Store(r.Header.Get("If-Modified-Since"))
		}
		w.Header().Set("Last-Modified", stamp)
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(srv.Close)

	clk := testkit.NewClock(time.Time{})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	recv(t, out)
	recvTick(t, clk, time.Minute, out)
	if got := since.Load().(string); got != stamp {
		t.Errorf("If-Modified-Since = %q, want %q", got, stamp)
	}
	_ = stop()
}

func TestHeaderTokenSubstitutionKeepsSecretOutOfObservations(t *testing.T) {
	const secret = "ghp_supersecrettokenvalue"
	var auth atomic.Value
	auth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		w.Header().Set("ETag", `"e"`)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	s, err := httpsrc.New(httpsrc.Config{
		URL:        srv.URL,
		Interval:   time.Minute,
		Clock:      testkit.NewClock(time.Time{}),
		TokenValue: secret,
		Headers:    map[string]string{"Authorization": "Bearer " + httpsrc.TokenPlaceholder, "X-Plain": "v"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)

	if got := auth.Load().(string); got != "Bearer "+secret {
		t.Errorf("Authorization = %q, want the substituted token", got)
	}
	if strings.Contains(s.Identity(), secret) {
		t.Error("Identity leaks the secret")
	}
	if strings.Contains(obs.Target, secret) || strings.Contains(obs.ID, secret) {
		t.Error("observation Target or ID leaks the secret")
	}
	for k, v := range obs.Meta {
		if strings.Contains(v, secret) {
			t.Errorf("Meta[%s] leaks the secret", k)
		}
	}
	_ = stop()
}

func TestUnauthorizedReresolvesAndSucceeds(t *testing.T) {
	var seen []string
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-mu
		seen = append(seen, r.Header.Get("Authorization"))
		n := len(seen)
		mu <- struct{}{}
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("authorized"))
	}))
	t.Cleanup(srv.Close)

	var reresolves atomic.Int32
	s, err := httpsrc.New(httpsrc.Config{
		URL:        srv.URL,
		Interval:   time.Minute,
		Clock:      testkit.NewClock(time.Time{}),
		TokenValue: "stale",
		Headers:    map[string]string{"Authorization": "Bearer " + httpsrc.TokenPlaceholder},
		Reresolve: func() (string, error) {
			reresolves.Add(1)
			return "fresh", nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)
	if string(obs.Body) != "authorized" {
		t.Errorf("Body = %q, want the retried response", obs.Body)
	}
	if obs.Meta["status"] != "200" {
		t.Errorf("Meta[status] = %q, want 200", obs.Meta["status"])
	}
	if n := reresolves.Load(); n != 1 {
		t.Errorf("re-resolved %d times, want exactly 1", n)
	}
	<-mu
	if len(seen) != 2 || seen[0] != "Bearer stale" || seen[1] != "Bearer fresh" {
		t.Errorf("authorization headers = %q, want stale then fresh", seen)
	}
	mu <- struct{}{}
	_ = stop()
}

func TestRepeatedRejectionIsFatal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := testkit.NewHTTPServer(t, testkit.Response{Status: status, Body: "nope"})
			s, err := httpsrc.New(httpsrc.Config{
				URL:       srv.URL,
				Interval:  time.Minute,
				Clock:     testkit.NewClock(time.Time{}),
				Reresolve: func() (string, error) { return "fresh", nil },
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := s.Run(context.Background(), make(chan source.Observation, 1)); !source.IsFatal(err) {
				t.Fatalf("Run = %v, want a fatal error", err)
			}
			if srv.Calls() != 2 {
				t.Errorf("made %d requests, want 2 (original plus one retry)", srv.Calls())
			}
		})
	}
}

func TestRejectionWithoutReresolveIsFatal(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{Status: http.StatusForbidden})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: testkit.NewClock(time.Time{})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.Run(context.Background(), make(chan source.Observation, 1)); !source.IsFatal(err) {
		t.Fatalf("Run = %v, want a fatal error", err)
	}
	if srv.Calls() != 1 {
		t.Errorf("made %d requests, want 1: there is nothing to re-resolve", srv.Calls())
	}
}

func TestReresolveFailureIsFatal(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{Status: http.StatusUnauthorized})
	want := errors.New("keychain locked")
	s, err := httpsrc.New(httpsrc.Config{
		URL:       srv.URL,
		Interval:  time.Minute,
		Clock:     testkit.NewClock(time.Time{}),
		Reresolve: func() (string, error) { return "", want },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Run(context.Background(), make(chan source.Observation, 1))
	if !source.IsFatal(err) || !errors.Is(err, want) {
		t.Fatalf("Run = %v, want a fatal error wrapping %v", err, want)
	}
}

func TestTransportErrorIsRetryable(t *testing.T) {
	// Bind and immediately release a port, so the address is routable but
	// nothing is listening: a connection refused, not a timeout.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err := httpsrc.New(httpsrc.Config{URL: "http://" + addr, Interval: time.Minute, Clock: testkit.NewClock(time.Time{})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Run(context.Background(), make(chan source.Observation, 1))
	if err == nil {
		t.Fatal("Run = nil, want a transport error")
	}
	if source.IsFatal(err) {
		t.Errorf("Run = %v, want a retryable error", err)
	}
}

func TestPerTryTimeoutAbortsTheRequest(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	clk := testkit.NewClock(time.Time{})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Hour, PerTryTimeout: time.Second, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background(), make(chan source.Observation, 1)) }()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server never saw the request")
	}
	// Firing the per-try timer must abort the in-flight request.
	waitFor(t, func() bool { clk.Advance(time.Second); return true }, "clock advance")
	select {
	case err := <-done:
		if err == nil || source.IsFatal(err) {
			t.Fatalf("Run = %v, want a retryable timeout error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the per-try timeout did not abort the request")
	}
}

func TestDefaultPerTryTimeoutIsCapped(t *testing.T) {
	// A long interval must not mean an unbounded request: the default
	// timeout is min(interval, 30s), so a one-hour poll still gives up.
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	clk := testkit.NewClock(time.Time{})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Hour, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background(), make(chan source.Observation, 1)) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server never saw the request")
	}
	waitFor(t, func() bool { clk.Advance(httpsrc.MaxPerTryTimeout); return true }, "clock advance")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run = nil, want a timeout error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the capped default timeout did not fire")
	}
}

func TestContextCancellationStopsMidRequest(t *testing.T) {
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Hour, Clock: testkit.NewClock(time.Time{})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, make(chan source.Observation, 1)) }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return promptly after cancellation")
	}
}

func TestBodyIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := strings.Repeat("x", 1<<20)
		for range 11 {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: testkit.NewClock(time.Time{})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)
	if len(obs.Body) != httpsrc.BodyLimit {
		t.Errorf("len(Body) = %d, want the %d-byte cap", len(obs.Body), httpsrc.BodyLimit)
	}
	if obs.Meta["body_truncated"] != "true" {
		t.Errorf("Meta[body_truncated] = %q, want true", obs.Meta["body_truncated"])
	}
	_ = stop()
}

func TestPostSendsMethodAndBody(t *testing.T) {
	type got struct {
		method string
		body   string
	}
	seen := make(chan got, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64)
		n, _ := r.Body.Read(b)
		select {
		case seen <- got{r.Method, string(b[:n])}:
		default:
		}
		_, _ = w.Write([]byte("done"))
	}))
	t.Cleanup(srv.Close)

	s, err := httpsrc.New(httpsrc.Config{
		URL:      srv.URL,
		Method:   http.MethodPost,
		Body:     `{"q":1}`,
		Interval: time.Minute,
		Clock:    testkit.NewClock(time.Time{}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	recv(t, out)
	g := <-seen
	if g.method != http.MethodPost || g.body != `{"q":1}` {
		t.Errorf("request = %s %q, want POST with the configured body", g.method, g.body)
	}
	_ = stop()
}

func TestRedirectsAreFollowed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("final"))
	}))
	t.Cleanup(target.Close)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(front.Close)

	s, err := httpsrc.New(httpsrc.Config{URL: front.URL, Interval: time.Minute, Clock: testkit.NewClock(time.Time{}), Client: &http.Client{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	obs := recv(t, out)
	if string(obs.Body) != "final" {
		t.Errorf("Body = %q, want the redirect target's body", obs.Body)
	}
	if obs.Target != front.URL {
		t.Errorf("Target = %q, want the configured URL %q", obs.Target, front.URL)
	}
	_ = stop()
}

func TestInjectedClientCapsRedirects(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 1 {
			return errors.New("too many redirects")
		}
		return nil
	}}
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: testkit.NewClock(time.Time{}), Client: client})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Run(context.Background(), make(chan source.Observation, 1))
	if err == nil || source.IsFatal(err) {
		t.Fatalf("Run = %v, want a retryable redirect error", err)
	}
}

func TestPollsOnTheInjectedClock(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{Body: "tick"})
	clk := testkit.NewClock(time.Time{})
	s, err := httpsrc.New(httpsrc.Config{URL: srv.URL, Interval: time.Minute, Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, stop := run(t, s)
	recv(t, out)
	// No wall-clock time passes, so only the clock can produce the second
	// and third observations.
	recvTick(t, clk, time.Minute, out)
	recvTick(t, clk, time.Minute, out)
	if srv.Calls() < 3 {
		t.Errorf("server saw %d requests, want at least 3", srv.Calls())
	}
	_ = stop()
}

// waitFor polls cond until it holds, failing the test if it never does.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
