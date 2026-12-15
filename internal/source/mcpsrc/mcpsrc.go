package mcpsrc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/peter-trerotola/monitaur/internal/clock"
	"github.com/peter-trerotola/monitaur/internal/source"
)

// SourceKind is the value every observation carries in its Source field.
const SourceKind = "mcp"

// TokenPlaceholder is the template a header value may contain to have the
// resolved credential substituted for it, so that a header can be written as
// `Authorization: Bearer {token}` without the value ever being in the config.
const TokenPlaceholder = "{token}"

// DefaultCallTimeout bounds one tools/call. An MCP tool is usually a wrapped
// API request, so a tick that has not come back in half a minute is stuck
// rather than slow.
const DefaultCallTimeout = 30 * time.Second

// DefaultConnectTimeout bounds the handshake: starting the server process,
// initialize, and the tools/list that proves the tool exists.
const DefaultConnectTimeout = 30 * time.Second

// clientName and clientVersion identify monitaur to the server. A server
// that logs its clients should be able to see who is polling it.
const (
	clientName    = "monitaur"
	clientVersion = "1"
)

// Config describes an mcp source.
//
// Exactly one transport must be named: ServerCmd or ServerArgv for a local
// stdio server, or URL for a streamable-HTTP one. A `--config-ref` is not a
// third transport — [LoadConfigRef] reads the referenced entry and fills in
// one of these.
type Config struct {
	// ServerCmd is a shell command line that starts a stdio MCP server,
	// such as `npx -y @modelcontextprotocol/server-github`.
	ServerCmd string
	// ServerArgv is the same server given as an argument vector, with no
	// shell involved.
	ServerArgv []string
	// URL is the endpoint of a streamable-HTTP MCP server.
	URL string

	// Tool is the name of the tool called on every tick. It is required.
	Tool string
	// Args is the tool's arguments as a JSON object. Empty means no
	// arguments.
	Args string

	// ServerName labels the server in observations and errors. It defaults
	// to the name the server reports at initialize, and falls back to the
	// transport's own shape.
	ServerName string

	// Env is the environment a stdio server is started with, on top of the
	// minimal base and EnvPass. Values are already resolved: the command
	// layer refuses a literal credential and resolves a reference before
	// it reaches here.
	Env map[string]string
	// EnvPass lists parent environment variables forwarded to a stdio
	// server in addition to the minimal base. Everything else in the
	// parent environment is stripped, so secrets are not inherited by
	// accident.
	EnvPass []string

	// Headers are request headers for the HTTP transport. A value
	// containing [TokenPlaceholder] has TokenValue substituted into it.
	Headers map[string]string
	// TokenValue is the resolved credential substituted for
	// [TokenPlaceholder].
	TokenValue string
	// Reresolve, when non-nil, fetches the credential again after the
	// server refuses it, which is how a rotated token takes effect without
	// restarting the process. It is typically (secret.Resolved).Reresolve.
	Reresolve func() (string, error)

	// OAuth, when non-nil, authenticates the HTTP transport with a login a
	// person completed earlier ([StoredOAuth]). It is used instead of
	// Headers' Authorization, never alongside it, and it never starts a
	// login of its own.
	OAuth auth.OAuthHandler

	// Interval is the delay between the start of one call and the next. It
	// must be positive.
	Interval time.Duration
	// CallTimeout bounds one tools/call. Non-positive means
	// [DefaultCallTimeout].
	CallTimeout time.Duration
	// ConnectTimeout bounds the handshake. Non-positive means
	// [DefaultConnectTimeout].
	ConnectTimeout time.Duration
	// Clock is the time source for ticking, timeouts and timestamps. It
	// defaults to the wall clock.
	Clock clock.Clock
}

// Source calls one MCP tool on an interval and emits one observation per call.
//
// It satisfies [source.Source].
type Source struct {
	// Kicker lets an operator trigger an immediate poll; see
	// [source.Poker].
	source.Kicker

	cfg  Config
	clk  clock.Clock
	argv []string
	args map[string]any
	env  []string
	// target is "tool@server", the thing this source observes.
	target string
	// token is the credential in force, replaced in place when a refused
	// one is re-resolved.
	token string
	// reresolved records that the one permitted re-resolution has been
	// spent, so a second refusal is fatal rather than an endless loop.
	reresolved bool
}

var _ source.Source = (*Source)(nil)

