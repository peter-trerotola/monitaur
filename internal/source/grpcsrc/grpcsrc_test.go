package grpcsrc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/grpcsrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

// recvTimeout bounds every wait in these tests, so a hung source fails the
// test rather than the whole package.
const recvTimeout = time.Second

// run is a source executing in the background with its output and result
// collected.
type run struct {
	out    chan source.Observation
	done   chan error
	cancel context.CancelFunc
	// ended records that the test already collected Run's result, so the
	// cleanup does not wait for a second one. result holds that collected
	// value for whoever asks next.
	ended  bool
	result error
}

// start runs s until the test ends or [run.stop] is called.
func start(t *testing.T, s *grpcsrc.Source) *run {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{out: make(chan source.Observation, 16), done: make(chan error, 1), cancel: cancel}
	go func() { r.done <- s.Run(ctx, r.out) }()
	t.Cleanup(func() {
		cancel()
		if r.ended {
			return
		}
		select {
		case <-r.done:
		case <-time.After(recvTimeout):
			t.Errorf("Run did not return after cancellation")
		}
	})
	return r
}

// next waits for one observation.
//
// Observations already buffered always win over Run's result. A source that
// finishes before the test has consumed its output leaves both channels ready
// at once, and a plain select over the two picks between them at random, so
// reading them in one select would discard emitted observations whenever the
// source outran the test.
func (r *run) next(t *testing.T) source.Observation {
	t.Helper()
	if obs, ok := r.buffered(); ok {
		return obs
	}
	select {
	case obs := <-r.out:
		return obs
	case err := <-r.done:
		r.ended, r.result = true, err
		// Run may have emitted and finished between the check above
		// and this receive, so the buffer gets the last word.
		if obs, ok := r.buffered(); ok {
			return obs
		}
		t.Fatalf("Run returned %v before emitting an observation", err)
		return source.Observation{}
	case <-time.After(recvTimeout):
		t.Fatalf("timed out waiting for an observation")
		return source.Observation{}
	}
}

// buffered takes one already-emitted observation without blocking.
func (r *run) buffered() (source.Observation, bool) {
	select {
	case obs := <-r.out:
		return obs, true
	default:
		return source.Observation{}, false
	}
}

// wait returns the error Run finished with.
func (r *run) wait(t *testing.T) error {
	t.Helper()
	if r.ended {
		// Already collected, by next() racing Run to the finish.
		return r.result
	}
	select {
	case err := <-r.done:
		r.ended, r.result = true, err
		return err
	case <-time.After(recvTimeout):
		t.Fatalf("timed out waiting for Run to return")
		return nil
	}
}

// stop cancels the run and reports what it returned.
func (r *run) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	return r.wait(t)
}

// drain collects the observations buffered so far without blocking.
func (r *run) drain() []source.Observation {
	var got []source.Observation
	for {
		select {
		case obs := <-r.out:
			got = append(got, obs)
		default:
			return got
		}
	}
}

// base returns a config pointing at h, resolving through the descriptor-set
// file, which the individual tests then adjust.
func base(t *testing.T, h *harness) grpcsrc.Config {
	t.Helper()
	return grpcsrc.Config{
		Addr:        "testsvc.invalid:443",
		Proto:       writeDescriptorSet(t),
		Interval:    time.Minute,
		Clock:       testkit.NewClock(time.Time{}),
		DialTarget:  dialTarget,
		DialOptions: h.opts,
	}
}

