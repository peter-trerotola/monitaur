// Package ssesrc observes a server-sent-events endpoint and turns every
// dispatched event into a [source.Observation].
//
// The client is written by hand on net/http rather than pulled from a
// dependency, because the wire format is small and the interesting behaviour —
// what counts as liveness, what resumes after a drop — is exactly the part a
// library would hide.
//
// # Reconnection and resume
//
// Resume is part of the SSE protocol rather than a retry policy: the server
// assigns event ids, and a client that reconnects must say which id it last
// saw so the server can replay only what was missed. So this package tracks
// the last event id across [Source.Run] calls and sends it as the
// Last-Event-ID request header on every (re)connect.
//
// What this package deliberately does not hold is a backoff policy. When a
// live stream drops, it reconnects immediately exactly once — that single
// retry is what makes resume observable at all. If that reconnect does not
// survive, the error is returned so the engine applies its own backoff and
// calls Run again, which resumes from the same remembered id. The server's
// retry: field is recorded in observation metadata for whoever wants it, but
// it never causes a sleep here.
package ssesrc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/peter-trerotola/montitaur/internal/clock"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// SourceKind is the value every observation carries in [source.Observation.Source].
const SourceKind = "sse"

// ContentType is the only media type an SSE endpoint may answer with.
const ContentType = "text/event-stream"

// DefaultEventType is the event type reported for an event that named none,
// as required by the SSE specification.
const DefaultEventType = "message"

// TokenPlaceholder is the substring replaced by [Config.TokenValue] in every
// header value, so a secret can be configured out of band and never has to
// appear in a header template, an identity string or observation metadata.
const TokenPlaceholder = "{token}"

// ErrStreamEnded reports that the endpoint closed the stream. An SSE stream is
// meant to stay open, so a clean close is treated as a drop rather than as a
// clean stop.
var ErrStreamEnded = errors.New("ssesrc: stream ended")

// Config describes the endpoint to stream from.
type Config struct {
	// URL is the absolute http or https URL of the event stream.
	URL string
	// Headers are extra request headers. Every value has
	// [TokenPlaceholder] replaced by TokenValue, so a template such as
	// {"Authorization": "Bearer {token}"} keeps the secret out of the
	// config. A Last-Event-ID entry here is ignored; resume owns that
	// header.
	Headers map[string]string
	// TokenValue is the secret substituted into Headers. It is never
	// reported in [Source.Identity] or in observation metadata.
	TokenValue string
	// Clock supplies observation timestamps and liveness bookkeeping. Zero
	// means the wall clock.
	Clock clock.Clock
	// HTTPClient performs the requests. Zero means a client with no
	// response timeout, which is what a long-lived stream needs.
	HTTPClient *http.Client
}

// Source streams one SSE endpoint. It satisfies [source.Source].
type Source struct {
	cfg     Config
	clk     clock.Clock
	client  *http.Client
	headers map[string]string

	// mu guards the stream state that has to outlive a single Run call:
	// the resume point and the last-seen-bytes timestamp.
	mu          sync.Mutex
	lastEventID string
	retry       time.Duration
	lastLive    time.Time
}

// New validates cfg and returns the source.
func New(cfg Config) (*Source, error) {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return nil, errors.New("ssesrc: URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("ssesrc: invalid URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("ssesrc: URL %q must be http or https", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("ssesrc: URL %q has no host", raw)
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

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		if http.CanonicalHeaderKey(k) == "Last-Event-Id" {
			continue
		}
		headers[k] = strings.ReplaceAll(v, TokenPlaceholder, cfg.TokenValue)
	}

	return &Source{cfg: cfg, clk: clk, client: client, headers: headers}, nil
}

// Identity returns "sse:<url>". It never contains the token.
func (s *Source) Identity() string { return SourceKind + ":" + s.cfg.URL }

// LastEventID returns the resume point: the id of the most recent event
// carrying one, remembered across Run calls.
func (s *Source) LastEventID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEventID
}

