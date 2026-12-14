package ssesrc_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/ssesrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// testTimeout keeps every test well inside the two-second budget: a test that
// has not finished by now is hung, not slow.
const testTimeout = time.Second

func TestNewRejectsBadConfig(t *testing.T) {
	tests := map[string]ssesrc.Config{
		"empty URL":     {},
		"blank URL":     {URL: "   "},
		"no scheme":     {URL: "example.com/events"},
		"wrong scheme":  {URL: "ws://example.com/events"},
		"no host":       {URL: "http:///events"},
		"unparseable":   {URL: "http://%zz"},
		"control chars": {URL: "http://example.com/\x7f"},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ssesrc.New(cfg); err == nil {
				t.Fatal("New = nil error, want a validation error")
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	src := newSource(t, ssesrc.Config{
		URL:        "https://example.com/events",
		Headers:    map[string]string{"Authorization": "Bearer " + ssesrc.TokenPlaceholder},
		TokenValue: "s3cret",
	})
	if got, want := src.Identity(), "sse:https://example.com/events"; got != want {
		t.Errorf("Identity = %q, want %q", got, want)
	}
	if strings.Contains(src.Identity(), "s3cret") {
		t.Error("Identity leaks the token")
	}
}

// TestHeadersCarryTokenButObservationsDoNot pins the substitution convention:
// the secret reaches the wire and nowhere else.
func TestHeadersCarryTokenButObservationsDoNot(t *testing.T) {
	gotHeader := make(chan http.Header, 1)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeader <- r.Header.Clone()
		writeFrames(w, "data: hello\n\n")
	})

	src := newSource(t, ssesrc.Config{
		URL: srv.URL,
		Headers: map[string]string{
			"Authorization":    "Bearer " + ssesrc.TokenPlaceholder,
			"X-Plain":          "static",
			"Last-Event-ID":    "ignored",
			"X-Token-Repeated": ssesrc.TokenPlaceholder + ":" + ssesrc.TokenPlaceholder,
		},
		TokenValue: "s3cret",
	})

	obs := collect(t, src, 1)
	h := <-gotHeader
	if got, want := h.Get("Authorization"), "Bearer s3cret"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	if got, want := h.Get("X-Token-Repeated"), "s3cret:s3cret"; got != want {
		t.Errorf("X-Token-Repeated = %q, want %q", got, want)
	}
	if got := h.Get("X-Plain"); got != "static" {
		t.Errorf("X-Plain = %q, want static", got)
	}
	if got := h.Get("Accept"); got != ssesrc.ContentType {
		t.Errorf("Accept = %q, want %q", got, ssesrc.ContentType)
	}
	// A configured Last-Event-ID must not pre-empt resume bookkeeping.
	if got := h.Get("Last-Event-ID"); got != "" {
		t.Errorf("Last-Event-ID = %q, want empty on the first connect", got)
	}
	for k, v := range obs[0].Meta {
		if strings.Contains(v, "s3cret") {
			t.Errorf("Meta[%q] leaks the token", k)
		}
	}
}

// TestMultiLineDataJoined checks the specification's data rule: repeated data
// fields concatenate with newlines, and the trailing newline is not kept.
func TestMultiLineDataJoined(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w,
			"data: line one\ndata: line two\ndata: line three\n\n",
			"data:no-space\n\n",
			"data\n\n",
			"data: \n\n",
		)
	})
	obs := collect(t, newSource(t, ssesrc.Config{URL: srv.URL}), 4)

	want := []string{"line one\nline two\nline three", "no-space", "", ""}
	for i, w := range want {
		if got := string(obs[i].Body); got != w {
			t.Errorf("obs[%d].Body = %q, want %q", i, got, w)
		}
	}
}

func TestEventTypesAndDefault(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w,
			"event: deploy\ndata: one\n\n",
			"data: two\n\n",
			"event: \ndata: three\n\n",
			"unknown: field\nevent: alert\ndata: four\n\n",
		)
	})
	obs := collect(t, newSource(t, ssesrc.Config{URL: srv.URL}), 4)

	want := []string{"deploy", ssesrc.DefaultEventType, ssesrc.DefaultEventType, "alert"}
	for i, w := range want {
		if got := obs[i].Meta["event_type"]; got != w {
			t.Errorf("obs[%d] event_type = %q, want %q", i, got, w)
		}
	}
	if obs[0].Source != ssesrc.SourceKind {
		t.Errorf("Source = %q, want %q", obs[0].Source, ssesrc.SourceKind)
	}
	if obs[0].Target != srv.URL {
		t.Errorf("Target = %q, want %q", obs[0].Target, srv.URL)
	}
	if obs[0].At.IsZero() {
		t.Error("At is the zero time")
	}
}