func TestParseMethod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, svc, meth string
		wantErr             bool
	}{
		{name: "qualified", in: "pkg.Service/Method", svc: "pkg.Service", meth: "Method"},
		{name: "leading slash", in: "/pkg.Service/Method", svc: "pkg.Service", meth: "Method"},
		{name: "deep package", in: "a.b.c.Svc/Do", svc: "a.b.c.Svc", meth: "Do"},
		{name: "empty", in: "", wantErr: true},
		{name: "no slash", in: "pkg.Service.Method", wantErr: true},
		{name: "no method", in: "pkg.Service/", wantErr: true},
		{name: "no service", in: "/Method", wantErr: true},
		{name: "three parts", in: "pkg.Service/Method/Extra", wantErr: true},
		{name: "bad service name", in: "pkg..Service/Method", wantErr: true},
		{name: "bad method name", in: "pkg.Service/a.b", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, meth, err := grpcsrc.ParseMethod(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseMethod(%q) = %q, %q; want error", tc.in, svc, meth)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMethod(%q): %v", tc.in, err)
			}
			if svc != tc.svc || meth != tc.meth {
				t.Errorf("ParseMethod(%q) = %q, %q; want %q, %q", tc.in, svc, meth, tc.svc, tc.meth)
			}
		})
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	ok := grpcsrc.Config{Addr: "h:1", Method: testSvc + "/Unary", Proto: "x.pb", Interval: time.Second}
	tests := []struct {
		name  string
		mutar func(*grpcsrc.Config)
		want  string
	}{
		{name: "valid", mutar: func(*grpcsrc.Config) {}},
		{name: "stream needs no interval", mutar: func(c *grpcsrc.Config) { c.Mode = grpcsrc.ModeStream; c.Interval = 0 }},
		{name: "reflection instead of proto", mutar: func(c *grpcsrc.Config) { c.Proto = ""; c.UseReflection = true }},
		{name: "no addr", mutar: func(c *grpcsrc.Config) { c.Addr = " " }, want: "Addr is required"},
		{name: "no method", mutar: func(c *grpcsrc.Config) { c.Method = "" }, want: "Method is required"},
		{name: "bad method", mutar: func(c *grpcsrc.Config) { c.Method = "nope" }, want: "pkg.Service/Method"},
		{name: "bad mode", mutar: func(c *grpcsrc.Config) { c.Mode = "sometimes" }, want: "unknown Mode"},
		{name: "no interval", mutar: func(c *grpcsrc.Config) { c.Interval = 0 }, want: "Interval must be positive"},
		{name: "no descriptors", mutar: func(c *grpcsrc.Config) { c.Proto = "" }, want: "one of Proto or UseReflection"},
		{name: "both descriptors", mutar: func(c *grpcsrc.Config) { c.UseReflection = true }, want: "mutually exclusive"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := ok
			tc.mutar(&cfg)
			s, err := grpcsrc.New(cfg)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("New: unexpected error %v", err)
			case tc.want == "":
				if s == nil {
					t.Fatal("New returned no source and no error")
				}
			case err == nil:
				t.Fatalf("New: want error containing %q, got none", tc.want)
			case !strings.Contains(err.Error(), tc.want):
				t.Errorf("New error = %q; want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	s, err := grpcsrc.New(grpcsrc.Config{
		Addr: "api.example.com:443", Method: testSvc + "/Unary",
		Proto: "x.pb", Interval: time.Second, TokenValue: "s3cret",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	want := "grpc:api.example.com:443/" + testSvc + "/Unary"
	if got := s.Identity(); got != want {
		t.Errorf("Identity() = %q; want %q", got, want)
	}
	if strings.Contains(s.Identity(), "s3cret") {
		t.Error("Identity() leaked the credential")
	}
}

// TestPollEmitsPerTick covers the poll path and, with it, resolution from a
// descriptor-set file.
func TestPollEmitsPerTick(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 0)
	clk := testkit.NewClock(time.Time{})
	cfg := base(t, h)
	cfg.Method = testSvc + "/Unary"
	cfg.Mode = grpcsrc.ModePoll
	cfg.Clock = clk
	cfg.Interval = 30 * time.Second
	cfg.RequestJSON = `{"name":"montitaur"}`

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r := start(t, s)

	first := r.next(t)
	if first.Source != grpcsrc.SourceKind {
		t.Errorf("Source = %q; want %q", first.Source, grpcsrc.SourceKind)
	}
	if want := "testsvc.invalid:443/" + testSvc + "/Unary"; first.Target != want {
		t.Errorf("Target = %q; want %q", first.Target, want)
	}
	if !bodyIs(t, first.Body, `{"text":"pong","n":1}`) {
		t.Errorf("Body = %s; want the first response", first.Body)
	}
	if got := first.Meta["method"]; got != testSvc+"/Unary" {
		t.Errorf("Meta[method] = %q; want %q", got, testSvc+"/Unary")
	}
	if _, ok := first.Meta["duration_ms"]; !ok {
		t.Errorf("Meta has no duration_ms: %v", first.Meta)
	}
	if first.ID != "" {
		t.Errorf("ID = %q; want empty, dedupe is not this package's job", first.ID)
	}

	// One tick, one observation: nothing is emitted until the clock moves.
	clk.BlockUntil(1)
	clk.Advance(30 * time.Second)
	if second := r.next(t); !bodyIs(t, second.Body, `{"text":"pong","n":2}`) {
		t.Errorf("second Body = %s; want n:2", second.Body)
	}

	if err := r.stop(t); !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v; want context.Canceled", err)
	}
}

