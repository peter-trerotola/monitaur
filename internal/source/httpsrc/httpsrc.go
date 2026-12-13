// Package httpsrc observes an HTTP endpoint by polling it on a fixed interval
// and reporting each response as a [source.Observation].
//
// Every tick issues one request and emits exactly one observation carrying the
// response body, with the status, content type, response time and entity tag
// in Meta. A non-2xx status is not an error — it is an observation, and
// matchers decide what it means. Two cases are special:
//
//   - A conditional request that the server answers with 304 Not Modified
//     emits nothing at all: the source already reported that body, and the
//     validators it remembered stay in place for the next tick.
//   - A 401 or 403 is first treated as a possibly rotated credential: if a
//     [Config.Reresolve] func is configured, the token is fetched again and
//     the request retried once. A second rejection is a [source.FatalError],
//     because no amount of waiting will fix a credential the server refuses.
//
// Transport failures — a refused connection, a DNS miss, a timed-out request —
// are returned as plain errors for the engine to retry. In keeping with the
// source contract, this package holds no retry or backoff policy of its own.
package httpsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "http"

// BodyLimit is the maximum number of response-body bytes read into an
// observation. Anything beyond it is discarded and Meta["body_truncated"] is
// set.
const BodyLimit = 10 << 20

// MaxPerTryTimeout caps the default per-try timeout, so a source configured
// with a long interval still gives up on a hung server in reasonable time.
const MaxPerTryTimeout = 30 * time.Second

// TokenPlaceholder is the template a header value may contain to have the
// resolved credential substituted into it. The raw secret is never stored in
// the source's identity, target or metadata.
const TokenPlaceholder = "{token}"

// Config describes an HTTP polling source.
type Config struct {
	// URL is the absolute endpoint to poll. It is required.
	URL string
	// Method is the HTTP method. Empty means GET.
	Method string
	// Headers are sent with every request. A value containing
	// [TokenPlaceholder] has TokenValue substituted for it at request
	// time, so a rotated credential takes effect without rebuilding the
	// source.
	Headers map[string]string
	// TokenValue is the resolved credential substituted into header
	// templates. It is a plain string rather than a secret reference
	// because resolution happens above this layer.
	TokenValue string
	// Reresolve, when non-nil, fetches the credential again after the
	// server rejects it. It is normally a closure over
	// (secret.Resolved).Reresolve.
	Reresolve func() (string, error)
	// Body is the request body, used for methods that take one.
	Body string
	// Interval is the delay between the start of one request and the next.
	// It must be positive.
	Interval time.Duration
	// PerTryTimeout bounds a single request. Non-positive means
	// min(Interval, [MaxPerTryTimeout]).
	PerTryTimeout time.Duration
	// Clock drives the poll ticker, the per-try timeout and the
	// observation timestamps. Nil means the wall clock.
	Clock clock.Clock
	// Client issues the requests. Nil means [http.DefaultClient], which
	// follows redirects up to its own cap; inject a client to change the
	// redirect policy, the transport or the TLS configuration.
	Client *http.Client
}

// Source polls one endpoint. It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate poll; see
	// [source.Poker].
	source.Kicker

	cfg     Config
	clk     clock.Clock
	client  *http.Client
	method  string
	timeout time.Duration
	token   string

	// etag and lastModified are the validators from the most recent
	// non-304 response, replayed as conditional request headers so an
	// unchanged resource costs one empty round trip instead of a body.
	etag         string
	lastModified string
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
func New(cfg Config) (*Source, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("httpsrc: URL is required")
	}
	if cfg.Interval <= 0 {
		return nil, fmt.Errorf("httpsrc: Interval must be positive, got %s", cfg.Interval)
	}
	if cfg.PerTryTimeout < 0 {
		return nil, fmt.Errorf("httpsrc: negative PerTryTimeout %s", cfg.PerTryTimeout)
	}

	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodGet
	}

	timeout := cfg.PerTryTimeout
	if timeout == 0 {
		timeout = min(cfg.Interval, MaxPerTryTimeout)
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}

	return &Source{
		cfg:     cfg,
		clk:     clk,
		client:  client,
		method:  method,
		timeout: timeout,
		token:   cfg.TokenValue,
	}, nil
}

// Identity returns a stable identifier such as "http:https://example.com/health".
//
// It never contains the credential, only the method and URL.
func (s *Source) Identity() string {
	if s.method == http.MethodGet {
		return SourceKind + ":" + s.cfg.URL
	}
	return SourceKind + ":" + s.method + " " + s.cfg.URL
}

