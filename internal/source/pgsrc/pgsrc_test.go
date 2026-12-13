package pgsrc

// These tests live in the package rather than in pgsrc_test so they can reach
// the pure helpers — classify, encodeRows, observationFor — that carry the
// behaviour worth pinning down. Each one is exercised without a database,
// which is the point: the docker-backed tests in pgsrc_docker_test.go prove
// the wiring, these prove the decisions.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/peter-trerotola/monitaurus/internal/source"
)

const testDSN = "postgres://alice:s3cret-pw@db.internal:6432/appdb"

func TestNewRejectsBadConfig(t *testing.T) {
	tests := map[string]Config{
		"empty DSN":          {Channels: []string{"jobs"}},
		"neither mode":       {DSN: testDSN},
		"both modes":         {DSN: testDSN, Channels: []string{"jobs"}, Query: "select 1", Interval: time.Second},
		"empty channel":      {DSN: testDSN, Channels: []string{""}},
		"whitespace channel": {DSN: testDSN, Channels: []string{"jobs", "   "}},
		"query no interval":  {DSN: testDSN, Query: "select 1"},
		"query bad interval": {DSN: testDSN, Query: "select 1", Interval: -time.Second},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := New(cfg); err == nil {
				t.Fatal("New = nil error, want a validation error")
			}
		})
	}
}

func TestNewAcceptsEitherMode(t *testing.T) {
	tests := map[string]Config{
		"listen": {DSN: testDSN, Channels: []string{"jobs"}},
		"query":  {DSN: testDSN, Query: "select 1", Interval: time.Second},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := New(cfg); err != nil {
				t.Fatalf("New: %v", err)
			}
		})
	}
}