// TestStreamEmitsPerMessage covers the stream path and the single reconnect:
// a two-message stream that ends is reopened exactly once, so four
// observations arrive before the retryable error.
func TestStreamEmitsPerMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 2)
	cfg := base(t, h)
	cfg.Method = testSvc + "/Stream"
	cfg.Mode = grpcsrc.ModeStream

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r := start(t, s)

	for i, want := range []string{"0", "1", "0", "1"} {
		obs := r.next(t)
		if got := obs.Meta["msg_index"]; got != want {
			t.Errorf("observation %d Meta[msg_index] = %q; want %q", i, got, want)
		}
		if got := obs.Meta["method"]; got != testSvc+"/Stream" {
			t.Errorf("observation %d Meta[method] = %q", i, got)
		}
		// The zero value of n is absent from proto3 JSON, as it should be.
		exp := `{"text":"tick","n":` + want + `}`
		if want == "0" {
			exp = `{"text":"tick"}`
		}
		if !bodyIs(t, obs.Body, exp) {
			t.Errorf("observation %d Body = %s; want %s", i, obs.Body, exp)
		}
	}

	err = r.wait(t)
	if !errors.Is(err, grpcsrc.ErrStreamEnded) {
		t.Fatalf("Run returned %v; want ErrStreamEnded", err)
	}
	if source.IsFatal(err) {
		t.Error("a stream that ended is retryable, not fatal")
	}
}

// TestReflectionResolution resolves the method from the server's own
// reflection service rather than a descriptor file.
func TestReflectionResolution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method string
		wantIndex    bool
	}{
		{name: "unary", method: "Unary"},
		{name: "server streaming", method: "Stream", wantIndex: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 1)
			cfg := base(t, h)
			cfg.Proto = ""
			cfg.UseReflection = true
			cfg.Method = testSvc + "/" + tc.method

			s, err := grpcsrc.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			r := start(t, s)
			obs := r.next(t)
			if _, ok := obs.Meta["msg_index"]; ok != tc.wantIndex {
				t.Errorf("Meta[msg_index] present = %v; want %v (meta %v)", ok, tc.wantIndex, obs.Meta)
			}
			if len(obs.Body) == 0 {
				t.Error("Body is empty")
			}
		})
	}
}

// TestAutoMode checks that auto streams a streaming method and polls a unary
// one, without being told which it is.
func TestAutoMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, wantMeta string
	}{
		{name: "streaming method streams", method: "Stream", wantMeta: "msg_index"},
		{name: "unary method polls", method: "Unary", wantMeta: "duration_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 1)
			cfg := base(t, h)
			cfg.Method = testSvc + "/" + tc.method
			cfg.Mode = grpcsrc.ModeAuto

			s, err := grpcsrc.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			obs := start(t, s).next(t)
			if _, ok := obs.Meta[tc.wantMeta]; !ok {
				t.Errorf("Meta = %v; want a %s key", obs.Meta, tc.wantMeta)
			}
		})
	}
}

