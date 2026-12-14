package ghsrc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/montitaur/internal/source"
	"github.com/peter-trerotola/montitaur/internal/source/ghsrc"
	"github.com/peter-trerotola/montitaur/internal/testkit"
)

const interval = time.Second

// resp is one scripted HTTP reply.
type resp struct {
	status  int
	body    string
	headers map[string]string
}

// script serves the given replies in order, repeating the last one for every
// further request, and records the paths it was asked for.
type script struct {
	mu    sync.Mutex
	plan  []resp
	calls int
	paths []string
}

func (s *script) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	i := min(s.calls, len(s.plan)-1)
	s.calls++
	s.paths = append(s.paths, r.URL.Path+"?"+r.URL.RawQuery)
	auth := r.Header.Get("Authorization")
	rep := s.plan[i]
	s.mu.Unlock()

	// Make the credential visible to tests that care about rotation.
	w.Header().Set("X-Seen-Authorization", auth)
	for k, v := range rep.headers {
		w.Header().Set(k, v)
	}
	status := rep.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(rep.body))
}

func (s *script) seenPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func (s *script) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// serve starts a server playing plan and returns it.
func serve(t *testing.T, plan ...resp) (*httptest.Server, *script) {
	t.Helper()
	sc := &script{plan: plan}
	srv := httptest.NewServer(sc)
	t.Cleanup(srv.Close)
	return srv, sc
}

// harness drives a source with a manual clock.
type harness struct {
	clk  *testkit.Clock
	out  chan source.Observation
	done chan error
	stop func()
}

func start(t *testing.T, cfg ghsrc.Config) (*ghsrc.Source, *harness) {
	t.Helper()
	clk := testkit.NewClock(time.Time{})
	cfg.Clock = clk
	if cfg.Interval == 0 {
		cfg.Interval = interval
	}
	if cfg.PerTryTimeout == 0 {
		// Tests drive time in whole intervals, which would otherwise
		// fire the per-call timeout alongside the next tick; the
		// timeout itself is exercised by the clock directly.
		cfg.PerTryTimeout = time.Hour
	}
	if cfg.LookPath == nil {
		// Default to REST so a machine with gh installed does not
		// change what the test exercises.
		cfg.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	}
	s, err := ghsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		clk:  clk,
		out:  make(chan source.Observation, 16),
		done: make(chan error, 1),
	}
	go func() { h.done <- s.Run(ctx, h.out) }()
	h.stop = cancel
	t.Cleanup(cancel)
	return s, h
}

// next advances the clock until an observation arrives. The retry loop closes
// a benign race: the source registers its next timer just after a poll, so a
// single Advance can land before there is any timer to fire.
func (h *harness) next(t *testing.T) source.Observation {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		h.clk.Advance(interval)
		select {
		case obs := <-h.out:
			return obs
		case err := <-h.done:
			t.Fatalf("Run returned early: %v", err)
		case <-time.After(2 * time.Millisecond):
		}
	}
	t.Fatal("no observation emitted after advancing the clock")
	return source.Observation{}
}

