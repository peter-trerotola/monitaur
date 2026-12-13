package webhooksrc_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/source"
	"github.com/peter-trerotola/monitaurus/internal/source/webhooksrc"
)

// testTimeout keeps every test well inside the suite's budget: a test that has
// not finished by now is hung, not slow.
const testTimeout = 2 * time.Second

func TestNewRejectsAnUnparseableListenAddressAndARelativePath(t *testing.T) {
	tests := map[string]webhooksrc.Config{
		"no port":        {Listen: "127.0.0.1"},
		"garbage":        {Listen: "::::"},
		"relative path":  {Path: "hook"},
		"empty-ish path": {Path: "   relative"},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := webhooksrc.New(cfg); err == nil {
				t.Fatal("New = nil error, want a validation error")
			}
		})
	}

	// The zero Config is valid: the defaults are a loopback listener on an
	// ephemeral port at /hook.
	src, err := webhooksrc.New(webhooksrc.Config{})
	if err != nil {
		t.Fatalf("New(zero) = %v, want nil", err)
	}
	if got, want := src.Identity(), "webhook:"+webhooksrc.DefaultListen+webhooksrc.DefaultPath; got != want {
		t.Errorf("Identity = %q, want %q", got, want)
	}
	// New must not have bound anything, so there is no address yet.
	if got := src.Addr(); got != "" {
		t.Errorf("Addr before Run = %q, want empty", got)
	}
}

func TestRunAnnouncesTheBoundAddressSoPortZeroIsUsable(t *testing.T) {
	h := start(t, webhooksrc.Config{})

	if h.addr == "" {
		t.Fatal("no address was announced")
	}
	if _, port, err := net.SplitHostPort(h.addr); err != nil || port == "0" {
		t.Fatalf("announced address %q is not a real bound address (err=%v)", h.addr, err)
	}
	if got := h.src.Addr(); got != h.addr {
		t.Errorf("Addr = %q, want the announced %q", got, h.addr)
	}
	// The announcement has to name the path too, or the caller still does
	// not know where to POST.
	if want := h.addr + webhooksrc.DefaultPath; !strings.Contains(h.firstLine(), want) {
		t.Errorf("announcement %q does not contain %q", h.firstLine(), want)
	}
}

func TestEachPostBecomesOneObservationCarryingHeadersAsMeta(t *testing.T) {
	h := start(t, webhooksrc.Config{})

	for i := range 2 {
		resp := h.post(t, strings.NewReader(fmt.Sprintf("payload-%d", i)), func(r *http.Request) {
			r.Header.Set("X-Event-Type", "push")
			r.Header.Add("X-Repeated", "one")
			r.Header.Add("X-Repeated", "two")
		})
		if resp != http.StatusOK {
			t.Fatalf("POST = %d, want 200", resp)
		}
	}

	for i := range 2 {
		obs := h.next(t)
		if got, want := obs.Source, webhooksrc.SourceKind; got != want {
			t.Errorf("Source = %q, want %q", got, want)
		}
		if got, want := obs.Target, webhooksrc.DefaultPath; got != want {
			t.Errorf("Target = %q, want %q", got, want)
		}
		if got, want := string(obs.Body), fmt.Sprintf("payload-%d", i); got != want {
			t.Errorf("Body = %q, want %q", got, want)
		}
		if obs.At.IsZero() {
			t.Error("At is the zero time, want a clock stamp")
		}
		if got, want := obs.Meta["X-Event-Type"], "push"; got != want {
			t.Errorf("Meta[X-Event-Type] = %q, want %q", got, want)
		}
		// Repeated header values are joined, so a matcher sees one
		// string per header name.
		if got, want := obs.Meta["X-Repeated"], "one, two"; got != want {
			t.Errorf("Meta[X-Repeated] = %q, want %q", got, want)
		}
		if got, want := obs.Meta["method"], http.MethodPost; got != want {
			t.Errorf("Meta[method] = %q, want %q", got, want)
		}
		if got, want := obs.Meta["path"], webhooksrc.DefaultPath; got != want {
			t.Errorf("Meta[path] = %q, want %q", got, want)
		}
		if obs.Meta["remote_addr"] == "" {
			t.Error("Meta[remote_addr] is empty")
		}
	}
}

// TestTheResponseIsWrittenBeforeTheObservationIsConsumed pins the promise that
// makes this safe to point a real webhook sender at: the 200 does not wait on
// the engine. Nothing reads the out channel here until after the response has
// been received.
func TestTheResponseIsWrittenBeforeTheObservationIsConsumed(t *testing.T) {
	h := start(t, webhooksrc.Config{})

	if got := h.post(t, strings.NewReader("hello"), nil); got != http.StatusOK {
		t.Fatalf("POST = %d, want 200 with no reader on the channel", got)
	}
	// Only now does anything consume it — and it is still delivered.
	if got, want := string(h.next(t).Body), "hello"; got != want {
		t.Errorf("Body = %q, want %q", got, want)
	}
}