// TestModeMismatchFatal rejects a mode the method cannot satisfy.
func TestModeMismatchFatal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method string
		mode         grpcsrc.Mode
		want         string
	}{
		{name: "bidi", method: "Bidi", mode: grpcsrc.ModeAuto, want: "client/bidi streaming not supported"},
		{name: "bidi in stream mode", method: "Bidi", mode: grpcsrc.ModeStream, want: "client/bidi streaming not supported"},
		{name: "stream mode on unary", method: "Unary", mode: grpcsrc.ModeStream, want: "needs a server-streaming method"},
		{name: "poll mode on stream", method: "Stream", mode: grpcsrc.ModePoll, want: "needs a unary method"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 1)
			cfg := base(t, h)
			cfg.Method = testSvc + "/" + tc.method
			cfg.Mode = tc.mode

			s, err := grpcsrc.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = start(t, s).wait(t)
			if !source.IsFatal(err) {
				t.Fatalf("Run returned %v; want a fatal error", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Run error = %q; want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestUnavailableRetryable keeps a server that says "come back later"
// retryable: the engine, not this package, decides how long to wait.
func TestUnavailableRetryable(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 0)
	cfg := base(t, h)
	cfg.Method = testSvc + "/Flaky"
	cfg.Mode = grpcsrc.ModePoll

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = start(t, s).wait(t)
	if err == nil {
		t.Fatal("Run returned nil; want a retryable error")
	}
	if source.IsFatal(err) {
		t.Errorf("Run returned fatal %v; Unavailable is retryable", err)
	}
	if !strings.Contains(err.Error(), "Unavailable") {
		t.Errorf("Run error = %q; want it to mention Unavailable", err)
	}
}

// TestUnreachableServerRetryable covers the resolution path against a server
// that is simply not there: a configuration that may yet work.
func TestUnreachableServerRetryable(t *testing.T) {
	t.Parallel()
	cfg := grpcsrc.Config{
		Addr:          "127.0.0.1:1",
		Method:        testSvc + "/Unary",
		UseReflection: true,
		Interval:      time.Minute,
		Clock:         testkit.NewClock(time.Time{}),
	}
	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = start(t, s).wait(t)
	if err == nil {
		t.Fatal("Run returned nil; want a retryable error")
	}
	if source.IsFatal(err) {
		t.Errorf("Run returned fatal %v; an unreachable server is retryable", err)
	}
}

// TestAuthReresolve covers the rotated-credential path in all three of its
// outcomes.
func TestAuthReresolve(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		reresolve func() (string, error)
		wantFatal bool
		wantAuths []string
	}{
		{
			name:      "rotation accepted",
			reresolve: func() (string, error) { return goodToken, nil },
			wantAuths: []string{"Bearer stale", "Bearer " + goodToken},
		},
		{
			name:      "still rejected is fatal",
			reresolve: func() (string, error) { return "also-stale", nil },
			wantFatal: true,
			wantAuths: []string{"Bearer stale", "Bearer also-stale"},
		},
		{
			name:      "no reresolver is fatal",
			wantFatal: true,
			wantAuths: []string{"Bearer stale"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 0)
			cfg := base(t, h)
			cfg.Method = testSvc + "/Guarded"
			cfg.Mode = grpcsrc.ModePoll
			cfg.TokenValue = "stale"
			cfg.Reresolve = tc.reresolve

			s, err := grpcsrc.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			r := start(t, s)

			if tc.wantFatal {
				err = r.wait(t)
				if !source.IsFatal(err) {
					t.Fatalf("Run returned %v; want a fatal error", err)
				}
				if !strings.Contains(err.Error(), "credentials rejected") {
					t.Errorf("Run error = %q; want it to mention rejected credentials", err)
				}
			} else if got := string(r.next(t).Body); !strings.Contains(got, "welcome") {
				t.Errorf("Body = %s; want the guarded response", got)
			}

			if got := h.srv.Auths(); !equalStrings(got, tc.wantAuths) {
				t.Errorf("server saw credentials %q; want %q", got, tc.wantAuths)
			}
		})
	}
}

// TestBearerTokenOnTheWireOnly asserts the token reaches the server as
// metadata and appears nowhere a log line or dedupe key could pick it up.
func TestBearerTokenOnTheWireOnly(t *testing.T) {
	t.Parallel()
	const token = "sup3r-s3cret"
	h := newHarness(t, 0)
	cfg := base(t, h)
	cfg.Method = testSvc + "/Unary"
	cfg.Mode = grpcsrc.ModePoll
	cfg.TokenValue = token

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	obs := start(t, s).next(t)

	if got := h.srv.Auths(); len(got) != 1 || got[0] != "Bearer "+token {
		t.Errorf("server saw credentials %q; want one %q", got, "Bearer "+token)
	}
	if strings.Contains(s.Identity(), token) || strings.Contains(obs.Target, token) || strings.Contains(obs.ID, token) {
		t.Error("the credential leaked into the identity, target or id")
	}
	for k, v := range obs.Meta {
		if strings.Contains(v, token) {
			t.Errorf("the credential leaked into Meta[%q]", k)
		}
	}
}