// LastLive returns when the source last read any bytes from the endpoint,
// including comment-only keepalives. It is the zero time before the first
// read.
func (s *Source) LastLive() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastLive
}

// RetryHint returns the reconnection delay the server last advertised with a
// retry: field, or zero if it advertised none. Nothing in this package sleeps
// for it; it is reported so the engine may.
func (s *Source) RetryHint() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retry
}

// Run streams until ctx is cancelled. A dropped stream is reconnected
// immediately once, resuming from the last event id; if that reconnect does
// not survive either, the error is returned for the engine to back off on.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	reconnected := false
	for {
		err := s.stream(ctx, out)
		if ctx.Err() != nil {
			// Documented contract: Run streams until ctx is
			// cancelled, and that shutdown is a clean stop. Whatever
			// stream reported is just the torn-down connection.
			return nil //nolint:nilerr // intentional: cancellation is a clean stop
		}
		if err == nil {
			err = ErrStreamEnded
		}
		if source.IsFatal(err) || reconnected {
			return err
		}
		// One immediate reconnect, which is what carries the
		// Last-Event-ID resume. Backoff beyond this is the engine's.
		reconnected = true
	}
}

// stream makes one connection and dispatches events until it ends.
func (s *Source) stream(ctx context.Context, out chan<- source.Observation) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.URL, nil)
	if err != nil {
		return source.Fatal(fmt.Errorf("ssesrc: bad request for %s: %w", s.cfg.URL, err))
	}
	req.Header.Set("Accept", ContentType)
	req.Header.Set("Cache-Control", "no-cache")
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	if id := s.LastEventID(); id != "" {
		req.Header.Set("Last-Event-ID", id)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("ssesrc: connect %s: %w", s.cfg.URL, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<12))
		_ = resp.Body.Close()
	}()

	if err := validate(resp); err != nil {
		return err
	}
	s.markLive()
	return s.consume(ctx, out, resp.Body)
}

// validate rejects a response that cannot be an event stream. Rejected
// credentials and a wrong media type are fatal: waiting fixes neither.
func validate(resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return source.Fatal(fmt.Errorf("ssesrc: credentials rejected: HTTP %d", resp.StatusCode))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("ssesrc: unexpected status HTTP %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	media, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(media, ContentType) {
		return source.Fatal(fmt.Errorf("ssesrc: content type %q is not %s", ct, ContentType))
	}
	return nil
}

// event is the per-event parser state named by the SSE specification.
type event struct {
	typ  string
	data strings.Builder
	// hasData distinguishes a `data:` field with an empty value, which
	// dispatches, from no data field at all, which does not.
	hasData bool
	// id is the id this event carried, as opposed to the stream-level last
	// event id, which persists across events. Only an id this event stated
	// itself may become the observation's ID: the engine dedupes on it, so
	// inheriting the previous event's id would silently drop events.
	id string
}

func (e *event) reset() {
	e.typ = ""
	e.data.Reset()
	e.hasData = false
	e.id = ""
}

// consume parses the stream and dispatches each event as an observation.
func (s *Source) consume(ctx context.Context, out chan<- source.Observation, body io.Reader) error {
	lines := newLineReader(body)
	var ev event
	for {
		line, err := lines.readLine()
		if err != nil {
			if ctx.Err() != nil {
				// Cancellation closes the body underneath the
				// reader, so this read error is the shutdown
				// itself, not a stream fault.
				return nil //nolint:nilerr // intentional: cancellation is a clean stop
			}
			if errors.Is(err, io.EOF) {
				// A clean close still loses the stream, so it
				// is reported as a drop, not as success.
				return ErrStreamEnded
			}
			return fmt.Errorf("ssesrc: read %s: %w", s.cfg.URL, err)
		}
		// Any line at all, comments included, proves the far end is
		// alive. That is what keepalives are for.
		s.markLive()

		switch {
		case line == "":
			if err := s.dispatch(ctx, out, &ev); err != nil {
				return err
			}
		case strings.HasPrefix(line, ":"):
			// Comment: liveness only, never an observation.
		default:
			s.field(&ev, line)
		}
	}
}