func TestIdentityRedactsDSN(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			"listen names every channel",
			Config{DSN: testDSN, Channels: []string{"jobs", "alerts"}},
			"pg:listen:jobs,alerts@db.internal:6432/appdb",
		},
		{
			"query omits the SQL",
			Config{DSN: testDSN, Query: "select 1", Interval: time.Second},
			"pg:query@db.internal:6432/appdb",
		},
		{
			// The default port is left implicit so the common case
			// reads as the host the user typed.
			"default port is omitted",
			Config{DSN: "postgres://bob:pw@example.com:5432/shop", Channels: []string{"jobs"}},
			"pg:listen:jobs@example.com/shop",
		},
		{
			"libpq keyword form parses too",
			Config{DSN: "host=db.example.org port=5433 dbname=metrics user=bob password=pw", Query: "select 1", Interval: time.Second},
			"pg:query@db.example.org:5433/metrics",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, err := New(tt.cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := src.Identity(); got != tt.want {
				t.Errorf("Identity = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestIdentityNeverLeaksPassword is the test that matters for secrecy: the
// identity goes into log lines, so a password must not survive any parse path,
// including the fallback for a DSN nothing can make sense of.
func TestIdentityNeverLeaksPassword(t *testing.T) {
	const secret = "s3cret-pw"
	dsns := map[string]string{
		"url form":     "postgres://alice:" + secret + "@db.internal:6432/appdb",
		"keyword form": "host=db dbname=app user=alice password=" + secret,
		"unparseable":  "postgres://alice:" + secret + "@%%%/appdb",
	}
	for name, dsn := range dsns {
		t.Run(name, func(t *testing.T) {
			src, err := New(Config{DSN: dsn, Channels: []string{"jobs"}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			id := src.Identity()
			if strings.Contains(id, secret) {
				t.Fatalf("Identity = %q, must not contain the password", id)
			}
			if !strings.HasPrefix(id, "pg:listen:jobs") {
				t.Errorf("Identity = %q, want it to still name the mode and channels", id)
			}
		})
	}
}

func TestClassifySeparatesFatalFromRetryable(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantFatal bool
	}{
		{"nil stays nil", nil, false},
		// A plain error is almost always transport: refused, reset,
		// timed out. All of those can succeed on the next attempt.
		{"plain error is retryable", errors.New("dial tcp: connection refused"), false},
		{"invalid password is fatal", &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}, true},
		{"invalid authorization is fatal", &pgconn.PgError{Code: "28000", Message: "no pg_hba.conf entry"}, true},
		{"unknown database is fatal", &pgconn.PgError{Code: "3D000", Message: "database \"nope\" does not exist"}, true},
		{"syntax error is fatal", &pgconn.PgError{Code: "42601", Message: "syntax error"}, true},
		{"undefined table is fatal", &pgconn.PgError{Code: "42P01", Message: "relation does not exist"}, true},
		// Server-side conditions that clear on their own must not stop
		// the engine.
		{"deadlock is retryable", &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}, false},
		{"admin shutdown is retryable", &pgconn.PgError{Code: "57P01", Message: "terminating connection"}, false},
		{"too many connections is retryable", &pgconn.PgError{Code: "53300", Message: "too many clients"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classify(tt.err)
			if tt.err == nil {
				if got != nil {
					t.Fatalf("classify(nil) = %v, want nil", got)
				}
				return
			}
			if source.IsFatal(got) != tt.wantFatal {
				t.Fatalf("classify fatal = %v, want %v", source.IsFatal(got), tt.wantFatal)
			}
			// Whichever way it classified, the cause must still be
			// reachable so the engine can log something useful.
			if !errors.Is(got, tt.err) {
				t.Errorf("classify dropped the cause: %v", got)
			}
		})
	}
}

// TestClassifyWrapsNestedPgError checks classification survives the
// fmt.Errorf wrapping every call site adds for context.
func TestClassifyWrapsNestedPgError(t *testing.T) {
	inner := &pgconn.PgError{Code: "28P01", Message: "password authentication failed"}
	got := classify(fmt.Errorf("pgsrc: connect pg:query@db/app: %w", inner))
	if !source.IsFatal(got) {
		t.Fatalf("classify = %v, want fatal", got)
	}
}

func TestEncodeRowsRendersReadableJSON(t *testing.T) {
	tests := []struct {
		name    string
		columns []string
		rows    [][]any
		want    string
	}{
		{
			"no rows is an empty array, not null",
			[]string{"id"},
			nil,
			`[]`,
		},
		{
			"rows become column-keyed objects",
			[]string{"id", "name"},
			[][]any{{int64(1), "alpha"}, {int64(2), "beta"}},
			`[{"id":1,"name":"alpha"},{"id":2,"name":"beta"}]`,
		},
		{
			// Go would base64 a []byte, which makes a bytea or an
			// unmapped text type unmatchable downstream.
			"byte slices render as strings",
			[]string{"blob"},
			[][]any{{[]byte("hello")}},
			`[{"blob":"hello"}]`,
		},
		{
			"nulls stay null",
			[]string{"id", "note"},
			[][]any{{int64(7), nil}},
			`[{"id":7,"note":null}]`,
		},
		{
			"timestamps marshal as RFC 3339",
			[]string{"at"},
			[][]any{{time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)}},
			`[{"at":"2026-03-04T05:06:07Z"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := encodeRows(tt.columns, tt.rows)
			if err != nil {
				t.Fatalf("encodeRows: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("encodeRows = %s, want %s", got, tt.want)
			}
			// The array shape is the contract the engine's --items
			// flag relies on, so assert it structurally too.
			var items []map[string]any
			if err := json.Unmarshal(got, &items); err != nil {
				t.Fatalf("body is not a JSON array of objects: %v", err)
			}
			if len(items) != len(tt.rows) {
				t.Errorf("decoded %d items, want %d", len(items), len(tt.rows))
			}
		})
	}
}

func TestObservationForPassesPayloadThrough(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name    string
		payload string
	}{
		{"json payload is not re-encoded", `{"id":42,  "state":"done"}`},
		{"plain text stays plain text", "deploy finished"},
		{"empty payload stays empty", ""},
		{"invalid utf8-ish bytes survive", "\x01\x02 not json {"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obs := observationFor("jobs", 4242, tt.payload, at)
			if string(obs.Body) != tt.payload {
				t.Fatalf("Body = %q, want byte-identical %q", obs.Body, tt.payload)
			}
			if obs.Source != SourceKind {
				t.Errorf("Source = %q, want %q", obs.Source, SourceKind)
			}
			if obs.Target != "jobs" {
				t.Errorf("Target = %q, want the channel name", obs.Target)
			}
			if obs.ID != "" {
				t.Errorf("ID = %q, want empty: a NOTIFY carries no id", obs.ID)
			}
			if !obs.At.Equal(at) {
				t.Errorf("At = %v, want %v", obs.At, at)
			}
			want := map[string]string{"channel": "jobs", "pid": "4242", "mode": "listen"}
			if len(obs.Meta) != len(want) {
				t.Fatalf("Meta = %v, want %v", obs.Meta, want)
			}
			for k, v := range want {
				if obs.Meta[k] != v {
					t.Errorf("Meta[%q] = %q, want %q", k, obs.Meta[k], v)
				}
			}
		})
	}
}

func TestQueryTargetIsOneShortLine(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"newlines collapse", "select id\nfrom jobs\n  where done", "select id from jobs where done"},
		{"long queries are truncated", strings.Repeat("a", 200), strings.Repeat("a", targetQueryLimit-1) + "…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := queryTarget(tt.in); got != tt.want {
				t.Errorf("queryTarget = %q, want %q", got, tt.want)
			}
		})
	}
}
