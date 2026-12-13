// Package ghsrc observes GitHub by polling one API endpoint on a fixed
// interval and reporting what changed as [source.Observation] values.
//
// A source watches exactly one thing — the check-run rollup of a pull request,
// its reviews, its comments, a repository's workflow runs or its releases —
// and every tick costs exactly one API call. Two transports can carry that
// call and both produce the identical observation:
//
//   - gh: the `gh` CLI (`gh api <path>`), inheriting whatever credentials the
//     user already gave `gh`. This is preferred when [Config.Transport] is
//     [TransportAuto] and `gh` is on PATH, because it needs no token of our
//     own.
//   - rest: net/http against the REST API, authenticating with
//     [Config.TokenValue]. A 401, or a 403 that is not a rate limit, is first
//     treated as a possibly rotated credential: with a [Config.Reresolve] func
//     configured the token is fetched again and the call retried once. A
//     second rejection is a [source.FatalError], as is any rejection under the
//     gh transport (no amount of waiting fixes it; the fix is `gh auth login`).
//
// # Baseline and emission
//
// Starting a watch must not replay history, so the first poll of a list
// endpoint only records what is already there and emits nothing. Checks are
// the exception: an agent that starts waiting on checks wants the answer even
// when it has already landed, so a first poll whose rollup is not pending
// emits immediately. Afterwards checks emit only when the rollup state
// changes, and list endpoints emit once per newly seen item.
//
// # Settle time
//
// GitHub's list endpoints do not guarantee that timestamps arrive in order: a
// review or a comment written during a slow write can surface after an item
// stamped later than it. A high-water timestamp would silently drop such an
// item forever, so this package instead remembers the identifiers it has
// already reported — a bounded, insertion-ordered set of the last
// [SeenLimit] ids per source — and emits anything whose id it has not seen,
// regardless of how its timestamp compares to its neighbours. The only item
// that can be missed is one that appears for the first time after its id has
// been evicted from that set, which takes [SeenLimit] newer items; in
// practice, an item is safe once it is more than two poll intervals old.
//
// In keeping with the source contract, this package holds no retry or backoff
// policy: network failures, 5xx and rate limits come back as plain retryable
// errors and the engine decides when to try again.
package ghsrc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaurus/internal/clock"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "github"

// DefaultAPIBase is the REST endpoint used when [Config.APIBase] is empty.
const DefaultAPIBase = "https://api.github.com"

// SeenLimit is how many item identifiers a source remembers per run. See the
// package documentation for why a bounded id set is used instead of a
// high-water timestamp.
const SeenLimit = 500

// BodyLimit caps the number of response bytes read from one API call.
const BodyLimit = 10 << 20

// MaxPerTryTimeout caps the default per-call timeout, so a long interval still
// gives up on a hung server in reasonable time.
const MaxPerTryTimeout = 30 * time.Second

// PageSize is the per_page value sent with every list call.
const PageSize = 100

// Event names the GitHub thing a source watches.
type Event string

// The events a source can watch.
const (
	// EventChecks watches the combined check-run state of a pull request.
	EventChecks Event = "checks"
	// EventReview watches reviews submitted on a pull request.
	EventReview Event = "review"
	// EventComment watches comments on a pull request or issue.
	EventComment Event = "comment"
	// EventWorkflowRun watches completed Actions workflow runs.
	EventWorkflowRun Event = "workflow-run"
	// EventRelease watches published releases.
	EventRelease Event = "release"
)

// Transport selects how API calls are made.
type Transport string

// The transports a source can use.
const (
	// TransportAuto uses the gh CLI when it is on PATH, else REST.
	TransportAuto Transport = "auto"
	// TransportGH always shells out to the gh CLI.
	TransportGH Transport = "gh"
	// TransportREST always calls the REST API over HTTP.
	TransportREST Transport = "rest"
)

// Rollup states reported in Meta["state"] for [EventChecks].
const (
	StateSuccess = "success"
	StateFailure = "failure"
	StatePending = "pending"
)

// Runner executes the gh CLI once and returns what it wrote. Tests inject a
// stub; production uses [ExecRunner].
type Runner func(ctx context.Context, args ...string) (stdout, stderr []byte, err error)