// field applies one `name: value` line to the event under construction.
func (s *Source) field(ev *event, line string) {
	name, value, ok := strings.Cut(line, ":")
	if !ok {
		// A line with no colon is a field with an empty value.
		name, value = line, ""
	}
	value = strings.TrimPrefix(value, " ")

	switch name {
	case "event":
		ev.typ = value
	case "data":
		if ev.hasData {
			ev.data.WriteByte('\n')
		}
		ev.data.WriteString(value)
		ev.hasData = true
	case "id":
		// An id containing NUL is ignored, per the specification.
		if !strings.ContainsRune(value, 0) {
			ev.id = value
			s.mu.Lock()
			s.lastEventID = value
			s.mu.Unlock()
		}
	case "retry":
		if ms, err := strconv.ParseUint(value, 10, 63); err == nil && isDigits(value) {
			s.mu.Lock()
			s.retry = time.Duration(ms) * time.Millisecond
			s.mu.Unlock()
		}
	default:
		// Unknown field names are ignored.
	}
}

// dispatch emits the event under construction, if it has any data, and resets
// the parser for the next one.
func (s *Source) dispatch(ctx context.Context, out chan<- source.Observation, ev *event) error {
	defer ev.reset()
	if !ev.hasData {
		// A blank line with no data — the terminator after a lone id or
		// retry field — dispatches nothing.
		return nil
	}

	typ := ev.typ
	if typ == "" {
		typ = DefaultEventType
	}

	s.mu.Lock()
	lastID, retry := s.lastEventID, s.retry
	s.mu.Unlock()

	meta := map[string]string{
		"event_type":    typ,
		"last_event_id": lastID,
	}
	if retry > 0 {
		meta["retry_ms"] = strconv.FormatInt(retry.Milliseconds(), 10)
	}

	obs := source.Observation{
		Source: SourceKind,
		Target: s.cfg.URL,
		At:     s.clk.Now(),
		ID:     ev.id,
		Body:   []byte(ev.data.String()),
		Meta:   meta,
	}
	select {
	case out <- obs:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isDigits reports whether v is a non-empty run of ASCII digits, which is all
// the specification allows a retry value to be.
func isDigits(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (s *Source) markLive() {
	now := s.clk.Now()
	s.mu.Lock()
	s.lastLive = now
	s.mu.Unlock()
}

// lineReader splits a stream on any of LF, CR or CRLF, as the SSE
// specification requires, without waiting for more bytes to decide.
type lineReader struct {
	r *bufio.Reader
	// bom is true until the leading byte-order mark has been skipped.
	bom bool
}

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{r: bufio.NewReader(r)}
}

func (lr *lineReader) readLine() (string, error) {
	if !lr.bom {
		lr.bom = true
		if b, err := lr.r.Peek(3); err == nil && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
			_, _ = lr.r.Discard(3)
		}
	}
	var buf []byte
	for {
		b, err := lr.r.ReadByte()
		if err != nil {
			if len(buf) > 0 && errors.Is(err, io.EOF) {
				// A final line with no terminator is never
				// dispatched, but it must not be lost either:
				// return it and let EOF come next.
				return string(buf), nil
			}
			return "", err
		}
		switch b {
		case '\n':
			return string(buf), nil
		case '\r':
			// Swallow the LF of a CRLF pair only if it has already
			// arrived; peeking for it would stall a stream whose
			// chunk ends on the CR.
			if lr.r.Buffered() > 0 {
				if nb, err := lr.r.Peek(1); err == nil && nb[0] == '\n' {
					_, _ = lr.r.ReadByte()
				}
			}
			return string(buf), nil
		default:
			buf = append(buf, b)
		}
	}
}

// compile-time assertion that Source satisfies the frozen contract.
var _ source.Source = (*Source)(nil)