// New validates cfg and returns the source it describes.
func New(cfg Config) (*Source, error) {
	named := 0
	for _, set := range []bool{cfg.ServerCmd != "", len(cfg.ServerArgv) != 0, cfg.URL != ""} {
		if set {
			named++
		}
	}
	switch {
	case named == 0:
		return nil, errors.New("mcpsrc: one of ServerCmd, ServerArgv or URL is required")
	case named > 1:
		return nil, errors.New("mcpsrc: ServerCmd, ServerArgv and URL are mutually exclusive")
	case strings.TrimSpace(cfg.Tool) == "":
		return nil, errors.New("mcpsrc: Tool is required")
	case cfg.Interval <= 0:
		return nil, fmt.Errorf("mcpsrc: Interval must be positive, got %s", cfg.Interval)
	}

	args, err := parseArgs(cfg.Args)
	if err != nil {
		return nil, err
	}

	s := &Source{
		cfg:   cfg,
		clk:   cfg.Clock,
		args:  args,
		token: cfg.TokenValue,
	}
	if s.clk == nil {
		s.clk = clock.New()
	}

	switch {
	case cfg.URL != "":
		if !strings.HasPrefix(cfg.URL, "http://") && !strings.HasPrefix(cfg.URL, "https://") {
			return nil, fmt.Errorf("mcpsrc: URL must be http or https, got %q", cfg.URL)
		}
	case cfg.ServerCmd != "":
		s.argv = shellArgv(cfg.ServerCmd)
	default:
		s.argv = cfg.ServerArgv
		if strings.TrimSpace(s.argv[0]) == "" {
			return nil, errors.New("mcpsrc: empty server command name")
		}
	}
	if s.argv != nil {
		s.env = childEnv(cfg.EnvPass, cfg.Env)
	}

	s.target = strings.TrimSpace(cfg.Tool) + "@" + s.serverLabel()
	return s, nil
}

// serverLabel is the name the server is known by before it has had a chance to
// introduce itself: what the user wrote, or the endpoint they pointed at.
func (s *Source) serverLabel() string {
	if n := strings.TrimSpace(s.cfg.ServerName); n != "" {
		return n
	}
	if s.cfg.URL != "" {
		return s.cfg.URL
	}
	if s.cfg.ServerCmd != "" {
		return s.cfg.ServerCmd
	}
	return strings.Join(s.cfg.ServerArgv, " ")
}

// parseArgs reads the tool arguments. They must be a JSON object: the protocol
// says a tool's arguments are a map, and an array or a bare scalar is a
// mistake worth naming before the first call rather than after it.
func parseArgs(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, fmt.Errorf("mcpsrc: tool arguments must be a JSON object: %w", err)
	}
	return args, nil
}

// Identity returns a stable identifier such as
// `mcp:list_issues@linear-server`.
func (s *Source) Identity() string { return SourceKind + ":" + s.target }

// Run connects to the server and then ticks until ctx is done, emitting one
// observation per completed call.
//
// The session is established once and reused: an MCP connection is a stateful
// session, and reconnecting per tick would re-pay the handshake and, for a
// stdio server, restart the process. A session that drops is returned as a
// plain error so the engine reconnects after a backoff, which is the same
// shape every streaming source has.
func (s *Source) Run(ctx context.Context, out chan<- source.Observation) error {
	sess, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close() }()

	protocol := ""
	if res := sess.InitializeResult(); res != nil {
		protocol = res.ProtocolVersion
		if strings.TrimSpace(s.cfg.ServerName) == "" && res.ServerInfo != nil && res.ServerInfo.Name != "" {
			// The server introduced itself, so the observation can
			// name it rather than the command line that started it.
			s.target = strings.TrimSpace(s.cfg.Tool) + "@" + res.ServerInfo.Name
		}
	}

	if err := s.checkTool(ctx, sess); err != nil {
		return err
	}

	// The first tick fires immediately; later ones are one interval apart.
	tick := s.clk.After(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			tick = s.clk.After(s.cfg.Interval)
		case <-s.Kicked():
			// An operator poked --check: call now, and restart the
			// cadence from here.
			tick = s.clk.After(s.cfg.Interval)
		}

		obs, err := s.callOnce(ctx, sess, protocol)
		if err != nil {
			return err
		}
		select {
		case out <- *obs:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// connect establishes one session, bounded by the connect timeout.
func (s *Source) connect(ctx context.Context) (*mcpsdk.ClientSession, error) {
	timeout := s.cfg.ConnectTimeout
	if timeout <= 0 {
		timeout = DefaultConnectTimeout
	}
	connectCtx, cancel := s.withTimeout(ctx, timeout)
	defer cancel()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: clientName, Version: clientVersion}, nil)
	sess, err := client.Connect(connectCtx, s.transport(), nil)
	if err == nil {
		return sess, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A refused credential gets its one re-resolution here too: a token
	// that expired between the last run and this one is the common case,
	// and it would otherwise take a restart to pick the new one up.
	if classify(err) == kindAuth && s.canReresolve() {
		if rerr := s.reresolve(); rerr != nil {
			return nil, source.Fatal(fmt.Errorf("mcpsrc: %s: re-resolve credential after the server refused it: %w", s.target, rerr))
		}
		retryCtx, retryCancel := s.withTimeout(ctx, timeout)
		defer retryCancel()
		sess, err = client.Connect(retryCtx, s.transport(), nil)
		if err == nil {
			return sess, nil
		}
	}
	return nil, s.connectError(err)
}