// quiet drives n further polls and fails if any of them emits anything.
//
// Each poll is waited for individually — the server's call counter is what says
// a poll happened — so a burst of clock advances can never skip past a
// scripted reply.
func (h *harness) quiet(t *testing.T, n int, sc *script) {
	t.Helper()
	for i := 0; i < n; i++ {
		want := sc.callCount() + 1
		deadline := time.Now().Add(time.Second)
		for sc.callCount() < want {
			if time.Now().After(deadline) {
				t.Fatalf("poll %d of %d never reached the server", i+1, n)
			}
			h.clk.Advance(interval)
			select {
			case obs := <-h.out:
				t.Fatalf("unexpected observation: %+v", obs)
			case err := <-h.done:
				t.Fatalf("Run returned early: %v", err)
			case <-time.After(2 * time.Millisecond):
			}
		}
		// Give the poll that just landed a moment to emit, so a
		// wrongly-emitting source is caught rather than raced past.
		select {
		case obs := <-h.out:
			t.Fatalf("unexpected observation: %+v", obs)
		case err := <-h.done:
			t.Fatalf("Run returned early: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// err advances the clock until Run returns, then reports its error.
func (h *harness) err(t *testing.T) error {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		h.clk.Advance(interval)
		select {
		case err := <-h.done:
			return err
		case obs := <-h.out:
			t.Fatalf("unexpected observation: %+v", obs)
		case <-time.After(2 * time.Millisecond):
		}
	}
	t.Fatal("Run did not return")
	return nil
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()
	cases := map[string]ghsrc.Config{
		"no repo":           {Event: ghsrc.EventRelease, Interval: interval},
		"repo without name": {Repo: "owner", Event: ghsrc.EventRelease, Interval: interval},
		"repo with space":   {Repo: "own er/x", Event: ghsrc.EventRelease, Interval: interval},
		"repo with path":    {Repo: "a/b/c", Event: ghsrc.EventRelease, Interval: interval},
		"no event":          {Repo: "o/n", Interval: interval},
		"unknown event":     {Repo: "o/n", Event: "merge", Interval: interval},
		"checks without PR": {Repo: "o/n", Event: ghsrc.EventChecks, Interval: interval},
		"review without PR": {Repo: "o/n", Event: ghsrc.EventReview, Interval: interval},
		"release with PR":   {Repo: "o/n", Event: ghsrc.EventRelease, PR: 3, Interval: interval},
		"workflow on PR":    {Repo: "o/n", Event: ghsrc.EventComment, PR: 3, Workflow: "ci", Interval: interval},
		"zero interval":     {Repo: "o/n", Event: ghsrc.EventRelease},
		"negative timeout":  {Repo: "o/n", Event: ghsrc.EventRelease, Interval: interval, PerTryTimeout: -time.Second},
		"bad transport":     {Repo: "o/n", Event: ghsrc.EventRelease, Interval: interval, Transport: "ssh"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ghsrc.New(cfg); err == nil {
				t.Fatal("New accepted an invalid config")
			}
		})
	}
}

func TestIdentityAndTransportSelection(t *testing.T) {
	t.Parallel()
	found := func(string) (string, error) { return "/usr/bin/gh", nil }
	missing := func(string) (string, error) { return "", errors.New("exec: \"gh\": not found") }

	cases := []struct {
		name          string
		cfg           ghsrc.Config
		wantIdentity  string
		wantTransport ghsrc.Transport
	}{
		{
			name:          "auto prefers gh when on PATH",
			cfg:           ghsrc.Config{Repo: "o/n", Event: ghsrc.EventChecks, PR: 7, Interval: interval, LookPath: found},
			wantIdentity:  "github:checks:o/n#7",
			wantTransport: ghsrc.TransportGH,
		},
		{
			name:          "works without gh",
			cfg:           ghsrc.Config{Repo: "o/n", Event: ghsrc.EventRelease, Interval: interval, LookPath: missing},
			wantIdentity:  "github:release:o/n",
			wantTransport: ghsrc.TransportREST,
		},
		{
			name:          "explicit rest ignores gh on PATH",
			cfg:           ghsrc.Config{Repo: "o/n", Event: ghsrc.EventReview, PR: 2, Interval: interval, Transport: ghsrc.TransportREST, LookPath: found},
			wantIdentity:  "github:review:o/n#2",
			wantTransport: ghsrc.TransportREST,
		},
		{
			name:          "explicit gh survives a missing binary",
			cfg:           ghsrc.Config{Repo: "o/n", Event: ghsrc.EventWorkflowRun, Interval: interval, Transport: ghsrc.TransportGH, LookPath: missing},
			wantIdentity:  "github:workflow-run:o/n",
			wantTransport: ghsrc.TransportGH,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ghsrc.New(tc.cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := s.Identity(); got != tc.wantIdentity {
				t.Errorf("Identity() = %q, want %q", got, tc.wantIdentity)
			}
			if got := s.Transport(); got != tc.wantTransport {
				t.Errorf("Transport() = %q, want %q", got, tc.wantTransport)
			}
		})
	}
}

// --- payload builders -------------------------------------------------------

func checkRuns(runs ...string) string {
	// Each run is "name:status:conclusion".
	var parts []string
	for _, r := range runs {
		f := strings.Split(r, ":")
		parts = append(parts, fmt.Sprintf(
			`{"id":1,"name":%q,"status":%q,"conclusion":%q,"head_sha":"deadbeef"}`, f[0], f[1], f[2]))
	}
	return fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, len(parts), strings.Join(parts, ","))
}

func reviewJSON(id int, login, state, at string) string {
	return fmt.Sprintf(`{"id":%d,"user":{"login":%q},"state":%q,"body":"lgtm","submitted_at":%q}`, id, login, state, at)
}

func commentJSON(id int, login, at string) string {
	return fmt.Sprintf(`{"id":%d,"user":{"login":%q},"body":"ping","created_at":%q,"updated_at":%q}`, id, login, at, at)
}

func runJSON(id int, name, path, status, conclusion, at string) string {
	return fmt.Sprintf(`{"id":%d,"name":%q,"path":%q,"status":%q,"conclusion":%q,"run_number":4,"head_branch":"main","updated_at":%q}`,
		id, name, path, status, conclusion, at)
}

func releaseJSON(id int, tag, at string) string {
	return fmt.Sprintf(`{"id":%d,"tag_name":%q,"name":%q,"draft":false,"prerelease":false,"published_at":%q}`, id, tag, tag, at)
}

func list(items ...string) string { return "[" + strings.Join(items, ",") + "]" }

// --- checks -----------------------------------------------------------------

func TestChecksEmitsImmediatelyWhenAlreadyDecided(t *testing.T) {
	t.Parallel()
	srv, sc := serve(t, resp{body: checkRuns("build:completed:success", "lint:completed:success")})
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventChecks, PR: 7, APIBase: srv.URL})

	obs := h.next(t)
	if obs.Source != "github" || obs.Target != "o/n#7" {
		t.Errorf("Source/Target = %q/%q", obs.Source, obs.Target)
	}
	if obs.Meta["state"] != "success" || obs.Meta["conclusion"] != "success" {
		t.Errorf("meta = %v", obs.Meta)
	}
	if obs.Meta["repo"] != "o/n" || obs.Meta["event"] != "checks" || obs.Meta["pr"] != "7" {
		t.Errorf("base meta missing: %v", obs.Meta)
	}
	if !strings.Contains(string(obs.Body), `"state":"success"`) {
		t.Errorf("body = %s", obs.Body)
	}
	if want := "/repos/o/n/commits/refs/pull/7/head/check-runs"; !strings.HasPrefix(sc.seenPaths()[0], want) {
		t.Errorf("path = %q, want prefix %q", sc.seenPaths()[0], want)
	}

	// A repeated identical rollup says nothing new.
	h.quiet(t, 2, sc)
}