// repoPattern matches an "owner/name" repository slug.
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Config describes a GitHub polling source.
type Config struct {
	// Repo is the repository as "owner/name". It is required.
	Repo string
	// Event is the thing to watch. It is required and must be one of the
	// [Event] constants.
	Event Event
	// PR is the pull request (or issue) number. It is required for
	// [EventChecks], [EventReview] and [EventComment], and must be zero
	// for the repository-wide events.
	PR int
	// Workflow optionally restricts [EventWorkflowRun] to runs whose
	// workflow name, file name or path matches it.
	Workflow string
	// Interval is the delay between the start of one poll and the next. It
	// must be positive.
	Interval time.Duration
	// PerTryTimeout bounds a single API call. Non-positive means
	// min(Interval, [MaxPerTryTimeout]).
	PerTryTimeout time.Duration
	// Clock drives the poll ticker, the per-call timeout and observation
	// timestamps. Nil means the wall clock.
	Clock clock.Clock
	// Transport selects the API transport. Empty means [TransportAuto].
	Transport Transport
	// TokenValue is the resolved credential sent as a bearer token by the
	// REST transport. The gh transport inherits gh's own authentication
	// and ignores it.
	TokenValue string
	// Reresolve, when non-nil, fetches the credential again after GitHub
	// rejects it, so a rotated token takes effect without rebuilding the
	// source. REST transport only.
	Reresolve func() (string, error)
	// APIBase is the REST API root. Empty means [DefaultAPIBase]. Tests
	// and GitHub Enterprise point it elsewhere.
	APIBase string
	// Client issues REST requests. Nil means [http.DefaultClient].
	Client *http.Client
	// LookPath reports where an executable lives, used to decide whether
	// gh is available under [TransportAuto]. Nil means [exec.LookPath].
	LookPath func(file string) (string, error)
	// Runner executes the gh CLI. Nil means [ExecRunner].
	Runner Runner
	// SeenLimit overrides [SeenLimit] for the remembered-id set. It is
	// mainly a test knob.
	SeenLimit int
}