// connectError decides how a failed handshake should be reported.
//
// For a stdio server the process is ours and we have just started it, so a
// session that closed during initialize is a configuration problem — a command
// that is not installed, a server that exits on a missing variable — and it
// will go the same way on every retry. That is fatal, for the same reason
// execsrc treats a command it cannot start as fatal. A *running* session that
// drops later is still retryable: restarting a server that crashed is exactly
// what the engine's backoff is for.
//
// For an endpoint none of that holds: it may be mid-deploy, so a failed
// connection stays retryable.
func (s *Source) connectError(err error) error {
	if s.argv == nil {
		return s.wrap("connect", err)
	}
	switch classify(err) {
	case kindSession, kindUnstartable:
		return source.Fatal(fmt.Errorf(
			"mcpsrc: connect: the server %q exited during the handshake: %w; "+
				"run the command by hand to see why — a missing executable and a missing "+
				"environment variable both look like this", s.serverLabel(), err))
	default:
		return s.wrap("connect", err)
	}
}

// transport builds a fresh transport for one connection attempt. It is not
// reusable: a CommandTransport holds the exec.Cmd it will start, and an
// exec.Cmd cannot be started twice.
func (s *Source) transport() mcpsdk.Transport {
	if s.argv != nil {
		//nolint:gosec // starting a configured server command is the point
		cmd := exec.Command(s.argv[0], s.argv[1:]...)
		cmd.Env = s.env
		// The server's own diagnostics go to the parent's stderr, where
		// they are visible when a wait will not start but are never
		// mixed into the event stream on stdout.
		cmd.Stderr = os.Stderr
		return &mcpsdk.CommandTransport{Command: cmd}
	}
	return &mcpsdk.StreamableClientTransport{
		Endpoint:   s.cfg.URL,
		HTTPClient: &http.Client{Transport: &headerTransport{src: s}},
		// Wave 1 polls with tools/call; it needs no server-initiated
		// messages, and a server that answers GET poorly is common
		// enough that asking for the stream would cost more than it
		// returns. Subscriptions will turn this back on.
		DisableStandaloneSSE: true,
		OAuthHandler:         s.cfg.OAuth,
	}
}

// headerTransport adds the configured headers, with the credential
// substituted, to every request the streamable transport makes. It reads the
// token off the source so that a re-resolution takes effect on the next
// connection without rebuilding anything.
type headerTransport struct {
	src *Source
}

