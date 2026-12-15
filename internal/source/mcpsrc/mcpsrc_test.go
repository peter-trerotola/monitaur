package mcpsrc_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaur/internal/source"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
	"github.com/peter-trerotola/monitaur/internal/testkit"
)

func TestMain(m *testing.M) {
	// This binary doubles as the fake MCP server the stdio tests talk to.
	testkit.RunMCPStub()
	os.Exit(m.Run())
}

// stdioConfig builds a config pointing at a fake stdio server running the
// given script, with everything the stub needs to recognise itself forwarded.
func stdioConfig(t *testing.T, script testkit.MCPScript, tool string) mcpsrc.Config {
	t.Helper()
	stub := testkit.NewMCPStub(t, script)
	return mcpsrc.Config{
		ServerArgv: stub.Argv(),
		Env:        stub.EnvMap(),
		Tool:       tool,
		Interval:   10 * time.Millisecond,
	}
}

// firstObservation runs a source until it emits one observation, or fails.
func firstObservation(t *testing.T, cfg mcpsrc.Config) source.Observation {
	t.Helper()
	obs, err := firstObservationErr(t, cfg)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return obs
}

// firstObservationErr runs a source until it emits one observation or returns
// an error, whichever happens first.
func firstObservationErr(t *testing.T, cfg mcpsrc.Config) (source.Observation, error) {
	t.Helper()
	s, err := mcpsrc.New(cfg)
	if err != nil {
		return source.Observation{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out := make(chan source.Observation, 1)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()

	select {
	case obs := <-out:
		cancel()
		<-errc
		return obs, nil
	case err := <-errc:
		return source.Observation{}, err
	case <-ctx.Done():
		return source.Observation{}, errors.New("timed out waiting for an observation")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()
	base := func() mcpsrc.Config {
		return mcpsrc.Config{ServerCmd: "true", Tool: "probe", Interval: time.Second}
	}
	cases := []struct {
		name string
		mut  func(*mcpsrc.Config)
		want string
	}{
		{"no transport", func(c *mcpsrc.Config) { c.ServerCmd = "" }, "one of ServerCmd, ServerArgv or URL"},
		{"two transports", func(c *mcpsrc.Config) { c.URL = "https://example.com/mcp" }, "mutually exclusive"},
		{"no tool", func(c *mcpsrc.Config) { c.Tool = " " }, "Tool is required"},
		{"zero interval", func(c *mcpsrc.Config) { c.Interval = 0 }, "Interval must be positive"},
		{"args are not an object", func(c *mcpsrc.Config) { c.Args = `[1,2]` }, "must be a JSON object"},
		{"args are not json", func(c *mcpsrc.Config) { c.Args = `{nope}` }, "must be a JSON object"},
		{"non-http url", func(c *mcpsrc.Config) {
			c.ServerCmd = ""
			c.URL = "ws://example.com/mcp"
		}, "must be http or https"},
		{"empty argv", func(c *mcpsrc.Config) {
			c.ServerCmd = ""
			c.ServerArgv = []string{" "}
		}, "empty server command name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := base()
			tc.mut(&cfg)
			_, err := mcpsrc.New(cfg)
			if err == nil {
				t.Fatalf("New accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestIdentityAndTargetNameTheToolAndServer(t *testing.T) {
	t.Parallel()
	s, err := mcpsrc.New(mcpsrc.Config{
		URL:        "https://mcp.example.com/mcp",
		ServerName: "linear",
		Tool:       "list_issues",
		Interval:   time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, want := s.Identity(), "mcp:list_issues@linear"; got != want {
		t.Errorf("Identity() = %q, want %q", got, want)
	}
}

func TestStructuredContentIsPreferred(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		ServerName: "fixture",
		Tools:      []string{"deploy_status"},
		Results: []testkit.MCPResult{{
			Text:       "ignored prose",
			Structured: json.RawMessage(`{"state":"succeeded","build":42}`),
		}},
	}, "deploy_status")

	obs := firstObservation(t, cfg)
	if obs.Source != "mcp" {
		t.Errorf("Source = %q, want mcp", obs.Source)
	}
	if got, want := obs.Target, "deploy_status@fixture"; got != want {
		t.Errorf("Target = %q, want %q", got, want)
	}
	var got map[string]any
	if err := json.Unmarshal(obs.Body, &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", obs.Body, err)
	}
	if got["state"] != "succeeded" {
		t.Errorf("body = %q, want the structured content", obs.Body)
	}
	if strings.Contains(string(obs.Body), "ignored prose") {
		t.Errorf("body carries the text content as well as the structured one: %q", obs.Body)
	}
	if obs.Meta["server_name"] != "fixture" {
		t.Errorf("meta server_name = %q, want fixture", obs.Meta["server_name"])
	}
	if obs.Meta["is_error"] != "false" {
		t.Errorf("meta is_error = %q, want false", obs.Meta["is_error"])
	}
	if obs.Meta["protocol_version"] == "" {
		t.Error("meta carries no protocol_version")
	}
	if _, ok := obs.Meta["duration_ms"]; !ok {
		t.Error("meta carries no duration_ms")
	}
}

func TestTextThatParsesAsJSONIsPassedThroughVerbatim(t *testing.T) {
	t.Parallel()
	const body = `{"issues":[{"id":"ENG-1","state":"Done"}]}`
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"list_issues"},
		Results: []testkit.MCPResult{{Text: body}},
	}, "list_issues")

	obs := firstObservation(t, cfg)
	if string(obs.Body) != body {
		t.Errorf("body = %q, want the text verbatim %q", obs.Body, body)
	}
}

func TestPlainTextIsCarriedAsItArrived(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Text: "deploy finished: ok"}},
	}, "probe")

	obs := firstObservation(t, cfg)
	if string(obs.Body) != "deploy finished: ok" {
		t.Errorf("body = %q, want the text as it arrived", obs.Body)
	}
}