func TestChecksBaselinePendingThenStateChanges(t *testing.T) {
	t.Parallel()
	srv, sc := serve(t,
		resp{body: checkRuns("build:in_progress:")},
		resp{body: checkRuns("build:in_progress:")},
		resp{body: checkRuns("build:completed:failure")},
		resp{body: checkRuns("build:completed:failure")},
	)
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventChecks, PR: 7, APIBase: srv.URL})

	// Pending at baseline: nothing to report yet. The first poll fires as
	// soon as Run starts, so only the second one needs driving here.
	h.quiet(t, 1, sc)

	obs := h.next(t)
	if obs.Meta["state"] != "failure" || obs.Meta["conclusion"] != "failure" {
		t.Errorf("meta = %v", obs.Meta)
	}
	if obs.ID != "checks:o/n#7:deadbeef:failure" {
		t.Errorf("ID = %q", obs.ID)
	}
	// Still failing: no further emission.
	h.quiet(t, 2, sc)
}

func TestChecksPendingWhileAnyRunUnfinished(t *testing.T) {
	t.Parallel()
	srv, sc := serve(t, resp{body: checkRuns("build:completed:success", "lint:queued:")})
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventChecks, PR: 7, APIBase: srv.URL})
	h.quiet(t, 2, sc)
}