// TestCommentsAreKeepalivesOnly proves a comment-only stream produces no
// observations yet still counts as the far end being alive — which is the
// whole point of an SSE keepalive.
func TestCommentsAreKeepalivesOnly(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w, ": keepalive\n", ":\n", ": ping\n")
	})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	out := make(chan source.Observation, 4)
	// The server returns after its comments, so Run ends on a drop: one
	// reconnect, another comment-only stream, then the error.
	if err := src.Run(ctx, out); err == nil {
		t.Fatal("Run = nil, want a drop error for a stream that closed")
	}
	if n := len(out); n != 0 {
		t.Errorf("got %d observations, want 0: comments must not be emitted", n)
	}
	if src.LastLive().IsZero() {
		t.Error("LastLive is zero: comment keepalives must record liveness")
	}
}

// TestIDsAndLastEventIDMeta pins the distinction between an event's own id —
// which the engine dedupes on — and the stream's last event id, which persists
// and must never be borrowed by an event that stated none.
func TestIDsAndLastEventIDMeta(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w,
			"data: anonymous\n\n",
			"id: 7\ndata: seven\n\n",
			"data: after seven\n\n",
			"id: \ndata: cleared\n\n",
		)
	})
	obs := collect(t, newSource(t, ssesrc.Config{URL: srv.URL}), 4)

	wantIDs := []string{"", "7", "", ""}
	wantLast := []string{"", "7", "7", ""}
	for i := range obs {
		if got := obs[i].ID; got != wantIDs[i] {
			t.Errorf("obs[%d].ID = %q, want %q", i, got, wantIDs[i])
		}
		if got := obs[i].Meta["last_event_id"]; got != wantLast[i] {
			t.Errorf("obs[%d] last_event_id = %q, want %q", i, got, wantLast[i])
		}
	}
}

// TestRetryIsRecordedNotSlept is the architectural assertion that the server's
// reconnection hint buys it no sleeping in this package.
func TestRetryIsRecordedNotSlept(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w,
			"data: before\n\n",
			"retry: 30000\ndata: after\n\n",
			"retry: not-a-number\ndata: ignored-retry\n\n",
		)
	})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	start := time.Now()
	obs := collect(t, src, 3)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("took %s: a retry hint must not become a sleep", elapsed)
	}
	if _, ok := obs[0].Meta["retry_ms"]; ok {
		t.Error("retry_ms set before the server advertised one")
	}
	if got := obs[1].Meta["retry_ms"]; got != "30000" {
		t.Errorf("retry_ms = %q, want 30000", got)
	}
	if got := obs[2].Meta["retry_ms"]; got != "30000" {
		t.Errorf("retry_ms = %q, want the last valid value 30000", got)
	}
	if got, want := src.RetryHint(), 30*time.Second; got != want {
		t.Errorf("RetryHint = %s, want %s", got, want)
	}
}

// TestReconnectResumesFromLastEventID is the heart of the package: the server
// is scripted to die mid-stream, then to assert the resume header and replay
// only what came after the acknowledged id. Nothing may be lost or repeated
// across the kill.
func TestReconnectResumesFromLastEventID(t *testing.T) {
	var (
		mu      sync.Mutex
		conns   int
		headers []string
	)
	srv := sseServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		conns++
		n := conns
		headers = append(headers, r.Header.Get("Last-Event-ID"))
		mu.Unlock()

		switch n {
		case 1:
			writeFrames(w, "id: 1\ndata: one\n\n", "id: 2\ndata: two\n\n")
			// Die without a terminator: a killed upstream.
			panic(http.ErrAbortHandler)
		default:
			writeFrames(w, "id: 3\ndata: three\n\n", "id: 4\ndata: four\n\n")
		}
	})

	src := newSource(t, ssesrc.Config{URL: srv.URL})
	obs := collect(t, src, 4)

	var got []string
	for _, o := range obs {
		got = append(got, o.ID+":"+string(o.Body))
	}
	want := []string{"1:one", "2:two", "3:three", "4:four"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("events = %v, want %v (no loss, no duplicates across the kill)", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	if conns < 2 {
		t.Fatalf("server saw %d connections, want at least 2", conns)
	}
	if headers[0] != "" {
		t.Errorf("first connect sent Last-Event-ID %q, want empty", headers[0])
	}
	if headers[1] != "2" {
		t.Errorf("reconnect sent Last-Event-ID %q, want 2", headers[1])
	}
	if got, want := src.LastEventID(), "4"; got != want {
		t.Errorf("LastEventID = %q, want %q", got, want)
	}
}

// TestLastEventIDSurvivesAcrossRuns proves the resume point is Source state
// rather than Run state, which is what makes engine-driven backoff and restart
// resume correctly.
func TestLastEventIDSurvivesAcrossRuns(t *testing.T) {
	var (
		mu      sync.Mutex
		headers []string
	)
	connected := make(chan string, 8)
	var srv *streamServer
	srv = sseServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Last-Event-ID"))
		n := len(headers)
		mu.Unlock()
		connected <- r.Header.Get("Last-Event-ID")
		if n == 1 {
			writeFrames(w, "id: 42\ndata: first run\n\n")
			return
		}
		// Every later connection stays open, so the test, not timing,
		// decides when a Run ends.
		srv.hold(r)
	})

	src := newSource(t, ssesrc.Config{URL: srv.URL})
	if obs := collect(t, src, 1); obs[0].ID != "42" {
		t.Fatalf("ID = %q, want 42", obs[0].ID)
	}
	// The first Run has fully returned, so no further connection can come
	// from it: the next one the server sees belongs to the second Run.
	drain(connected)

	// A second Run is what the engine does after a backoff. It must resume.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, make(chan source.Observation, 1)) }()

	select {
	case got := <-connected:
		if got != "42" {
			t.Errorf("second Run sent Last-Event-ID %q, want 42", got)
		}
	case err := <-done:
		t.Fatalf("Run returned %v before reconnecting", err)
	case <-time.After(testTimeout):
		t.Fatal("second Run never connected")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("Run did not return after cancellation")
	}
}