func TestToolErrorIsAnObservationNotAnError(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Text: "rate limited, try later", IsError: true}},
	}, "probe")

	obs := firstObservation(t, cfg)
	if obs.Meta["is_error"] != "true" {
		t.Errorf("meta is_error = %q, want true", obs.Meta["is_error"])
	}
	if !strings.Contains(string(obs.Body), "rate limited") {
		t.Errorf("body = %q, want the tool's own message", obs.Body)
	}
}

func TestMissingToolIsFatalAndListsWhatThereIs(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		ServerName: "fixture",
		Tools:      []string{"list_issues", "create_issue"},
	}, "list_isues")

	_, err := firstObservationErr(t, cfg)
	if err == nil {
		t.Fatal("a missing tool was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal; a typo will not fix itself by waiting", err)
	}
	for _, want := range []string{"list_isues", "list_issues", "create_issue"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestProtocolErrorFromTheToolIsFatal(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Error: "invalid params: field \"repo\" is required"}},
	}, "probe")

	_, err := firstObservationErr(t, cfg)
	if err == nil {
		t.Fatal("a rejected request was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal; the same arguments will be rejected next tick too", err)
	}
	if !strings.Contains(err.Error(), "--args") {
		t.Errorf("error %q does not point at --args", err)
	}
}

func TestEnvReachesTheServer(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:      []string{"probe"},
		Results:    []testkit.MCPResult{{Text: "ok"}},
		RequireEnv: map[string]string{"FIXTURE_TOKEN": "s3cret"},
	}, "probe")
	// Added to, not replaced: the stub recognises itself by its own entry,
	// and a test binary re-executed without it runs the whole suite again.
	cfg.Env["FIXTURE_TOKEN"] = "s3cret"

	obs := firstObservation(t, cfg)
	if string(obs.Body) != "ok" {
		t.Errorf("body = %q; the server refuses to start without its env", obs.Body)
	}
}

func TestEnvIsNotInheritedByAccident(t *testing.T) {
	t.Setenv("MONITAUR_TEST_LEAK", "do-not-forward")
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:      []string{"probe"},
		Results:    []testkit.MCPResult{{Text: "ok"}},
		RequireEnv: map[string]string{"MONITAUR_TEST_LEAK": ""},
	}, "probe")

	if _, err := firstObservationErr(t, cfg); err != nil {
		t.Fatalf("the server saw an environment variable it was not given: %v", err)
	}
}

func TestArgsAreSentToTheTool(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Text: "ok"}},
	}, "probe")
	cfg.Args = `{"team":"ENG","limit":5}`

	// The fake does not echo its arguments, so this asserts the happy
	// path: well-formed arguments are accepted and the call goes through.
	obs := firstObservation(t, cfg)
	if string(obs.Body) != "ok" {
		t.Errorf("body = %q, want ok", obs.Body)
	}
}

func TestHTTPTransportSendsTheToken(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{
		ServerName: "remote",
		Tools:      []string{"probe"},
		Results:    []testkit.MCPResult{{Text: `{"ok":true}`}},
		Token:      "good-token",
	})

	obs := firstObservation(t, mcpsrc.Config{
		URL:        url,
		Headers:    map[string]string{"Authorization": "Bearer " + mcpsrc.TokenPlaceholder},
		TokenValue: "good-token",
		Tool:       "probe",
		Interval:   10 * time.Millisecond,
	})
	if string(obs.Body) != `{"ok":true}` {
		t.Errorf("body = %q, want the tool's JSON", obs.Body)
	}
	if obs.Meta["server_name"] != "remote" {
		t.Errorf("meta server_name = %q, want remote", obs.Meta["server_name"])
	}
}