// --- list events ------------------------------------------------------------

func TestListEventsBaselineThenNewItem(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		event    ghsrc.Event
		pr       int
		path     string
		baseline string
		updated  string
		wantID   string
		wantMeta map[string]string
	}{
		{
			name:     "review",
			event:    ghsrc.EventReview,
			pr:       7,
			path:     "/repos/o/n/pulls/7/reviews",
			baseline: list(reviewJSON(1, "ana", "COMMENTED", "2026-01-01T00:00:00Z")),
			updated: list(reviewJSON(1, "ana", "COMMENTED", "2026-01-01T00:00:00Z"),
				reviewJSON(2, "bo", "APPROVED", "2026-01-01T01:00:00Z")),
			wantID:   "2",
			wantMeta: map[string]string{"review_id": "2", "state": "APPROVED", "user": "bo"},
		},
		{
			name:     "comment",
			event:    ghsrc.EventComment,
			pr:       7,
			path:     "/repos/o/n/issues/7/comments",
			baseline: list(commentJSON(10, "ana", "2026-01-01T00:00:00Z")),
			updated:  list(commentJSON(10, "ana", "2026-01-01T00:00:00Z"), commentJSON(11, "bo", "2026-01-01T01:00:00Z")),
			wantID:   "11",
			wantMeta: map[string]string{"comment_id": "11", "user": "bo"},
		},
		{
			name:  "workflow-run",
			event: ghsrc.EventWorkflowRun,
			path:  "/repos/o/n/actions/runs",
			baseline: fmt.Sprintf(`{"total_count":1,"workflow_runs":[%s]}`,
				runJSON(100, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T00:00:00Z")),
			updated: fmt.Sprintf(`{"total_count":2,"workflow_runs":[%s,%s]}`,
				runJSON(100, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T00:00:00Z"),
				runJSON(101, "CI", ".github/workflows/ci.yml", "completed", "failure", "2026-01-01T01:00:00Z")),
			wantID:   "101",
			wantMeta: map[string]string{"run_id": "101", "conclusion": "failure", "workflow": "CI"},
		},
		{
			name:     "release",
			event:    ghsrc.EventRelease,
			path:     "/repos/o/n/releases",
			baseline: list(releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z")),
			updated:  list(releaseJSON(51, "v1.1.0", "2026-01-01T01:00:00Z"), releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z")),
			wantID:   "51",
			wantMeta: map[string]string{"release_id": "51", "tag": "v1.1.0", "draft": "false", "prerelease": "false"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sc := serve(t,
				resp{body: tc.baseline},
				resp{body: tc.baseline},
				resp{body: tc.updated},
			)
			_, h := start(t, ghsrc.Config{Repo: "o/n", Event: tc.event, PR: tc.pr, APIBase: srv.URL})

			// Baseline: what already existed is not replayed.
			h.quiet(t, 1, sc)

			obs := h.next(t)
			if obs.ID != tc.wantID {
				t.Errorf("ID = %q, want %q", obs.ID, tc.wantID)
			}
			if obs.Source != "github" {
				t.Errorf("Source = %q", obs.Source)
			}
			wantTarget := "o/n"
			if tc.pr > 0 {
				wantTarget = fmt.Sprintf("o/n#%d", tc.pr)
			}
			if obs.Target != wantTarget {
				t.Errorf("Target = %q, want %q", obs.Target, wantTarget)
			}
			for k, v := range tc.wantMeta {
				if obs.Meta[k] != v {
					t.Errorf("Meta[%q] = %q, want %q", k, obs.Meta[k], v)
				}
			}
			if obs.Meta["repo"] != "o/n" || obs.Meta["event"] != string(tc.event) {
				t.Errorf("base meta = %v", obs.Meta)
			}
			if len(obs.Body) == 0 || !json.Valid(obs.Body) {
				t.Errorf("Body = %q, want valid JSON", obs.Body)
			}
			if !strings.HasPrefix(sc.seenPaths()[0], tc.path) {
				t.Errorf("path = %q, want prefix %q", sc.seenPaths()[0], tc.path)
			}
			// The same item is never reported twice.
			h.quiet(t, 2, sc)
		})
	}
}

func TestOutOfOrderItemIsStillCaught(t *testing.T) {
	t.Parallel()
	// Comment 11 is stamped *before* comment 12 but only surfaces after it:
	// a timestamp watermark would lose it, the seen-set does not.
	base := list(commentJSON(10, "ana", "2026-01-01T00:00:00Z"))
	withLater := list(
		commentJSON(10, "ana", "2026-01-01T00:00:00Z"),
		commentJSON(12, "cy", "2026-01-01T02:00:00Z"))
	withStraggler := list(
		commentJSON(10, "ana", "2026-01-01T00:00:00Z"),
		commentJSON(11, "bo", "2026-01-01T01:00:00Z"),
		commentJSON(12, "cy", "2026-01-01T02:00:00Z"))

	srv, sc := serve(t,
		resp{body: base},
		resp{body: base},
		resp{body: withLater},
		resp{body: withStraggler},
	)
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventComment, PR: 7, APIBase: srv.URL})

	h.quiet(t, 1, sc)
	if obs := h.next(t); obs.ID != "12" {
		t.Fatalf("first emission ID = %q, want 12", obs.ID)
	}
	if obs := h.next(t); obs.ID != "11" {
		t.Fatalf("straggler ID = %q, want 11", obs.ID)
	}
	h.quiet(t, 2, sc)
}

func TestSeenSetIsBounded(t *testing.T) {
	t.Parallel()
	// With room for one id, the baseline item is evicted by the next one
	// and so is reported again when it reappears. This is the documented
	// limit of the bounded set.
	a := commentJSON(1, "ana", "2026-01-01T00:00:00Z")
	b := commentJSON(2, "bo", "2026-01-01T01:00:00Z")
	srv, sc := serve(t,
		resp{body: list(a)},
		resp{body: list(a)},
		resp{body: list(a, b)},
		resp{body: list(a, b)},
	)
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventComment, PR: 7, APIBase: srv.URL, SeenLimit: 1})

	h.quiet(t, 1, sc)
	if obs := h.next(t); obs.ID != "2" {
		t.Fatalf("ID = %q, want 2", obs.ID)
	}
	// Id 1 has been evicted, so the next page restates it.
	if obs := h.next(t); obs.ID != "1" {
		t.Fatalf("ID = %q, want the evicted 1 restated", obs.ID)
	}
}

