//go:build pgdocker

// This file is guarded twice over, because a source test that needs a working
// Docker daemon must never be something ordinary CI has to provide. The build
// tag keeps it out of `go test ./...` entirely, and even under the tag a
// missing or unreachable daemon is a skip rather than a failure. Run it with:
//
//	go test -tags pgdocker ./internal/source/pgsrc/
//
// The container is driven through the `docker` CLI rather than a client
// library on purpose: the daemon is already a hard prerequisite here, so
// shelling out to it costs nothing, while a Go client would drag a large
// dependency tree into go.mod that raises the module's language version and
// breaks the toolchain the rest of the project is pinned to.
package pgsrc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/peter-trerotola/monitaurus/internal/source"
)

// startPostgres brings up a throwaway PostgreSQL and returns a DSN for it.
//
// A daemon that is not there is reported as a skip with an explanation, so the
// common "I don't run Docker locally" case reads as a deliberate omission
// rather than a broken test.
func startPostgres(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("skipping: docker is not on PATH, so there is no daemon to run postgres in")
	}
	// LookPath only proves the client exists; the daemon it talks to may
	// still be stopped or unreachable, which `docker info` is the cheapest
	// way to find out before committing to a pull and a run.
	infoCtx, cancelInfo := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelInfo()
	if out, err := exec.CommandContext(infoCtx, "docker", "info").CombinedOutput(); err != nil {
		t.Skipf("skipping: docker info failed, so no daemon is reachable: %v: %s", err, out)
	}

	// Both the name and the password are randomised so that two runs of the
	// suite, or two packages running in parallel, can never collide on a
	// container name or reuse each other's credentials.
	suffix := randomToken(t)
	password := "pw-" + randomToken(t)
	name := "monitaurus-pgsrc-" + suffix

	// -P lets the kernel assign the host port instead of hard-coding 5432,
	// because a developer machine very often already has a postgres (or an
	// earlier container) holding that port, and a fixed port would turn
	// that into a flaky failure.
	runCtx, cancelRun := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancelRun()
	out, err := exec.CommandContext(runCtx, "docker", "run", "--rm", "-d",
		"--name", name,
		"-e", "POSTGRES_PASSWORD="+password,
		"-P", "postgres:17-alpine",
	).CombinedOutput()
	if err != nil {
		t.Skipf("skipping: cannot start postgres container (is a docker daemon reachable?): %v: %s", err, out)
	}
	id := strings.TrimSpace(string(out))

	// The cleanup is registered immediately after the run succeeds, so that
	// every later failure path still tears the container down.
	t.Cleanup(func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(rmCtx, "docker", "rm", "-f", id).CombinedOutput(); err != nil {
			t.Logf("docker rm -f %s: %v: %s", id, err, out)
		}
	})

	port := mappedPort(t, id)
	dsn := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%s/postgres?sslmode=disable", password, port)
	waitReady(t, dsn)
	return dsn
}

// mappedPort asks docker which host port it bound the container's 5432 to.
func mappedPort(t *testing.T, id string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "port", id, "5432/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("docker port %s 5432/tcp: %v: %s", id, err, out)
	}
	// The output is one or more "0.0.0.0:49154" lines, one per address
	// family, and any of them carries the same host port.
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if i := strings.LastIndex(line, ":"); i >= 0 && i+1 < len(line) {
			return line[i+1:]
		}
	}
	t.Fatalf("docker port %s 5432/tcp returned no mapping: %q", id, out)
	return ""
}