// Run polls until ctx is done.
//
// The first request goes out immediately; later ones are one interval apart. A
// transport failure is returned as a retryable error, a credential the server
// refuses twice as a [source.FatalError], and cancellation as ctx's error.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	tick := s.clk.After(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
		case <-s.Kicked():
			// An operator poked --check: poll now, and restart the
			// cadence from here.
		}
		tick = s.clk.After(s.cfg.Interval)
		obs, err := s.poll(ctx)
		if err != nil {
			return err
		}
		if obs == nil {
			// 304 Not Modified: nothing new was observed.
			continue
		}
		select {
		case out <- *obs:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// poll issues one request, re-resolving the credential once if the server
// rejects it. A nil observation and a nil error mean 304 Not Modified.
func (s *Source) poll(ctx context.Context) (*source.Observation, error) {
	obs, status, err := s.try(ctx)
	if err != nil || status != http.StatusUnauthorized && status != http.StatusForbidden {
		return obs, err
	}

	// The credential was refused. It may simply have rotated under us, so
	// fetch it again and give the request exactly one more go.
	if s.cfg.Reresolve == nil {
		return nil, source.Fatal(fmt.Errorf("httpsrc: %s %s: credentials rejected with %d", s.method, s.cfg.URL, status))
	}
	token, rerr := s.cfg.Reresolve()
	if rerr != nil {
		return nil, source.Fatal(fmt.Errorf("httpsrc: %s %s: re-resolve credential after %d: %w", s.method, s.cfg.URL, status, rerr))
	}
	s.token = token

	obs, status, err = s.try(ctx)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, source.Fatal(fmt.Errorf("httpsrc: %s %s: credentials rejected with %d after re-resolution", s.method, s.cfg.URL, status))
	}
	return obs, nil
}

// try performs a single request. It returns the observation it produced (nil
// for a 304), the status code it saw, and a retryable error for a transport
// failure.
func (s *Source) try(ctx context.Context) (*source.Observation, int, error) {
	// The per-try timeout rides on the clock rather than on
	// http.Client.Timeout, so a test clock controls it like every other
	// wait in the program.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.timeout > 0 {
		timer := s.clk.After(s.timeout)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-timer:
				cancel()
			case <-stop:
			}
		}()
	}

	var body io.Reader
	if s.cfg.Body != "" {
		body = strings.NewReader(s.cfg.Body)
	}
	req, err := http.NewRequestWithContext(reqCtx, s.method, s.cfg.URL, body)
	if err != nil {
		// A URL or method the net/http package will never accept is a
		// configuration mistake, not a transient failure.
		return nil, 0, source.Fatal(fmt.Errorf("httpsrc: build request: %w", err))
	}
	for k, v := range s.cfg.Headers {
		req.Header.Set(k, strings.ReplaceAll(v, TokenPlaceholder, s.token))
	}
	if s.etag != "" {
		req.Header.Set("If-None-Match", s.etag)
	}
	if s.lastModified != "" {
		req.Header.Set("If-Modified-Since", s.lastModified)
	}

	start := s.clk.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		// A cancelled parent context is a clean stop, not a failure.
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, fmt.Errorf("httpsrc: %s %s: %w", s.method, s.cfg.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		// Drain so the connection can be reused, keep the validators,
		// and report nothing: the resource has not changed.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, BodyLimit))
		return nil, resp.StatusCode, nil
	}

	payload, truncated, err := readCapped(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, resp.StatusCode, ctx.Err()
		}
		return nil, resp.StatusCode, fmt.Errorf("httpsrc: %s %s: read body: %w", s.method, s.cfg.URL, err)
	}

	etag := resp.Header.Get("ETag")
	if resp.StatusCode < 300 {
		// Only a successful response's validators are worth replaying;
		// an error page's would suppress the real body later.
		s.etag = etag
		s.lastModified = resp.Header.Get("Last-Modified")
	}

	meta := map[string]string{
		"status":      strconv.Itoa(resp.StatusCode),
		"duration_ms": strconv.FormatInt(int64(s.clk.Now().Sub(start)/time.Millisecond), 10),
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		meta["content_type"] = ct
	}
	if etag != "" {
		meta["etag"] = etag
	}
	if truncated {
		meta["body_truncated"] = "true"
	}

	return &source.Observation{
		Source: SourceKind,
		Target: s.cfg.URL,
		At:     s.clk.Now(),
		ID:     etag,
		Body:   payload,
		Meta:   meta,
	}, resp.StatusCode, nil
}

// readCapped reads at most [BodyLimit] bytes, reporting whether more were
// available, so a huge or endless response cannot grow an observation without
// bound.
func readCapped(r io.Reader) (data []byte, truncated bool, err error) {
	// One extra byte distinguishes "exactly at the limit" from "more to
	// come" without reading the rest.
	data, err = io.ReadAll(io.LimitReader(r, BodyLimit+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > BodyLimit {
		return data[:BodyLimit], true, nil
	}
	return data, false, nil
}