func TestAGoodSignatureMatchesAndABadOneIsAnnouncedInsteadOfMatched(t *testing.T) {
	const secret = "s3cret"
	h := start(t, webhooksrc.Config{HMACSecret: secret})

	body := "signed-payload"
	if got := h.post(t, strings.NewReader(body), sign(secret, body, webhooksrc.DefaultHMACHeader)); got != http.StatusOK {
		t.Fatalf("signed POST = %d, want 200", got)
	}
	if got, want := string(h.next(t).Body), body; got != want {
		t.Errorf("Body = %q, want %q", got, want)
	}

	// A wrong signature, and a missing one, are both 401 and neither is an
	// observation.
	wrong := func(r *http.Request) {
		r.Header.Set(webhooksrc.DefaultHMACHeader, webhooksrc.SignaturePrefix+strings.Repeat("ab", 32))
	}
	for name, mutate := range map[string]func(*http.Request){"wrong": wrong, "missing": nil} {
		t.Run(name, func(t *testing.T) {
			if got := h.post(t, strings.NewReader(body), mutate); got != http.StatusUnauthorized {
				t.Errorf("%s-signature POST = %d, want 401", name, got)
			}
		})
	}
	h.expectNoObservation(t)
	if !h.sawLine("signature did not verify") {
		t.Errorf("no rejection was announced; lines: %v", h.lines())
	}
}

// TestABareHexSignatureIsAccepted covers senders that omit the "sha256="
// scheme marker: the prefix is a label, not part of the proof.
func TestABareHexSignatureIsAccepted(t *testing.T) {
	const secret = "s3cret"
	h := start(t, webhooksrc.Config{HMACSecret: secret})

	body := "bare-hex"
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	digest := hex.EncodeToString(mac.Sum(nil))

	got := h.post(t, strings.NewReader(body), func(r *http.Request) {
		r.Header.Set(webhooksrc.DefaultHMACHeader, digest)
	})
	if got != http.StatusOK {
		t.Fatalf("bare-hex POST = %d, want 200", got)
	}
	if got, want := string(h.next(t).Body), body; got != want {
		t.Errorf("Body = %q, want %q", got, want)
	}
}

func TestAnotherPathIs404AndANonPostIs405(t *testing.T) {
	h := start(t, webhooksrc.Config{Path: "/custom"})

	if got := h.do(t, http.MethodPost, "/elsewhere", nil, nil); got != http.StatusNotFound {
		t.Errorf("POST /elsewhere = %d, want 404", got)
	}
	if got := h.do(t, http.MethodGet, "/custom", nil, nil); got != http.StatusMethodNotAllowed {
		t.Errorf("GET /custom = %d, want 405", got)
	}
	h.expectNoObservation(t)
	if !h.sawLine("/elsewhere") || !h.sawLine("GET") {
		t.Errorf("both rejections should be announced; lines: %v", h.lines())
	}
}

func TestIdentityAndAnnouncementsNeverContainTheSecret(t *testing.T) {
	const secret = "top-secret-value"
	h := start(t, webhooksrc.Config{HMACSecret: secret, Path: "/hook"})

	// Provoke every announcement path: a bad signature, a bad path and a
	// bad method.
	h.post(t, strings.NewReader("x"), nil)
	h.do(t, http.MethodPost, "/nope", nil, nil)
	h.do(t, http.MethodGet, "/hook", nil, nil)

	if strings.Contains(h.src.Identity(), secret) {
		t.Error("Identity leaks the secret")
	}
	for _, line := range h.lines() {
		if strings.Contains(line, secret) {
			t.Errorf("announced line leaks the secret: %q", line)
		}
		// The expected digest is as good as the secret for an attacker
		// replaying one body, so it must not be announced either.
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte("x"))
		if strings.Contains(line, hex.EncodeToString(mac.Sum(nil))) {
			t.Errorf("announced line leaks the expected digest: %q", line)
		}
	}
}

