package testkit_test

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// TestMain lets [testkit.ExecStub] re-execute this binary as a scripted
// command. Every package that uses the exec stub needs this.
func TestMain(m *testing.M) {
	testkit.RunExecStub()
	os.Exit(m.Run())
}

// TestSampleUsage is the worked example for the whole testkit: each subtest
// exercises one double the way a real source test will.
func TestSampleUsage(t *testing.T) {
	t.Run("scripted HTTP responses", func(t *testing.T) {
		srv := testkit.NewHTTPServer(t,
			testkit.Response{Status: http.StatusServiceUnavailable, Body: `{"status":"starting"}`},
			testkit.Response{Status: http.StatusOK, Body: `{"status":"ready"}`},
		)

		// First poll: not ready. Second: ready. Third and beyond repeat
		// the last scripted response, so a polling source does not need
		// an exactly-sized script.
		for i, want := range []int{
			http.StatusServiceUnavailable, http.StatusOK, http.StatusOK,
		} {
			resp, err := http.Get(srv.URL)
			if err != nil {
				t.Fatalf("poll %d: %v", i, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("poll %d status = %d, want %d", i, resp.StatusCode, want)
			}
		}
		if got := srv.Calls(); got != 3 {
			t.Errorf("Calls = %d, want 3", got)
		}
		if got := len(srv.Requests()); got != 3 {
			t.Errorf("Requests = %d, want 3", got)
		}
	})

	t.Run("SSE stream", func(t *testing.T) {
		srv := testkit.NewHTTPServer(t, testkit.Response{
			SSE: []string{`{"n":1}`, `{"n":2}`, `{"n":3}`},
		})
		frames, err := readSSE(srv.URL)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if want := []string{`{"n":1}`, `{"n":2}`, `{"n":3}`}; !equal(frames, want) {
			t.Errorf("frames = %v, want %v", frames, want)
		}
	})

	t.Run("SSE stream killed mid-flight", func(t *testing.T) {
		// The client sees two frames and then an abrupt disconnect,
		// which is what a source's retry path has to cope with.
		srv := testkit.NewHTTPServer(t, testkit.Response{
			SSE:       []string{`{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`},
			KillAfter: 2,
		})
		frames, err := readSSE(srv.URL)
		if err == nil {
			t.Error("want an error from the truncated stream")
		}
		if want := []string{`{"n":1}`, `{"n":2}`}; !equal(frames, want) {
			t.Errorf("frames before the kill = %v, want %v", frames, want)
		}
	})

	t.Run("websocket echo", func(t *testing.T) {
		srv := testkit.NewWSServer(t, `{"hello":"world"}`)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		conn, resp, err := websocket.Dial(ctx, srv.WSURL(), nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.CloseNow() }()

		// The greeting arrives unprompted.
		_, greeting, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read greeting: %v", err)
		}
		if string(greeting) != `{"hello":"world"}` {
			t.Errorf("greeting = %s", greeting)
		}

		// Anything sent comes straight back.
		if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, echoed, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read echo: %v", err)
		}
		if string(echoed) != "ping" {
			t.Errorf("echo = %s, want ping", echoed)
		}
		if got := srv.Conns(); got != 1 {
			t.Errorf("Conns = %d, want 1", got)
		}
	})

	t.Run("in-process gRPC", func(t *testing.T) {
		srv := testkit.NewGRPCServer(t, func(s *grpc.Server) {
			healthpb.RegisterHealthServer(s, health.NewServer())
		})
		client := healthpb.NewHealthClient(srv.Dial(t))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		resp, err := client.Check(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Errorf("status = %s, want SERVING", resp.GetStatus())
		}
	})

	t.Run("scripted external command", func(t *testing.T) {
		stub := testkit.NewExecStub(t, testkit.ExecScript{
			Stdout:   "deployment succeeded\n",
			Stderr:   "warning: slow\n",
			ExitCode: 3,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		out, err := stub.Command(ctx, "deploy", "--wait").Output()
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) {
			t.Fatalf("err = %v, want an exit error", err)
		}
		if exitErr.ExitCode() != 3 {
			t.Errorf("exit code = %d, want 3", exitErr.ExitCode())
		}
		if string(out) != "deployment succeeded\n" {
			t.Errorf("stdout = %q", out)
		}
	})

	t.Run("manual clock", func(t *testing.T) {
		clk := testkit.NewClock(time.Time{})
		start := clk.Now()

		timer := clk.After(time.Hour)
		select {
		case <-timer:
			t.Fatal("a manual clock must not fire on its own")
		default:
		}

		clk.Advance(59 * time.Minute)
		select {
		case <-timer:
			t.Fatal("timer fired before its deadline")
		default:
		}

		clk.Advance(time.Minute)
		select {
		case fired := <-timer:
			if !fired.Equal(start.Add(time.Hour)) {
				t.Errorf("fired at %s, want %s", fired, start.Add(time.Hour))
			}
		default:
			t.Fatal("timer did not fire at its deadline")
		}
		if clk.Waiters() != 0 {
			t.Errorf("Waiters = %d, want 0 after firing", clk.Waiters())
		}
	})

	t.Run("scripted source", func(t *testing.T) {
		boom := errors.New("connection refused")
		src := &testkit.ScriptedSource{
			Name: "http:example",
			Emit: []source.Observation{{Source: "http", ID: "1"}},
			Errs: []error{boom},
		}
		if src.Identity() != "http:example" {
			t.Errorf("Identity = %q", src.Identity())
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := make(chan source.Observation, 1)

		// The first run emits, then fails as scripted.
		if err := src.Run(ctx, out); !errors.Is(err, boom) {
			t.Errorf("first run = %v, want the scripted error", err)
		}
		if got := <-out; got.ID != "1" {
			t.Errorf("observation = %+v", got)
		}
		if src.Runs() != 1 || src.Emitted() != 1 {
			t.Errorf("Runs = %d, Emitted = %d, want 1 and 1", src.Runs(), src.Emitted())
		}

		// With the script exhausted, later runs block until cancelled.
		done := make(chan error, 1)
		go func() { done <- src.Run(ctx, out) }()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("second run = %v, want context.Canceled", err)
		}
	})
}

// readSSE collects the data frames of a server-sent-events response, returning
// what it got plus any error that ended the stream.
func readSSE(url string) ([]string, error) {
	resp, err := http.Get(url) //nolint:noctx // short-lived test helper
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var frames []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			frames = append(frames, data)
		}
	}
	return frames, scanner.Err()
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