func TestRefusedCredentialIsReresolvedOnce(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Text: "ok"}},
		Token:   "good-token",
	})

	calls := 0
	obs := firstObservation(t, mcpsrc.Config{
		URL:        url,
		Headers:    map[string]string{"Authorization": "Bearer " + mcpsrc.TokenPlaceholder},
		TokenValue: "stale-token",
		Reresolve: func() (string, error) {
			calls++
			return "good-token", nil
		},
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if calls != 1 {
		t.Errorf("the credential was re-resolved %d times, want exactly 1", calls)
	}
	if string(obs.Body) != "ok" {
		t.Errorf("body = %q, want ok", obs.Body)
	}
}

func TestCredentialRefusedTwiceIsFatal(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{
		Tools: []string{"probe"},
		Token: "good-token",
	})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:        url,
		Headers:    map[string]string{"Authorization": "Bearer " + mcpsrc.TokenPlaceholder},
		TokenValue: "stale-token",
		Reresolve:  func() (string, error) { return "still-stale", nil },
		Tool:       "probe",
		Interval:   10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a twice-refused credential was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal after the one permitted re-resolution", err)
	}
}

func TestRefusedCredentialWithNoReresolveIsFatal(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:        url,
		Headers:    map[string]string{"Authorization": "Bearer " + mcpsrc.TokenPlaceholder},
		TokenValue: "stale-token",
		Tool:       "probe",
		Interval:   10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a refused credential was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal", err)
	}
	if !strings.Contains(err.Error(), "refused the credential") {
		t.Errorf("error %q does not say the credential was refused", err)
	}
}

func TestRefusedWithNoCredentialSentSaysSo(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:      url,
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("an unauthenticated request to a protected server was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal", err)
	}
	for _, want := range []string{"sent no Authorization header", "--token", "OAuth"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestRefusedWithCredentialSentOmitsNoCredentialHint(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:        url,
		Headers:    map[string]string{"Authorization": "Bearer " + mcpsrc.TokenPlaceholder},
		TokenValue: "wrong-token",
		Tool:       "probe",
		Interval:   10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a wrong credential was not reported")
	}
	if strings.Contains(err.Error(), "sent no Authorization header") {
		t.Errorf("error %q claims no credential was sent, but one was", err)
	}
}

func TestUnreachableServerIsRetryable(t *testing.T) {
	t.Parallel()
	// Port 0 on the loopback is never listening, so this is a connection
	// refused: the server may be starting, and the engine should retry.
	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:      "http://127.0.0.1:1/mcp",
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("an unreachable server was not reported")
	}
	if source.IsFatal(err) {
		t.Errorf("error %v is fatal; a server that is not up yet is worth retrying", err)
	}
}

func TestAStdioServerThatDiesDuringTheHandshakeIsFatal(t *testing.T) {
	t.Parallel()
	// A command that is not installed, and a server that exits because it
	// is missing a variable, both look like this from here: the process
	// goes away before initialize completes. Retrying cannot help.
	_, err := firstObservationErr(t, mcpsrc.Config{
		ServerArgv: []string{"definitely-not-a-real-binary-monitaur-test"},
		Tool:       "probe",
		Interval:   10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a server that cannot be started was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal; a missing executable will still be missing next tick", err)
	}
	if !strings.Contains(err.Error(), "run the command by hand") {
		t.Errorf("error %q does not tell the reader how to find out why", err)
	}
}

func TestPollingKeepsOneSession(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools: []string{"probe"},
		Results: []testkit.MCPResult{
			{Text: "first"}, {Text: "second"}, {Text: "third"},
		},
	}, "probe")

	s, err := mcpsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out := make(chan source.Observation, 8)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()

	var bodies []string
	for range 3 {
		select {
		case obs := <-out:
			bodies = append(bodies, string(obs.Body))
		case err := <-errc:
			t.Fatalf("run ended early: %v", err)
		case <-ctx.Done():
			t.Fatalf("only got %v before the deadline", bodies)
		}
	}
	cancel()
	<-errc

	// The script advances per call, so three distinct bodies prove three
	// calls went down one session rather than three fresh handshakes each
	// restarting the script.
	want := []string{"first", "second", "third"}
	for i := range want {
		if bodies[i] != want[i] {
			t.Fatalf("bodies = %v, want %v", bodies, want)
		}
	}
}

func TestCancellationStopsPromptly(t *testing.T) {
	t.Parallel()
	cfg := stdioConfig(t, testkit.MCPScript{
		Tools:   []string{"probe"},
		Results: []testkit.MCPResult{{Text: "ok"}},
	}, "probe")
	cfg.Interval = time.Hour

	s, err := mcpsrc.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan source.Observation, 1)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()

	// Let the first tick land, then stop.
	select {
	case <-out:
	case err := <-errc:
		t.Fatalf("run ended early: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no observation before the deadline")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}