func TestRunReturnsNilOnContextCancellation(t *testing.T) {
	src, err := webhooksrc.New(webhooksrc.Config{})
	if err != nil {
		t.Fatalf("New = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	bound := make(chan struct{})
	done := make(chan error, 1)
	var once sync.Once
	go func() {
		done <- src.Run(ctx, make(chan source.Observation))
	}()
	// Wait for the bind rather than sleeping: Addr is the signal.
	go func() {
		for src.Addr() == "" {
			time.Sleep(time.Millisecond)
		}
		once.Do(func() { close(bound) })
	}()
	select {
	case <-bound:
	case <-time.After(testTimeout):
		t.Fatal("Run never bound")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run after cancellation = %v, want nil", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Run did not return after cancellation")
	}
}

// TestABindFailureIsFatal holds a port, then asks the source for the same one:
// no backoff frees a port someone else holds, so the engine must stop rather
// than retry.
func TestABindFailureIsFatal(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen = %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })

	src, err := webhooksrc.New(webhooksrc.Config{Listen: held.Addr().String()})
	if err != nil {
		t.Fatalf("New = %v", err)
	}
	err = src.Run(context.Background(), make(chan source.Observation))
	if err == nil {
		t.Fatal("Run on a taken port = nil, want an error")
	}
	if !source.IsFatal(err) {
		t.Errorf("Run error %v is not fatal, want source.IsFatal", err)
	}
}

// harness runs one source and gives a test a client, the observation channel
// and the announced lines.
type harness struct {
	src  *webhooksrc.Source
	addr string
	out  chan source.Observation
	cl   *http.Client

	mu    sync.Mutex
	saidf []string
}

// start builds the source from cfg, runs it in a goroutine, and returns once
// the bound address has been announced — a channel handshake, not a sleep.
func start(t *testing.T, cfg webhooksrc.Config) *harness {
	t.Helper()

	h := &harness{
		out: make(chan source.Observation, 8),
		cl:  &http.Client{Timeout: testTimeout},
	}
	announced := make(chan string, 1)
	cfg.Announce = func(line string) {
		// The handler announces from many goroutines at once, so the
		// test's own bookkeeping has to be guarded too.
		h.mu.Lock()
		h.saidf = append(h.saidf, line)
		n := len(h.saidf)
		h.mu.Unlock()
		if n == 1 {
			announced <- line
		}
	}

	src, err := webhooksrc.New(cfg)
	if err != nil {
		t.Fatalf("New = %v", err)
	}
	h.src = src

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- src.Run(ctx, h.out) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
		case <-time.After(testTimeout):
			t.Error("Run did not return after cancellation")
		}
	})

	select {
	case <-announced:
	case err := <-done:
		t.Fatalf("Run returned before announcing: %v", err)
	case <-time.After(testTimeout):
		t.Fatal("the bound address was never announced")
	}
	h.addr = src.Addr()
	return h
}

// post sends a POST to the configured path and returns the status code.
func (h *harness) post(t *testing.T, body *strings.Reader, mutate func(*http.Request)) int {
	t.Helper()
	return h.do(t, http.MethodPost, h.pathOf(t), body, mutate)
}

// pathOf recovers the configured path from the identity, so a test does not
// have to thread it through the harness.
func (h *harness) pathOf(t *testing.T) string {
	t.Helper()
	id := h.src.Identity()
	i := strings.Index(id, "/")
	if i < 0 {
		t.Fatalf("Identity %q has no path", id)
	}
	return id[i:]
}

func (h *harness) do(t *testing.T, method, path string, body *strings.Reader, mutate func(*http.Request)) int {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		// A typed nil here would make net/http believe there is a body.
		rdr = body
	}
	req, err := http.NewRequest(method, "http://"+h.addr+path, rdr)
	if err != nil {
		t.Fatalf("NewRequest = %v", err)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := h.cl.Do(req)
	if err != nil {
		t.Fatalf("Do = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// next waits for the next observation.
func (h *harness) next(t *testing.T) source.Observation {
	t.Helper()
	select {
	case obs := <-h.out:
		return obs
	case <-time.After(testTimeout):
		t.Fatal("no observation arrived")
		return source.Observation{}
	}
}

// expectNoObservation asserts that nothing was emitted. The requests that
// should not match have already been answered by the time this runs, so no
// sleep is needed to make the absence meaningful.
func (h *harness) expectNoObservation(t *testing.T) {
	t.Helper()
	select {
	case obs := <-h.out:
		t.Fatalf("unexpected observation: %+v", obs)
	default:
	}
}

func (h *harness) lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.saidf...)
}

func (h *harness) firstLine() string {
	lines := h.lines()
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

func (h *harness) sawLine(substr string) bool {
	for _, line := range h.lines() {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// sign returns a request mutator adding a GitHub-style signature over body.
func sign(secret, body, header string) func(*http.Request) {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	sig := webhooksrc.SignaturePrefix + hex.EncodeToString(mac.Sum(nil))
	return func(r *http.Request) { r.Header.Set(header, sig) }
}