// drain empties a buffered channel of connections observed so far.
func drain(ch chan string) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// TestReconnectFailureIsReturned pins the no-backoff rule: exactly one
// immediate reconnect, then the error goes to the engine. The testkit server
// repeats its last scripted response, so the reconnect dies the same way.
func TestReconnectFailureIsReturned(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{
		SSE:       []string{"one", "two", "three"},
		KillAfter: 1,
	})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	out := make(chan source.Observation, 8)
	err := src.Run(ctx, out)
	if err == nil {
		t.Fatal("Run = nil, want the reconnect failure returned")
	}
	if source.IsFatal(err) {
		t.Errorf("Run = %v, want a retryable error", err)
	}
	if got := srv.Calls(); got != 2 {
		t.Errorf("server saw %d connections, want exactly 2 (one reconnect, no backoff loop)", got)
	}
	// One frame per connection made it through before each kill.
	if got := len(out); got != 2 {
		t.Errorf("got %d observations, want 2", got)
	}
}

func TestRejectedCredentialsAreFatal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := testkit.NewHTTPServer(t, testkit.Response{Status: status, Body: "nope"})
			err := run(t, newSource(t, ssesrc.Config{URL: srv.URL}))
			if !source.IsFatal(err) {
				t.Fatalf("Run = %v, want a fatal error", err)
			}
			if got := srv.Calls(); got != 1 {
				t.Errorf("server saw %d connections, want 1: a fatal error must not be retried", got)
			}
		})
	}
}

func TestNon2xxIsRetryable(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := testkit.NewHTTPServer(t, testkit.Response{Status: status, Body: "boom"})
			err := run(t, newSource(t, ssesrc.Config{URL: srv.URL}))
			if err == nil || source.IsFatal(err) {
				t.Fatalf("Run = %v, want a retryable error", err)
			}
		})
	}
}

// TestWrongContentTypeIsFatal covers the endpoint that answers 200 with
// something that is not an event stream: no amount of waiting turns JSON into
// SSE.
func TestWrongContentTypeIsFatal(t *testing.T) {
	tests := map[string]string{
		"json":    "application/json",
		"html":    "text/html; charset=utf-8",
		"plain":   "text/plain",
		"missing": "",
	}
	for name, ct := range tests {
		t.Run(name, func(t *testing.T) {
			srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", ct)
				if ct == "" {
					// Defeat net/http's sniffing.
					w.Header()["Content-Type"] = nil
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: nope\n\n"))
			})
			if err := run(t, newSource(t, ssesrc.Config{URL: srv.URL})); !source.IsFatal(err) {
				t.Fatalf("Run = %v, want a fatal error", err)
			}
		})
	}
}

// TestContentTypeParametersAccepted makes sure a charset parameter, which real
// servers do send, is not mistaken for the wrong media type.
func TestContentTypeParametersAccepted(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		flush(w, "data: ok\n\n")
	})
	if obs := collect(t, newSource(t, ssesrc.Config{URL: srv.URL}), 1); string(obs[0].Body) != "ok" {
		t.Errorf("Body = %q, want ok", obs[0].Body)
	}
}

// TestCRLFAndCRLineEndings covers the two line terminators besides LF that the
// specification allows.
func TestCRLFAndCRLineEndings(t *testing.T) {
	srv := sseServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeFrames(w,
			"id: 1\r\ndata: crlf one\r\ndata: crlf two\r\n\r\n",
			"id: 2\rdata: cr only\r\r",
		)
	})
	obs := collect(t, newSource(t, ssesrc.Config{URL: srv.URL}), 2)
	if got, want := string(obs[0].Body), "crlf one\ncrlf two"; got != want {
		t.Errorf("Body = %q, want %q", got, want)
	}
	if got := obs[0].ID; got != "1" {
		t.Errorf("ID = %q, want 1", got)
	}
	if got, want := string(obs[1].Body), "cr only"; got != want {
		t.Errorf("Body = %q, want %q", got, want)
	}
}

