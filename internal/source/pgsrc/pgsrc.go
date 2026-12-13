// Package pgsrc observes a PostgreSQL database, either by listening for
// asynchronous NOTIFY messages or by polling a query on an interval.
//
// The two modes exist because PostgreSQL offers two genuinely different ways
// to learn that something happened, and collapsing them into one would lose
// what makes each useful:
//
//   - Push (LISTEN/NOTIFY) is the interesting one. The database itself tells
//     us, so there is no polling interval to tune and no window in which a
//     change goes unseen. One NOTIFY becomes exactly one observation whose
//     body is the payload bytes as the server sent them. Nothing is
//     re-encoded here: if a trigger published JSON, the encoder downstream
//     sees that same JSON, byte for byte.
//   - Poll (a SQL query) covers everything a trigger was never installed
//     for. The whole result set becomes one observation whose body is a JSON
//     array of row objects, so the rows are items: the engine's --items,
//     --key and --cursor flags compose with the payload without this package
//     knowing anything about them.
//
// # Reconnection
//
// This package holds no backoff policy, for the same reason ssesrc does not:
// a lost connection is reported to the engine, which owns the retry schedule
// and calls [Source.Run] again. What this package does own is the distinction
// between a failure that waiting can fix and one it cannot. A dropped socket
// or a deadlocked query is retryable; rejected credentials, a database that
// does not exist, and a query the server refuses to parse are wrapped in
// [source.Fatal] so the engine stops instead of hammering a door that will
// never open. That classification is driven by SQLSTATE rather than by error
// text, so it does not depend on the server's locale or wording.
//
// # Secrets
//
// The DSN is the one piece of configuration that carries a password, so it is
// never logged and never reaches [Source.Identity]. Identity is built from a
// redacted parse of the DSN — host and database name only — and falls back to
// a host-free form rather than failing when the DSN cannot be parsed at all.
package pgsrc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "pg"

// ModeListen and ModeQuery are the Meta["mode"] values distinguishing a
// push-mode observation from a poll-mode one, so a matcher can tell which
// shape of body to expect.
const (
	ModeListen = "listen"
	ModeQuery  = "query"
)

// targetQueryLimit caps the length of the single-line query form used as an
// observation's Target, which exists to be readable in a log line rather than
// to reproduce the SQL.
const targetQueryLimit = 120

// Config describes one PostgreSQL source. Exactly one of Channels or Query
// must be set: they select the mode.
type Config struct {
	// DSN is the already-resolved connection string, in either libpq
	// keyword form or postgres:// URL form. It may contain a password, so
	// it is never logged and never appears in [Source.Identity].
	DSN string
	// Channels are the channel names to LISTEN on. When non-empty the
	// source runs in push mode and each NOTIFY becomes one observation.
	Channels []string
	// Query is SQL executed once per Interval. When non-empty the source
	// runs in poll mode and each result set becomes one observation.
	Query string
	// Interval is the delay between polls. It is required and must be
	// positive in query mode, and is ignored in push mode, where the
	// database decides when something happened.
	Interval time.Duration
	// Clock supplies observation timestamps and the poll cadence. Zero
	// means the wall clock.
	Clock clock.Clock
}

// Source observes one database. It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate poll; see
	// [source.Poker]. A LISTEN-mode run is push-driven and ignores it.
	source.Kicker

	cfg      Config
	clk      clock.Clock
	channels []string
	identity string
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
//
// Construction is deliberately offline: nothing here dials the database, so a
// config error is reported immediately at startup while an unreachable server
// remains the engine's retryable problem at run time.
func New(cfg Config) (*Source, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, errors.New("pgsrc: DSN is required")
	}
	query := strings.TrimSpace(cfg.Query)
	switch {
	case len(cfg.Channels) == 0 && query == "":
		return nil, errors.New("pgsrc: one of Channels or Query is required")
	case len(cfg.Channels) != 0 && query != "":
		return nil, errors.New("pgsrc: Channels and Query are mutually exclusive")
	}

	channels := make([]string, 0, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		name := strings.TrimSpace(ch)
		if name == "" {
			return nil, errors.New("pgsrc: empty channel name")
		}
		channels = append(channels, name)
	}
	if query != "" && cfg.Interval <= 0 {
		return nil, fmt.Errorf("pgsrc: Interval must be positive in query mode, got %s", cfg.Interval)
	}
	cfg.Query = query

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	return &Source{
		cfg:      cfg,
		clk:      clk,
		channels: channels,
		identity: identityFor(cfg.DSN, channels),
	}, nil
}

// Identity returns a stable identifier such as `pg:listen:jobs,alerts@db:5432/app`
// or `pg:query@db:5432/app`. It is built from a redacted parse of the DSN and
// never contains credentials.
func (s *Source) Identity() string { return s.identity }