// TestResolutionFatal covers the descriptor problems no retry can fix.
func TestResolutionFatal(t *testing.T) {
	t.Parallel()
	garbage := filepath.Join(t.TempDir(), "garbage.pb")
	if err := os.WriteFile(garbage, []byte("this is not a descriptor set at all"), 0o600); err != nil {
		t.Fatalf("write garbage: %v", err)
	}

	tests := []struct {
		name  string
		mutar func(*grpcsrc.Config)
		want  string
	}{
		{
			name:  "missing file",
			mutar: func(c *grpcsrc.Config) { c.Proto = filepath.Join(t.TempDir(), "absent.pb") },
			want:  "read descriptor set",
		},
		{
			name:  "not a descriptor set",
			mutar: func(c *grpcsrc.Config) { c.Proto = garbage },
			want:  "is not a FileDescriptorSet",
		},
		{
			name:  "unknown method",
			mutar: func(c *grpcsrc.Config) { c.Method = testSvc + "/Nonexistent" },
			want:  "not found in descriptors",
		},
		{
			name:  "unknown service over reflection",
			mutar: func(c *grpcsrc.Config) { c.Proto = ""; c.UseReflection = true; c.Method = "other.Svc/Do" },
			want:  "reflection",
		},
		{
			name:  "request does not fit",
			mutar: func(c *grpcsrc.Config) { c.RequestJSON = `{"nope":1}` },
			want:  "RequestJSON does not fit",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 0)
			cfg := base(t, h)
			cfg.Method = testSvc + "/Unary"
			cfg.Mode = grpcsrc.ModePoll
			tc.mutar(&cfg)

			s, err := grpcsrc.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = start(t, s).wait(t)
			if !source.IsFatal(err) {
				t.Fatalf("Run returned %v; want a fatal error", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Run error = %q; want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestCancelDuringStream stops a live stream and expects the context's error,
// not a retryable failure.
func TestCancelDuringStream(t *testing.T) {
	t.Parallel()
	// A long stream the test cancels part-way through.
	h := newHarness(t, 500)
	cfg := base(t, h)
	cfg.Method = testSvc + "/Stream"
	cfg.Mode = grpcsrc.ModeStream

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r := start(t, s)
	r.next(t)

	err = r.stop(t)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v; want context.Canceled", err)
	}
	if source.IsFatal(err) {
		t.Error("cancellation is not a fatal source error")
	}
	// Nothing is emitted after Run returns, so draining is safe.
	for _, obs := range r.drain() {
		if obs.Source != grpcsrc.SourceKind {
			t.Errorf("unexpected observation %+v", obs)
		}
	}
}

// TestDialOptionsRequired documents that the bufconn plumbing the other tests
// rely on is configuration, not a special case in the source.
func TestDialOptionsRequired(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 0)
	cfg := base(t, h)
	cfg.Method = testSvc + "/Unary"
	cfg.Mode = grpcsrc.ModePoll
	cfg.DialOptions = append([]grpc.DialOption(nil), cfg.DialOptions...)

	s, err := grpcsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := start(t, s).next(t).Source; got != grpcsrc.SourceKind {
		t.Errorf("Source = %q; want %q", got, grpcsrc.SourceKind)
	}
}

// bodyIs reports whether an observation body is the given JSON. protojson
// deliberately varies its whitespace, so bodies are compared as values.
func bodyIs(t *testing.T, body []byte, want string) bool {
	t.Helper()
	var got, exp any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body %s is not JSON: %v", body, err)
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatalf("want %s is not JSON: %v", want, err)
	}
	return fmt.Sprint(got) == fmt.Sprint(exp)
}

// equalStrings compares two string slices, treating nil and empty as equal.
func equalStrings(a, b []string) bool {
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