func TestWorkflowFilterAndIncompleteRuns(t *testing.T) {
	t.Parallel()
	body := func(extra ...string) string {
		items := append([]string{
			runJSON(100, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T00:00:00Z"),
		}, extra...)
		return fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`, len(items), strings.Join(items, ","))
	}
	srv, sc := serve(t,
		resp{body: body()},
		resp{body: body()},
		// A run of another workflow and an unfinished CI run: neither is
		// an answer for a watch filtered to CI.
		resp{body: body(
			runJSON(200, "Release", ".github/workflows/release.yml", "completed", "success", "2026-01-01T01:00:00Z"),
			runJSON(201, "CI", ".github/workflows/ci.yml", "in_progress", "", "2026-01-01T02:00:00Z"),
		)},
		// Now it finished.
		resp{body: body(
			runJSON(200, "Release", ".github/workflows/release.yml", "completed", "success", "2026-01-01T01:00:00Z"),
			runJSON(201, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T02:00:00Z"),
		)},
	)
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventWorkflowRun, Workflow: "ci.yml", APIBase: srv.URL})

	h.quiet(t, 2, sc)
	obs := h.next(t)
	if obs.ID != "201" || obs.Meta["workflow"] != "CI" || obs.Meta["conclusion"] != "success" {
		t.Fatalf("obs = %+v, meta %v", obs, obs.Meta)
	}
}

// --- errors -----------------------------------------------------------------

func TestRetryableAndFatalStatuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		reply     resp
		wantFatal bool
		wantText  string
	}{
		{
			name:     "429 is retryable",
			reply:    resp{status: http.StatusTooManyRequests, body: `{}`, headers: map[string]string{"Retry-After": "60"}},
			wantText: "rate limited",
		},
		{
			name: "403 with exhausted quota is retryable",
			reply: resp{status: http.StatusForbidden, body: `{"message":"API rate limit exceeded"}`,
				headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "99"}},
			wantText: "rate limited",
		},
		{
			name:     "500 is retryable",
			reply:    resp{status: http.StatusInternalServerError, body: `{}`},
			wantText: "server error",
		},
		{
			name:      "404 is fatal",
			reply:     resp{status: http.StatusNotFound, body: `{"message":"Not Found"}`},
			wantFatal: true,
			wantText:  "not found",
		},
		{
			name:      "401 without reresolve is fatal",
			reply:     resp{status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`},
			wantFatal: true,
			wantText:  "credentials rejected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, tc.reply)
			_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL})
			err := h.err(t)
			if err == nil {
				t.Fatal("Run returned nil, want an error")
			}
			if got := source.IsFatal(err); got != tc.wantFatal {
				t.Errorf("IsFatal = %v, want %v (err: %v)", got, tc.wantFatal, err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("err = %v, want it to mention %q", err, tc.wantText)
			}
		})
	}
}