// identityFor builds the redacted identity string.
//
// The DSN is parsed rather than substring-edited so that a password can never
// survive by accident, and an unparseable DSN degrades to a host-free identity
// instead of failing construction: an identity exists to label log lines, and
// a bad label is not worth refusing to run over.
func identityFor(dsn string, channels []string) string {
	mode := ModeQuery
	if len(channels) > 0 {
		mode = ModeListen + ":" + strings.Join(channels, ",")
	}
	where := redactedTarget(dsn)
	if where == "" {
		return SourceKind + ":" + mode
	}
	return SourceKind + ":" + mode + "@" + where
}

// redactedTarget returns "<host>/<db>" for dsn, or "" when neither can be
// recovered.
func redactedTarget(dsn string) string {
	// pgconn.ParseConfig is the authority on libpq keyword syntax and does
	// not dial, so it is safe to use during offline construction. It does
	// read the environment for defaults, which is exactly right: the
	// identity should name the host the source will actually connect to.
	if cfg, err := pgconn.ParseConfig(dsn); err == nil {
		return join(hostPort(cfg.Host, cfg.Port), cfg.Database)
	}
	// A URL-shaped DSN that pgconn rejected may still be parseable enough
	// to name a host, and url.Parse keeps the password in a separate field
	// so reading Host and Path cannot leak it.
	if u, err := url.Parse(dsn); err == nil && u.Host != "" {
		return join(u.Host, strings.TrimPrefix(u.Path, "/"))
	}
	return ""
}

// hostPort renders a host and port, omitting the default port so the common
// case stays short.
func hostPort(host string, port uint16) string {
	if host == "" {
		return ""
	}
	if port == 0 || port == 5432 {
		return host
	}
	return host + ":" + strconv.FormatUint(uint64(port), 10)
}

// join renders "<host>/<db>", tolerating either half being unknown.
func join(host, db string) string {
	switch {
	case host == "" && db == "":
		return ""
	case db == "":
		return host
	case host == "":
		return "/" + db
	}
	return host + "/" + db
}

// Run observes until ctx is cancelled, dispatching to whichever mode the
// config selected.
//
// A nil return means a clean stop. Any other error is the engine's to retry,
// unless it is a [source.FatalError], in which case the engine stops.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	if len(s.channels) > 0 {
		return s.listen(ctx, out)
	}
	return s.poll(ctx, out)
}

// listen holds one connection, subscribes to every channel, and blocks until
// the server has something to say.
//
// A single dedicated connection is used rather than a pool because
// LISTEN registrations are per-session: a pooled connection could be handed
// back and the subscription lost silently.
func (s *Source) listen(ctx context.Context, out chan<- source.Observation) error {
	conn, err := pgx.Connect(ctx, s.cfg.DSN)
	if err != nil {
		if ctx.Err() != nil {
			return nil //nolint:nilerr // intentional: cancellation is a clean stop
		}
		return classify(fmt.Errorf("pgsrc: connect %s: %w", s.identity, err))
	}
	defer func() {
		// The parent ctx may already be cancelled, which would make the
		// close itself a no-op, so closing gets its own short budget.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	for _, ch := range s.channels {
		// The channel name is an identifier, not a parameter, so it
		// cannot be bound; Sanitize is what keeps a configured name
		// from being SQL.
		stmt := "LISTEN " + pgx.Identifier{ch}.Sanitize()
		if _, err := conn.Exec(ctx, stmt); err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // intentional: cancellation is a clean stop
			}
			return classify(fmt.Errorf("pgsrc: listen %q: %w", ch, err))
		}
	}

	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				// Cancellation tears the connection down
				// underneath the wait, so this error is the
				// shutdown itself rather than a fault.
				return nil //nolint:nilerr // intentional: cancellation is a clean stop
			}
			// Anything else lost the subscription, so the engine
			// must reconnect for the LISTEN to be reissued.
			return classify(fmt.Errorf("pgsrc: wait for notification on %s: %w", s.identity, err))
		}
		obs := observationFor(n.Channel, n.PID, n.Payload, s.clk.Now())
		select {
		case out <- obs:
		case <-ctx.Done():
			return nil
		}
	}
}

// observationFor turns one NOTIFY into one observation.
//
// It is a pure function so the payload-passthrough guarantee — the body is the
// bytes the server sent, never a re-encoding — can be asserted in a test
// without a database. ID is left empty: a NOTIFY carries no server-assigned
// identifier, and inventing one would make the engine dedupe away repeat
// notifications that are genuinely separate events.
func observationFor(channel string, pid uint32, payload string, at time.Time) source.Observation {
	return source.Observation{
		Source: SourceKind,
		Target: channel,
		At:     at,
		Body:   []byte(payload),
		Meta: map[string]string{
			"channel": channel,
			"pid":     strconv.FormatUint(uint64(pid), 10),
			"mode":    ModeListen,
		},
	}
}