// TestContextCancellationStopsPromptly holds the stream open and proves cancel
// ends Run cleanly rather than with an error.
func TestContextCancellationStopsPromptly(t *testing.T) {
	var srv *streamServer
	srv = sseServer(t, func(w http.ResponseWriter, r *http.Request) {
		flush(w, "data: live\n\n")
		srv.hold(r)
	})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan source.Observation, 1)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	select {
	case <-out:
	case <-time.After(testTimeout):
		t.Fatal("no observation before cancellation")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil after cancellation", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Run did not return promptly after cancellation")
	}
}

// TestCancellationDuringEmitReturns covers the other blocking point: a full
// output channel.
func TestCancellationDuringEmitReturns(t *testing.T) {
	var srv *streamServer
	srv = sseServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeFrames(w, "data: one\n\n", "data: two\n\n", "data: three\n\n")
		srv.hold(r)
	})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Unbuffered: the source blocks in its send until the test reads.
	out := make(chan source.Observation)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	select {
	case <-out:
	case <-time.After(testTimeout):
		t.Fatal("no observation received")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("Run did not return while blocked sending")
	}
}

// TestAlreadyCancelledContextDoesNotConnect checks the degenerate case.
func TestAlreadyCancelledContextDoesNotConnect(t *testing.T) {
	srv := testkit.NewHTTPServer(t, testkit.Response{SSE: []string{"one"}})
	src := newSource(t, ssesrc.Config{URL: srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := src.Run(ctx, make(chan source.Observation, 1)); err != nil {
		t.Errorf("Run = %v, want nil for a cancelled context", err)
	}
}

// --- helpers ---

func newSource(t *testing.T, cfg ssesrc.Config) *ssesrc.Source {
	t.Helper()
	src, err := ssesrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return src
}

// streamServer is an httptest server that serves event streams and can be shut
// down even while a handler is deliberately holding a stream open.
type streamServer struct {
	*httptest.Server
	// stop is closed before the server is closed, so a handler parked in
	// hold always returns and Close never deadlocks on it.
	stop chan struct{}
}

// hold keeps a stream open until the client goes away or the test ends, which
// is how a test gets a long-lived stream without a sleep.
func (s *streamServer) hold(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-s.stop:
	}
}

// sseServer starts a server whose handler writes an event stream. The headers
// are set before the handler runs so a handler only has to write frames; a
// handler that wants different headers may overwrite them.
func sseServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *streamServer {
	t.Helper()
	s := &streamServer{stop: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ssesrc.ContentType)
		w.Header().Set("Cache-Control", "no-cache")
		h(w, r)
	}))
	t.Cleanup(func() {
		close(s.stop)
		s.Close()
	})
	return s
}

// writeFrames writes each raw frame and flushes after it, so the client sees
// them as separate chunks rather than one buffered blob.
func writeFrames(w http.ResponseWriter, frames ...string) {
	for _, f := range frames {
		flush(w, f)
	}
}

func flush(w http.ResponseWriter, s string) {
	_, _ = w.Write([]byte(s))
	w.(http.Flusher).Flush()
}

// collect runs src until n observations have arrived, then cancels. It returns
// them in order.
//
// Run sends every observation before it returns, so its return is not by
// itself a shortfall: the closing events of a stream that then ended are
// already sitting in the buffered channel. Racing <-out against <-done would
// pick between two ready cases at random and throw those away, so a return
// drains what is queued and only fails if that is still short of n.
func collect(t *testing.T, src *ssesrc.Source, n int) []source.Observation {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan source.Observation, n)
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, out) }()

	got := make([]source.Observation, 0, n)
	returned := false
	for len(got) < n {
		select {
		case obs := <-out:
			got = append(got, obs)
		case err := <-done:
			returned = true
			for len(got) < n {
				select {
				case obs := <-out:
					got = append(got, obs)
				default:
					t.Fatalf("Run returned %v after %d of %d observations", err, len(got), n)
				}
			}
		case <-time.After(testTimeout):
			t.Fatalf("timed out after %d of %d observations", len(got), n)
		}
	}
	cancel()
	if !returned {
		select {
		case <-done:
		case <-time.After(testTimeout):
			t.Fatal("Run did not return after cancellation")
		}
	}
	return got
}

// run drives src to completion under a bounded context, for the cases where
// the interesting result is the error.
func run(t *testing.T, src *ssesrc.Source) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	return src.Run(ctx, make(chan source.Observation, 8))
}