// waitReady blocks until the server actually accepts a connection.
//
// Readiness is polled rather than slept for because the image starts postgres,
// runs its init scripts and then restarts it, so there is no fixed delay that
// is both reliable and fast; a poll finishes as soon as the server is really
// listening and still gives up with a clear message if it never does.
func waitReady(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var last error
	for {
		conn, err := pgx.Connect(ctx, dsn)
		if err == nil {
			// A successful handshake is not enough on its own; one
			// trivial query proves the backend is serving.
			_, err = conn.Exec(ctx, "select 1")
			_ = conn.Close(context.Background())
			if err == nil {
				return
			}
		}
		last = err
		select {
		case <-ctx.Done():
			t.Fatalf("postgres never became ready within 60s, last error: %v", last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// randomToken returns a short random hex string for naming things uniquely.
func randomToken(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	return hex.EncodeToString(b[:])
}

// TestListenDeliversEachNotifyAsOneObservation is the push-mode guarantee: one
// NOTIFY in, one observation out, with the payload bytes untouched whether or
// not they happen to be JSON.
func TestListenDeliversEachNotifyAsOneObservation(t *testing.T) {
	dsn := startPostgres(t)

	src, err := New(Config{DSN: dsn, Channels: []string{"jobs"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	out := make(chan source.Observation, 4)
	runErr := make(chan error, 1)
	go func() { runErr <- src.Run(ctx, out) }()

	// The LISTEN has to be registered before the NOTIFY is sent, otherwise
	// the notification is simply discarded by the server. Polling
	// pg_stat_activity would be fussier than retrying the notify until one
	// lands, so the notifier below sends until an observation arrives.
	notifier, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect notifier: %v", err)
	}
	defer func() { _ = notifier.Close(context.Background()) }()

	const jsonPayload = `{"id":7,"state":"done"}`
	const textPayload = "plain text, not json"

	first := notifyUntilSeen(t, ctx, notifier, out, "jobs", jsonPayload)
	if err := notify(ctx, notifier, "jobs", textPayload); err != nil {
		t.Fatalf("notify: %v", err)
	}
	second := receive(t, ctx, out)

	for i, tc := range []struct {
		obs  source.Observation
		want string
	}{{first, jsonPayload}, {second, textPayload}} {
		if string(tc.obs.Body) != tc.want {
			t.Errorf("observation %d Body = %q, want %q", i, tc.obs.Body, tc.want)
		}
		if tc.obs.Source != SourceKind {
			t.Errorf("observation %d Source = %q, want %q", i, tc.obs.Source, SourceKind)
		}
		if tc.obs.Target != "jobs" {
			t.Errorf("observation %d Target = %q, want the channel", i, tc.obs.Target)
		}
		if tc.obs.Meta["channel"] != "jobs" || tc.obs.Meta["mode"] != ModeListen {
			t.Errorf("observation %d Meta = %v", i, tc.obs.Meta)
		}
		if tc.obs.Meta["pid"] == "" || tc.obs.Meta["pid"] == "0" {
			t.Errorf("observation %d Meta[pid] = %q, want the notifying backend pid", i, tc.obs.Meta["pid"])
		}
		if tc.obs.At.IsZero() {
			t.Errorf("observation %d At is zero", i)
		}
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Errorf("Run after cancel = %v, want nil", err)
	}
}

// TestQueryModeEmitsRowsAsOneArray is the poll-mode guarantee: the whole
// result set is one observation whose body is a JSON array, so rows are items
// the engine can address.
func TestQueryModeEmitsRowsAsOneArray(t *testing.T) {
	dsn := startPostgres(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	setup, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect setup: %v", err)
	}
	if _, err := setup.Exec(ctx, `
		create table jobs (id int primary key, name text, note text);
		insert into jobs values (1, 'alpha', null), (2, 'beta', 'late');
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = setup.Close(ctx)

	src, err := New(Config{
		DSN:      dsn,
		Query:    "select id, name, note from jobs order by id",
		Interval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	out := make(chan source.Observation, 4)
	runErr := make(chan error, 1)
	go func() { runErr <- src.Run(ctx, out) }()

	obs := receive(t, ctx, out)
	if obs.Meta["mode"] != ModeQuery {
		t.Errorf("Meta[mode] = %q, want %q", obs.Meta["mode"], ModeQuery)
	}
	if obs.Meta["rows"] != "2" {
		t.Errorf("Meta[rows] = %q, want 2", obs.Meta["rows"])
	}
	if obs.Target != "select id, name, note from jobs order by id" {
		t.Errorf("Target = %q", obs.Target)
	}
	var items []map[string]any
	if err := json.Unmarshal(obs.Body, &items); err != nil {
		t.Fatalf("Body is not a JSON array of objects (%s): %v", obs.Body, err)
	}
	if len(items) != 2 {
		t.Fatalf("decoded %d rows, want 2", len(items))
	}
	if items[0]["name"] != "alpha" || items[1]["name"] != "beta" {
		t.Errorf("rows = %v", items)
	}
	if items[0]["note"] != nil {
		t.Errorf("null column rendered as %#v, want null", items[0]["note"])
	}

	cancel()
	if err := <-runErr; err != nil {
		t.Errorf("Run after cancel = %v, want nil", err)
	}
}

// notify sends one NOTIFY with payload on channel.
func notify(ctx context.Context, conn *pgx.Conn, channel, payload string) error {
	_, err := conn.Exec(ctx, "select pg_notify($1, $2)", channel, payload)
	return err
}

// notifyUntilSeen retries the NOTIFY until an observation comes back, which is
// how the test waits out the race between Run registering its LISTEN and the
// first notification being sent.
func notifyUntilSeen(t *testing.T, ctx context.Context, conn *pgx.Conn, out <-chan source.Observation, channel, payload string) source.Observation {
	t.Helper()
	for {
		if err := notify(ctx, conn, channel, payload); err != nil {
			t.Fatalf("notify: %v", err)
		}
		select {
		case obs := <-out:
			return obs
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("timed out waiting for the first notification")
		}
	}
}

// receive takes the next observation or fails the test.
func receive(t *testing.T, ctx context.Context, out <-chan source.Observation) source.Observation {
	t.Helper()
	select {
	case obs := <-out:
		return obs
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for an observation")
	case <-ctx.Done():
		t.Fatal("context cancelled waiting for an observation")
	}
	return source.Observation{}
}