// RoundTrip implements [http.RoundTripper].
func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(t.src.cfg.Headers) > 0 {
		// The request is cloned because a RoundTripper must not modify
		// the request it is given.
		req = req.Clone(req.Context())
		for k, v := range t.src.cfg.Headers {
			req.Header.Set(k, strings.ReplaceAll(v, TokenPlaceholder, t.src.token))
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

// checkTool confirms the tool exists before the first tick, so that a typo is
// a fatal error naming the tools that do exist rather than a stream of
// identical failures.
func (s *Source) checkTool(ctx context.Context, sess *mcpsdk.ClientSession) error {
	listCtx, cancel := s.withTimeout(ctx, DefaultConnectTimeout)
	defer cancel()

	var names []string
	found := false
	for tool, err := range sess.Tools(listCtx, nil) {
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A server that will not list its tools may still answer
			// the call, so this is not fatal on its own: let the
			// call be the judge.
			return nil //nolint:nilerr // tools/list is advisory here
		}
		names = append(names, tool.Name)
		if tool.Name == s.cfg.Tool {
			found = true
		}
	}
	if found {
		return nil
	}
	sort.Strings(names)
	available := "it offers no tools at all"
	if len(names) > 0 {
		available = "it offers " + strings.Join(names, ", ")
	}
	return source.Fatal(fmt.Errorf("mcpsrc: %s has no tool %q; %s",
		s.serverLabel(), s.cfg.Tool, available))
}

// callOnce calls the tool once and turns the outcome into an observation.
func (s *Source) callOnce(ctx context.Context, sess *mcpsdk.ClientSession, protocol string) (*source.Observation, error) {
	timeout := s.cfg.CallTimeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	callCtx, cancel := s.withTimeout(ctx, timeout)
	defer cancel()

	start := s.clk.Now()
	res, err := sess.CallTool(callCtx, &mcpsdk.CallToolParams{Name: s.cfg.Tool, Arguments: s.args})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, s.wrap("call "+s.cfg.Tool, err)
	}
	elapsed := s.clk.Now().Sub(start)

	body, err := resultBody(res)
	if err != nil {
		return nil, source.Fatal(fmt.Errorf("mcpsrc: %s: %w", s.target, err))
	}

	meta := map[string]string{
		"server_name": s.serverName(),
		"is_error":    strconv.FormatBool(res.IsError),
		"duration_ms": strconv.FormatInt(int64(elapsed/time.Millisecond), 10),
	}
	if protocol != "" {
		meta["protocol_version"] = protocol
	}
	return &source.Observation{
		Source: SourceKind,
		Target: s.target,
		At:     s.clk.Now(),
		Body:   body,
		Meta:   meta,
	}, nil
}

// serverName reports the name carried in Meta. It is the part of the target
// after the "@", which is the server's own name once initialize has run.
func (s *Source) serverName() string {
	if _, name, ok := strings.Cut(s.target, "@"); ok {
		return name
	}
	return s.serverLabel()
}

// resultBody picks the bytes matchers will see.
//
// structuredContent is preferred when the server sent it: it is the tool's
// typed output, and a jq expression written against the tool's output schema
// should match it. Otherwise the text content is joined, and if the joined
// text parses as JSON it is passed through verbatim rather than re-encoded —
// the overwhelmingly common case of a tool that returns JSON as a string, and
// re-encoding it would change the bytes an author wrote a regex against.
// Anything else is the text as it arrived.
func resultBody(res *mcpsdk.CallToolResult) ([]byte, error) {
	if res.StructuredContent != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return nil, fmt.Errorf("encode structuredContent: %w", err)
		}
		return raw, nil
	}

	var parts []string
	for _, c := range res.Content {
		if text, ok := c.(*mcpsdk.TextContent); ok {
			parts = append(parts, text.Text)
			continue
		}
		// A non-text block (an image, a resource link) has no textual
		// body to match against, but its presence is worth seeing, so
		// it is carried as the JSON the protocol sent.
		raw, err := c.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("encode tool result content: %w", err)
		}
		parts = append(parts, string(raw))
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return []byte(strings.Join(parts, "\n")), nil
}

// withTimeout bounds a call on the source's clock rather than on a real timer,
// so a test clock controls it like every other wait in the program.
func (s *Source) withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	callCtx, cancel := context.WithCancel(ctx)
	if d <= 0 {
		return callCtx, cancel
	}
	timer := s.clk.After(d)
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

// canReresolve reports whether the one permitted re-resolution is still
// available.
func (s *Source) canReresolve() bool { return s.cfg.Reresolve != nil && !s.reresolved }

// reresolve fetches the credential again, spending the single retry.
func (s *Source) reresolve() error {
	s.reresolved = true
	token, err := s.cfg.Reresolve()
	if err != nil {
		return err
	}
	s.token = token
	return nil
}

// childEnv builds a stdio server's environment: a minimal base, the
// allowlisted parent variables, and the explicitly configured values, with
// everything else stripped.
func childEnv(pass []string, set map[string]string) []string {
	seen := make(map[string]bool, len(baseEnvKeys)+len(pass)+len(set))
	env := make([]string, 0, len(baseEnvKeys)+len(pass)+len(set))
	for _, key := range append(append([]string{}, baseEnvKeys...), pass...) {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	// Sorted so that the child's environment is the same on every start,
	// which keeps a failure reproducible.
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if k == "" {
			continue
		}
		if seen[k] {
			// An explicit value wins over the inherited one.
			env = replaceEnv(env, k, set[k])
			continue
		}
		seen[k] = true
		env = append(env, k+"="+set[k])
	}
	return env
}

// replaceEnv overwrites the value of key in env, which is how an explicit
// --env wins over the same name inherited from the parent.
func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}