// poll runs Query every Interval and emits one observation per result set.
//
// The first tick fires immediately, matching execsrc: a source that waited a
// full interval before its first look would make a short-lived watch see
// nothing at all.
func (s *Source) poll(ctx context.Context, out chan<- source.Observation) error {
	conn, err := pgx.Connect(ctx, s.cfg.DSN)
	if err != nil {
		if ctx.Err() != nil {
			return nil //nolint:nilerr // intentional: cancellation is a clean stop
		}
		return classify(fmt.Errorf("pgsrc: connect %s: %w", s.identity, err))
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	tick := s.clk.After(0)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
		case <-s.Kicked():
			// An operator poked --check: poll now, and restart the
			// cadence from here.
		}
		tick = s.clk.After(s.cfg.Interval)

		body, rows, err := s.runQuery(ctx, conn)
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // intentional: cancellation is a clean stop
			}
			// A failed poll emits nothing: an observation would
			// claim the query returned no rows, which is a
			// different fact from the query not having run.
			return classify(fmt.Errorf("pgsrc: query %s: %w", s.identity, err))
		}

		obs := source.Observation{
			Source: SourceKind,
			Target: queryTarget(s.cfg.Query),
			At:     s.clk.Now(),
			Body:   body,
			Meta: map[string]string{
				"rows": strconv.Itoa(rows),
				"mode": ModeQuery,
			},
		}
		select {
		case out <- obs:
		case <-ctx.Done():
			return nil
		}
	}
}

// runQuery executes Query once and renders the whole result set as a JSON
// array, returning the row count alongside it.
func (s *Source) runQuery(ctx context.Context, conn *pgx.Conn) ([]byte, int, error) {
	rows, err := conn.Query(ctx, s.cfg.Query)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var (
		columns []string
		values  [][]any
	)
	for _, fd := range rows.FieldDescriptions() {
		columns = append(columns, fd.Name)
	}
	for rows.Next() {
		v, err := rows.Values()
		if err != nil {
			return nil, 0, err
		}
		values = append(values, v)
	}
	// Err carries a failure that only surfaced mid-stream, such as the
	// connection dropping after the first row, so it must be checked
	// before the rows are trusted.
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	body, err := encodeRows(columns, values)
	if err != nil {
		return nil, 0, err
	}
	return body, len(values), nil
}

// encodeRows renders rows as a JSON array of column-keyed objects.
//
// The array shape is the contract: rows are items, so the engine's --items
// and --key flags can address them without this package knowing those flags
// exist. []byte values are rendered as strings because Go's default base64
// encoding of a bytea or an unmapped text type would make the payload
// unreadable and unmatchable, which defeats the purpose of observing it.
func encodeRows(columns []string, rows [][]any) ([]byte, error) {
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		obj := make(map[string]any, len(columns))
		for i, col := range columns {
			if i >= len(row) {
				break
			}
			obj[col] = renderValue(row[i])
		}
		out = append(out, obj)
	}
	return json.Marshal(out)
}

// renderValue adapts one column value to something that marshals readably.
// Everything other than raw bytes is left alone, so a time.Time still becomes
// RFC 3339 and a number still becomes a number.
func renderValue(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

// queryTarget collapses a query to a single short line, because Target is
// shown in log lines and dedupe keys where a multi-line statement would be
// unreadable.
func queryTarget(q string) string {
	flat := strings.Join(strings.Fields(q), " ")
	if len(flat) > targetQueryLimit {
		return flat[:targetQueryLimit-1] + "…"
	}
	return flat
}

// classify decides whether err is worth retrying, wrapping it in
// [source.Fatal] when it is not.
//
// The decision is made on SQLSTATE rather than on message text, which is
// localised and version-dependent. The fatal classes are the ones no amount of
// waiting changes:
//
//   - class 28 (invalid authorization specification) — the credentials are
//     wrong, including 28P01 for a rejected password.
//   - 3D000 (invalid catalog name) — the database does not exist.
//   - class 42 (syntax error or access rule violation) — the query is
//     malformed, or names a table or column that is not there.
//
// Everything else, a dropped socket most of all, is returned unchanged for the
// engine to back off on.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		// Not a server error at all: a refused connection, a DNS
		// failure, a timeout. All of those can succeed later.
		return err
	}
	code := pgErr.Code
	switch {
	case strings.HasPrefix(code, "28"), code == "3D000", strings.HasPrefix(code, "42"):
		return source.Fatal(err)
	}
	return err
}