func TestNetworkFailureIsRetryable(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, resp{body: `[]`})
	base := srv.URL
	srv.Close()
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventRelease, APIBase: base})
	err := h.err(t)
	if err == nil || source.IsFatal(err) {
		t.Fatalf("err = %v, want a retryable error", err)
	}
}

func TestAuthReresolvesOnce(t *testing.T) {
	t.Parallel()
	srv, sc := serve(t,
		resp{status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`},
		resp{body: list(releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z"))},
		resp{body: list(releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z"))},
		resp{body: list(releaseJSON(51, "v1.1.0", "2026-01-01T01:00:00Z"), releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z"))},
	)
	var calls int
	_, h := start(t, ghsrc.Config{
		Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL,
		TokenValue: "stale",
		Reresolve:  func() (string, error) { calls++; return "fresh", nil },
	})

	// The retry after re-resolution establishes the baseline, so the next
	// new release is what we see.
	obs := h.next(t)
	if obs.ID != "51" {
		t.Fatalf("ID = %q, want 51", obs.ID)
	}
	if calls != 1 {
		t.Errorf("Reresolve called %d times, want 1", calls)
	}
	if n := sc.callCount(); n < 2 {
		t.Errorf("server saw %d calls, want the rejected one plus a retry", n)
	}
}

func TestAuthFatalAfterSecondRejection(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, resp{status: http.StatusForbidden, body: `{"message":"Bad credentials"}`})
	_, h := start(t, ghsrc.Config{
		Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL,
		TokenValue: "stale",
		Reresolve:  func() (string, error) { return "also-stale", nil },
	})
	err := h.err(t)
	if !source.IsFatal(err) {
		t.Fatalf("err = %v, want fatal", err)
	}
	if !strings.Contains(err.Error(), "after re-resolution") {
		t.Errorf("err = %v", err)
	}
}

func TestReresolveFailureIsFatal(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, resp{status: http.StatusUnauthorized, body: `{}`})
	_, h := start(t, ghsrc.Config{
		Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL,
		Reresolve: func() (string, error) { return "", errors.New("vault down") },
	})
	err := h.err(t)
	if !source.IsFatal(err) || !strings.Contains(err.Error(), "vault down") {
		t.Fatalf("err = %v, want a fatal re-resolve failure", err)
	}
}

// --- gh transport -----------------------------------------------------------

// ghRunner returns a Runner that replies with the given stdout for every call,
// recording the arguments it was given.
func ghRunner(stdout string, args *[][]string, mu *sync.Mutex) ghsrc.Runner {
	return func(_ context.Context, a ...string) ([]byte, []byte, error) {
		mu.Lock()
		*args = append(*args, a)
		mu.Unlock()
		return []byte(stdout), nil, nil
	}
}

func TestGHTransportMatchesREST(t *testing.T) {
	t.Parallel()
	payloads := map[ghsrc.Event]struct {
		pr               int
		baseline, update string
	}{
		ghsrc.EventChecks: {
			pr:       7,
			baseline: checkRuns("build:in_progress:"),
			update:   checkRuns("build:completed:success"),
		},
		ghsrc.EventReview: {
			pr:       7,
			baseline: list(reviewJSON(1, "ana", "COMMENTED", "2026-01-01T00:00:00Z")),
			update:   list(reviewJSON(1, "ana", "COMMENTED", "2026-01-01T00:00:00Z"), reviewJSON(2, "bo", "APPROVED", "2026-01-01T01:00:00Z")),
		},
		ghsrc.EventComment: {
			pr:       7,
			baseline: list(commentJSON(10, "ana", "2026-01-01T00:00:00Z")),
			update:   list(commentJSON(10, "ana", "2026-01-01T00:00:00Z"), commentJSON(11, "bo", "2026-01-01T01:00:00Z")),
		},
		ghsrc.EventWorkflowRun: {
			baseline: fmt.Sprintf(`{"total_count":1,"workflow_runs":[%s]}`, runJSON(100, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T00:00:00Z")),
			update: fmt.Sprintf(`{"total_count":2,"workflow_runs":[%s,%s]}`,
				runJSON(100, "CI", ".github/workflows/ci.yml", "completed", "success", "2026-01-01T00:00:00Z"),
				runJSON(101, "CI", ".github/workflows/ci.yml", "completed", "failure", "2026-01-01T01:00:00Z")),
		},
		ghsrc.EventRelease: {
			baseline: list(releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z")),
			update:   list(releaseJSON(50, "v1.0.0", "2026-01-01T00:00:00Z"), releaseJSON(51, "v1.1.0", "2026-01-01T01:00:00Z")),
		},
	}

	for _, event := range []ghsrc.Event{ghsrc.EventChecks, ghsrc.EventReview, ghsrc.EventComment, ghsrc.EventWorkflowRun, ghsrc.EventRelease} {
		p := payloads[event]
		t.Run(string(event), func(t *testing.T) {
			// REST: the first reply is the baseline, later ones the
			// update.
			srv, _ := serve(t, resp{body: p.baseline}, resp{body: p.baseline}, resp{body: p.update})
			_, rest := start(t, ghsrc.Config{Repo: "o/n", Event: event, PR: p.pr, APIBase: srv.URL, Transport: ghsrc.TransportREST})
			restObs := rest.next(t)

			// gh: the stubbed CLI returns the very same JSON. The
			// first two calls are the baseline, then the update, so
			// both transports see the same sequence.
			var mu sync.Mutex
			var callCount int
			runner := func(_ context.Context, _ ...string) ([]byte, []byte, error) {
				mu.Lock()
				defer mu.Unlock()
				callCount++
				if callCount <= 2 {
					return []byte(p.baseline), nil, nil
				}
				return []byte(p.update), nil, nil
			}
			_, gh := start(t, ghsrc.Config{
				Repo: "o/n", Event: event, PR: p.pr,
				Transport: ghsrc.TransportGH, Runner: runner,
			})
			ghObs := gh.next(t)

			// The timestamp is whatever tick the observation landed
			// on, which the two harnesses reach independently; every
			// other field must match byte for byte.
			if restObs.At.IsZero() || ghObs.At.IsZero() {
				t.Errorf("At is zero: rest %v, gh %v", restObs.At, ghObs.At)
			}
			restObs.At, ghObs.At = time.Time{}, time.Time{}
			if !reflect.DeepEqual(restObs, ghObs) {
				t.Errorf("transport parity broken:\n rest = %+v\n   gh = %+v", restObs, ghObs)
			}
		})
	}
}

func TestGHTransportCallsAPIWithTheSamePath(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var args [][]string
	_, h := start(t, ghsrc.Config{
		Repo: "o/n", Event: ghsrc.EventChecks, PR: 7,
		Transport: ghsrc.TransportGH,
		Runner:    ghRunner(checkRuns("build:completed:success"), &args, &mu),
	})
	if obs := h.next(t); obs.Meta["state"] != "success" {
		t.Fatalf("meta = %v", obs.Meta)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(args) == 0 {
		t.Fatal("runner was never called")
	}
	got := args[0]
	if got[0] != "api" || !strings.HasPrefix(got[1], "repos/o/n/commits/refs/pull/7/head/check-runs") {
		t.Errorf("gh args = %v", got)
	}
}

func TestGHTransportErrorClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		stderr    string
		wantFatal bool
		wantText  string
	}{
		{
			name:      "not found",
			stderr:    "gh: Not Found (HTTP 404)",
			wantFatal: true,
			wantText:  "not found",
		},
		{
			name:      "unauthenticated",
			stderr:    "gh: Bad credentials (HTTP 401)",
			wantFatal: true,
			wantText:  "gh auth login",
		},
		{
			name:     "rate limited",
			stderr:   "gh: API rate limit exceeded (HTTP 403)",
			wantText: "rate limited",
		},
		{
			name:     "transport failure",
			stderr:   "dial tcp: lookup api.github.com: no such host",
			wantText: "no such host",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := func(_ context.Context, _ ...string) ([]byte, []byte, error) {
				return nil, []byte(tc.stderr), errors.New("exit status 1")
			}
			_, h := start(t, ghsrc.Config{
				Repo: "o/n", Event: ghsrc.EventRelease,
				Transport: ghsrc.TransportGH, Runner: runner,
			})
			err := h.err(t)
			if err == nil {
				t.Fatal("Run returned nil, want an error")
			}
			if got := source.IsFatal(err); got != tc.wantFatal {
				t.Errorf("IsFatal = %v, want %v (err: %v)", got, tc.wantFatal, err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("err = %v, want it to mention %q", err, tc.wantText)
			}
		})
	}
}

func TestMalformedPayloadIsReported(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, resp{body: `{"not":"a list"}`})
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL})
	if err := h.err(t); err == nil || !strings.Contains(err.Error(), "decode releases") {
		t.Fatalf("err = %v, want a decode failure", err)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, resp{body: `[]`})
	_, h := start(t, ghsrc.Config{Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL})
	h.stop()
	select {
	case err := <-h.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestPerCallTimeoutIsRetryable(t *testing.T) {
	t.Parallel()
	// A server that never answers until the test lets it go: the per-call
	// timeout rides on the clock, so advancing time is what gives up.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)

	clk := testkit.NewClock(time.Time{})
	s, err := ghsrc.New(ghsrc.Config{
		Repo: "o/n", Event: ghsrc.EventRelease, APIBase: srv.URL,
		Interval: time.Minute, PerTryTimeout: interval, Clock: clk,
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, make(chan source.Observation, 1)) }()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		clk.Advance(interval)
		select {
		case err := <-done:
			if err == nil || source.IsFatal(err) {
				t.Fatalf("err = %v, want a retryable timeout error", err)
			}
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
	t.Fatal("the per-call timeout never fired")
}