// Source polls one GitHub endpoint. It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate poll; see
	// [source.Poker].
	source.Kicker

	cfg       Config
	clk       clock.Clock
	client    *http.Client
	transport Transport
	runner    Runner
	apiBase   string
	timeout   time.Duration
	target    string
	token     string

	// seen remembers reported item ids; see the package documentation.
	seen *seenSet
	// baselined is false until the first successful poll has established
	// what already existed.
	baselined bool
	// lastState is the previous check rollup state, for [EventChecks].
	lastState string
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
//
// Under [TransportAuto] the decision between gh and REST is made here, once,
// so a source's transport never changes mid-run.
func New(cfg Config) (*Source, error) {
	if !repoPattern.MatchString(cfg.Repo) {
		return nil, fmt.Errorf("ghsrc: Repo must be %q, got %q", "owner/name", cfg.Repo)
	}
	switch cfg.Event {
	case EventChecks, EventReview, EventComment:
		if cfg.PR <= 0 {
			return nil, fmt.Errorf("ghsrc: event %q requires a positive PR, got %d", cfg.Event, cfg.PR)
		}
	case EventWorkflowRun, EventRelease:
		if cfg.PR != 0 {
			return nil, fmt.Errorf("ghsrc: event %q takes no PR, got %d", cfg.Event, cfg.PR)
		}
	case "":
		return nil, errors.New("ghsrc: Event is required")
	default:
		return nil, fmt.Errorf("ghsrc: unknown Event %q", cfg.Event)
	}
	if cfg.Workflow != "" && cfg.Event != EventWorkflowRun {
		return nil, fmt.Errorf("ghsrc: Workflow filter is only valid for event %q", EventWorkflowRun)
	}
	if cfg.Interval <= 0 {
		return nil, fmt.Errorf("ghsrc: Interval must be positive, got %s", cfg.Interval)
	}
	if cfg.PerTryTimeout < 0 {
		return nil, fmt.Errorf("ghsrc: negative PerTryTimeout %s", cfg.PerTryTimeout)
	}

	transport := cfg.Transport
	if transport == "" {
		transport = TransportAuto
	}
	lookPath := cfg.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	switch transport {
	case TransportGH, TransportREST:
		// An explicit choice is honoured as given; an injected runner
		// may stand in for a gh that is not on PATH.
	case TransportAuto:
		if _, err := lookPath("gh"); err == nil {
			transport = TransportGH
		} else {
			transport = TransportREST
		}
	default:
		return nil, fmt.Errorf("ghsrc: unknown Transport %q", cfg.Transport)
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.New()
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	runner := cfg.Runner
	if runner == nil {
		runner = ExecRunner
	}
	timeout := cfg.PerTryTimeout
	if timeout == 0 {
		timeout = min(cfg.Interval, MaxPerTryTimeout)
	}
	limit := cfg.SeenLimit
	if limit <= 0 {
		limit = SeenLimit
	}

	target := cfg.Repo
	if cfg.PR > 0 {
		target = fmt.Sprintf("%s#%d", cfg.Repo, cfg.PR)
	}

	return &Source{
		cfg:       cfg,
		clk:       clk,
		client:    client,
		transport: transport,
		runner:    runner,
		apiBase:   strings.TrimSuffix(orElse(cfg.APIBase, DefaultAPIBase), "/"),
		timeout:   timeout,
		target:    target,
		token:     cfg.TokenValue,
		seen:      newSeenSet(limit),
	}, nil
}

// orElse returns v when it is non-empty, else fallback.
func orElse(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// Identity returns a stable identifier such as "github:checks:owner/name#12".
//
// It never contains the credential.
func (s *Source) Identity() string {
	return SourceKind + ":" + string(s.cfg.Event) + ":" + s.target
}

// Transport reports which transport this source resolved to, which is useful
// in logs and is what the auto decision settled on.
func (s *Source) Transport() Transport { return s.transport }

// Run polls until ctx is done.
//
// The first poll goes out immediately and establishes the baseline; later ones
// are one interval apart. Rate limits, 5xx and network failures come back as
// retryable errors; a missing repository or a credential GitHub keeps refusing
// comes back as a [source.FatalError].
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
		for _, o := range obs {
			select {
			case out <- o:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// poll makes one API call and turns its payload into the observations it
// implies.
func (s *Source) poll(ctx context.Context) ([]source.Observation, error) {
	data, err := s.fetch(ctx, s.path())
	if err != nil {
		return nil, err
	}
	if s.cfg.Event == EventChecks {
		return s.checksObservations(data)
	}
	return s.listObservations(data)
}

// path returns the API path for this source's event, identical for both
// transports.
//
// Checks are read through the pull request's head ref rather than a resolved
// SHA so that the rollup still costs a single call.
func (s *Source) path() string {
	r := s.cfg.Repo
	switch s.cfg.Event {
	case EventChecks:
		return fmt.Sprintf("repos/%s/commits/refs/pull/%d/head/check-runs?per_page=%d", r, s.cfg.PR, PageSize)
	case EventReview:
		return fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=%d", r, s.cfg.PR, PageSize)
	case EventComment:
		return fmt.Sprintf("repos/%s/issues/%d/comments?per_page=%d", r, s.cfg.PR, PageSize)
	case EventWorkflowRun:
		return fmt.Sprintf("repos/%s/actions/runs?per_page=%d", r, PageSize)
	case EventRelease:
		return fmt.Sprintf("repos/%s/releases?per_page=%d", r, PageSize)
	}
	// Unreachable: New rejects every other event.
	return "repos/" + r
}

// checksObservations maps a check-runs payload to at most one observation.
//
// The rollup is emitted when it changes, and on the very first poll when it is
// already decided — an agent waiting on checks wants the answer even if the
// checks finished before it started looking.
func (s *Source) checksObservations(data []byte) ([]source.Observation, error) {
	var payload struct {
		TotalCount int        `json:"total_count"`
		CheckRuns  []checkRun `json:"check_runs"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("ghsrc: decode check-runs for %s: %w", s.target, err)
	}

	sum := rollup(s.cfg.Repo, s.cfg.PR, payload.CheckRuns)
	first := !s.baselined
	s.baselined = true
	prev := s.lastState
	s.lastState = sum.State

	if first {
		if sum.State == StatePending {
			// Nothing decided yet: record the baseline silently.
			return nil, nil
		}
	} else if sum.State == prev {
		return nil, nil
	}

	body, err := json.Marshal(sum)
	if err != nil {
		return nil, fmt.Errorf("ghsrc: encode check summary: %w", err)
	}
	meta := s.baseMeta()
	meta["state"] = sum.State
	meta["conclusion"] = sum.Conclusion
	meta["total"] = strconv.Itoa(sum.Total)
	if sum.HeadSHA != "" {
		meta["head_sha"] = sum.HeadSHA
	}
	id := fmt.Sprintf("checks:%s:%s:%s", s.target, sum.HeadSHA, sum.State)
	return []source.Observation{{
		Source: SourceKind,
		Target: s.target,
		At:     s.clk.Now(),
		ID:     id,
		Body:   body,
		Meta:   meta,
	}}, nil
}

// listObservations maps a list payload to one observation per item this source
// has not reported before, oldest first.
func (s *Source) listObservations(data []byte) ([]source.Observation, error) {
	items, err := s.decodeList(data)
	if err != nil {
		return nil, err
	}
	// Oldest first, with the id breaking ties, so emission order is
	// deterministic however GitHub happened to order the page.
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].at.Equal(items[j].at) {
			return items[i].at.Before(items[j].at)
		}
		return items[i].id < items[j].id
	})

	first := !s.baselined
	s.baselined = true

	var obs []source.Observation
	for _, it := range items {
		if s.seen.add(it.id) && !first {
			meta := s.baseMeta()
			for k, v := range it.meta {
				meta[k] = v
			}
			obs = append(obs, source.Observation{
				Source: SourceKind,
				Target: s.target,
				At:     s.clk.Now(),
				ID:     it.id,
				Body:   it.body,
				Meta:   meta,
			})
		}
	}
	return obs, nil
}

// decodeList turns a raw payload into the items its event implies. Bodies are
// re-marshalled from typed structs rather than passed through, so the gh and
// REST transports produce byte-identical observations.
func (s *Source) decodeList(data []byte) ([]item, error) {
	switch s.cfg.Event {
	case EventReview:
		return decodeReviews(data)
	case EventComment:
		return decodeComments(data)
	case EventWorkflowRun:
		return decodeRuns(data, s.cfg.Workflow)
	case EventRelease:
		return decodeReleases(data)
	}
	return nil, fmt.Errorf("ghsrc: unsupported event %q", s.cfg.Event)
}

// baseMeta returns the annotations every observation from this source carries.
func (s *Source) baseMeta() map[string]string {
	meta := map[string]string{
		"repo":  s.cfg.Repo,
		"event": string(s.cfg.Event),
	}
	if s.cfg.PR > 0 {
		meta["pr"] = strconv.Itoa(s.cfg.PR)
	}
	return meta
}

// fetch performs one API call over the configured transport.
func (s *Source) fetch(ctx context.Context, path string) ([]byte, error) {
	callCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	if s.transport == TransportGH {
		return s.fetchGH(callCtx, ctx, path)
	}
	return s.fetchREST(callCtx, ctx, path)
}

// withTimeout derives a context cancelled after the per-call timeout. The
// timer rides on the clock rather than on http.Client.Timeout, so a test clock
// controls it like every other wait in the program.
func (s *Source) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	callCtx, cancel := context.WithCancel(ctx)
	if s.timeout <= 0 {
		return callCtx, cancel
	}
	timer := s.clk.After(s.timeout)
	stop := make(chan struct{})
	go func() {
		select {
		case <-timer:
			cancel()
		case <-stop:
		}
	}()
	return callCtx, func() {
		close(stop)
		cancel()
	}
}

// fetchGH runs `gh api <path>`. parent is the un-timed context, used to tell a
// clean shutdown from a failure.
func (s *Source) fetchGH(ctx, parent context.Context, path string) ([]byte, error) {
	stdout, stderr, err := s.runner(ctx, "api", path, "--jq", ".")
	if err == nil {
		return stdout, nil
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	return nil, s.classifyGH(path, stderr, err)
}

// classifyGH turns a gh failure into either a retryable error or a fatal one.
//
// gh reports the HTTP status in its diagnostics, so the status drives the
// decision; anything we cannot read a status out of is assumed transient.
func (s *Source) classifyGH(path string, stderr []byte, err error) error {
	text := strings.TrimSpace(string(stderr))
	lower := strings.ToLower(text)
	detail := text
	if detail == "" {
		detail = err.Error()
	}
	switch {
	case strings.Contains(lower, "http 404") || strings.Contains(lower, "not found"):
		return source.Fatal(fmt.Errorf("ghsrc: gh api %s: not found: %s", path, detail))
	case strings.Contains(lower, "rate limit"):
		return fmt.Errorf("ghsrc: gh api %s: rate limited: %s", path, detail)
	case strings.Contains(lower, "http 401") || strings.Contains(lower, "http 403") ||
		strings.Contains(lower, "authentication") || strings.Contains(lower, "gh auth login"):
		return source.Fatal(fmt.Errorf("ghsrc: gh api %s: gh rejected the request (%s); run `gh auth login` to re-authenticate", path, detail))
	case strings.Contains(lower, "http 429"):
		return fmt.Errorf("ghsrc: gh api %s: rate limited: %s", path, detail)
	default:
		return fmt.Errorf("ghsrc: gh api %s: %s", path, detail)
	}
}

// fetchREST calls the REST API, re-resolving the credential once if GitHub
// rejects it.
func (s *Source) fetchREST(ctx, parent context.Context, path string) ([]byte, error) {
	data, status, err := s.tryREST(ctx, parent, path)
	if err != nil || !isAuthReject(status) {
		return data, err
	}

	if s.cfg.Reresolve == nil {
		return nil, source.Fatal(fmt.Errorf("ghsrc: GET %s: credentials rejected with %d", path, status))
	}
	token, rerr := s.cfg.Reresolve()
	if rerr != nil {
		return nil, source.Fatal(fmt.Errorf("ghsrc: GET %s: re-resolve credential after %d: %w", path, status, rerr))
	}
	s.token = token

	data, status, err = s.tryREST(ctx, parent, path)
	if err != nil {
		return nil, err
	}
	if isAuthReject(status) {
		return nil, source.Fatal(fmt.Errorf("ghsrc: GET %s: credentials rejected with %d after re-resolution", path, status))
	}
	return data, nil
}

// isAuthReject reports whether a status should trigger re-resolution. Only the
// caller that has already ruled out rate limiting sees a 403 here.
func isAuthReject(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// tryREST performs a single request. It returns the payload, the status it saw
// (zero for a transport failure) and, for anything that is not an
// authentication rejection, the error it implies.
func (s *Source) tryREST(ctx, parent context.Context, path string) ([]byte, int, error) {
	url := s.apiBase + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, source.Fatal(fmt.Errorf("ghsrc: build request for %s: %w", url, err))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if parent.Err() != nil {
			return nil, 0, parent.Err()
		}
		return nil, 0, fmt.Errorf("ghsrc: GET %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, BodyLimit))
	if err != nil {
		if parent.Err() != nil {
			return nil, resp.StatusCode, parent.Err()
		}
		return nil, resp.StatusCode, fmt.Errorf("ghsrc: GET %s: read body: %w", url, err)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return data, resp.StatusCode, nil
	case resp.StatusCode == http.StatusNotFound:
		return nil, resp.StatusCode, source.Fatal(fmt.Errorf("ghsrc: GET %s: not found", url))
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, resp.StatusCode, fmt.Errorf("ghsrc: GET %s: rate limited (429)%s", url, rateHint(resp.Header))
	case resp.StatusCode == http.StatusForbidden && isRateLimited(resp.Header, data):
		// GitHub spends 403 on exhausted rate limits as well as on
		// refused credentials; the headers tell them apart.
		return nil, resp.StatusCode, fmt.Errorf("ghsrc: GET %s: rate limited (403)%s", url, rateHint(resp.Header))
	case isAuthReject(resp.StatusCode):
		// Reported without an error so the caller can re-resolve.
		return nil, resp.StatusCode, nil
	case resp.StatusCode >= 500:
		return nil, resp.StatusCode, fmt.Errorf("ghsrc: GET %s: server error %d", url, resp.StatusCode)
	default:
		return nil, resp.StatusCode, fmt.Errorf("ghsrc: GET %s: unexpected status %d", url, resp.StatusCode)
	}
}

// isRateLimited reports whether a 403 is an exhausted quota rather than a
// refused credential.
func isRateLimited(h http.Header, body []byte) bool {
	if h.Get("Retry-After") != "" {
		return true
	}
	if rem := h.Get("X-RateLimit-Remaining"); rem != "" {
		if n, err := strconv.Atoi(rem); err == nil && n <= 0 {
			return true
		}
	}
	return bytes.Contains(bytes.ToLower(body), []byte("rate limit"))
}

// rateHint adds whatever the response said about when to come back.
func rateHint(h http.Header) string {
	if ra := h.Get("Retry-After"); ra != "" {
		return "; retry after " + ra + "s"
	}
	if reset := h.Get("X-RateLimit-Reset"); reset != "" {
		return "; limit resets at " + reset
	}
	return ""
}

// ExecRunner runs the real gh CLI, inheriting its authentication from the
// environment.
func ExecRunner(ctx context.Context, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}
