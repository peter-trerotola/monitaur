//go:build live

package livetest

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Exit codes asserted here, duplicated from internal/engine rather than
// imported: this suite is a black-box consumer of the binary, and a consumer
// reads the documented numbers.
const (
	exitMatched = 0
	exitFatal   = 3
	exitTimeout = 124
)

// binPath is the binary under test, built once for the package.
var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "montitaur-live")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}
	binPath = filepath.Join(dir, "montitaur")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	build := exec.Command("go", "build", "-o", binPath, "../cmd/montitaur")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// result is one completed invocation.
type result struct {
	stdout string
	stderr string
	code   int
}

// run executes the binary to completion with its own state directory.
func run(t *testing.T, timeout time.Duration, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+t.TempDir())
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb

	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	switch {
	case err == nil:
	case ctx.Err() != nil:
		t.Fatalf("the wait outlived its own --timeout by %s, which is a montitaur bug\nstdout:\n%s\nstderr:\n%s",
			timeout, res.stdout, res.stderr)
	default:
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run %v: %v", args, err)
		}
		res.code = ee.ExitCode()
	}
	return res
}

// events parses the NDJSON stream, insisting on the envelope every consumer
// relies on.
func events(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("stdout line %d is not JSON: %v\n%s", n, err, line)
		}
		if _, ok := ev["event"].(string); !ok {
			t.Fatalf("stdout line %d has no event discriminator: %s", n, line)
		}
		out = append(out, ev)
	}
	return out
}

func find(evs []map[string]any, kind string) (map[string]any, bool) {
	for _, ev := range evs {
		if ev["event"] == kind {
			return ev, true
		}
	}
	return nil, false
}

// reachable probes one URL before a test depends on it, so an absent network
// is a skip with a reason instead of a failure that blames montitaur.
func reachable(t *testing.T, url string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		t.Fatalf("build the probe request: %v", err)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Skipf("%s is not reachable from here (%v); skipping the live check", url, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		t.Skipf("%s answered HTTP %d; the service is having a bad day, not montitaur", url, resp.StatusCode)
	}
}

// --- GitHub: a read-only call against the real API -------------------------

// TestGitHubReleaseWaitTimesOutCleanly is a compatibility check dressed up as
// a timeout. golang/go does not cut a release inside 15 seconds, so exit 124
// is the expected answer — but reaching it means the source authenticated,
// called the real releases endpoint, parsed what GitHub sent back and found
// nothing new. A field GitHub renamed would show up here as exit 3 or a parse
// error, long before a user hit it.
func TestGitHubReleaseWaitTimesOutCleanly(t *testing.T) {
	reachable(t, "https://api.github.com/")

	args := []string{
		"wait", "github",
		"--repo", "golang/go",
		"--event", "release",
		"--transport", "rest",
		"--timeout", "15s",
	}
	// A token is not required for public releases, but an unauthenticated
	// runner shares one rate limit with every other one, so use a token
	// when the environment has one.
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		args = append(args, "--token", "env:GITHUB_TOKEN")
	}

	res := run(t, 90*time.Second, args...)

	if res.code == exitFatal && isRateLimited(res.stderr) {
		t.Skipf("GitHub rate-limited this runner; set GITHUB_TOKEN to avoid it\nstderr:\n%s", res.stderr)
	}
	if res.code != exitTimeout {
		t.Fatalf("exit code = %d, want %d (a 15s window with no new release)\nstdout:\n%s\nstderr:\n%s",
			res.code, exitTimeout, res.stdout, res.stderr)
	}

	evs := events(t, res.stdout)
	if _, ok := find(evs, "open"); !ok {
		t.Error("no open event: the source never started")
	}
	done, ok := find(evs, "done")
	if !ok {
		t.Fatalf("no done event:\n%s", res.stdout)
	}
	if got := done["exit_code"]; got != float64(exitTimeout) {
		t.Errorf("done.exit_code = %v, want %d", got, exitTimeout)
	}
	// An error event means the API call itself went wrong, which is the
	// failure this test exists to catch — a clean timeout has none.
	if ev, ok := find(evs, "error"); ok {
		t.Errorf("the run reported an error against the real API: %v", ev)
	}
}

func isRateLimited(stderr string) bool {
	low := strings.ToLower(stderr)
	for _, s := range []string{"rate limit", "ratelimit", "403", "429"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

// --- ntfy: a full round trip through a real pub/sub service ----------------

// ntfyBase is the public ntfy instance. It needs no account, which is what
// makes an end-to-end publish-and-receive test possible at all.
const ntfyBase = "https://ntfy.sh"

// TestNtfyRoundTrip is the only test here that proves delivery rather than
// compatibility: a nonce is published to a random topic while a wait is
// already subscribed to it, and the wait has to come back carrying that exact
// nonce. It exercises the SSE source, the regex matcher and the event
// envelope against a server montitaur did not write.
func TestNtfyRoundTrip(t *testing.T) {
	reachable(t, ntfyBase)

	topic := "montitaur-live-" + randomHex(t, 8)
	nonce := "montitaur-nonce-" + randomHex(t, 8)
	streamURL := ntfyBase + "/" + topic + "/sse"

	cmd := exec.Command(binPath, "wait", "sse",
		"--url", streamURL,
		"--regex", nonce,
		"--timeout", "60s",
	)
	cmd.Env = append(os.Environ(), "XDG_STATE_HOME="+t.TempDir())
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the wait: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	// Publish only once the subscription is plausibly up. ntfy delivers
	// only what arrives after the stream opens, so publishing too early
	// means a guaranteed timeout and a test that blames the wrong thing.
	// The retries cover a slow handshake without extending the deadline.
	published := false
	for i := 0; i < 10 && !published; i++ {
		time.Sleep(2 * time.Second)
		published = publish(t, ntfyBase+"/"+topic, nonce)
	}
	if !published {
		_ = cmd.Process.Kill()
		t.Skipf("could not publish to %s; ntfy is not usable from here", topic)
	}

	err := cmd.Wait()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("wait for the subscriber: %v", err)
	}

	if res.code != exitMatched {
		t.Fatalf("exit code = %d, want %d (the nonce was published to %s)\nstdout:\n%s\nstderr:\n%s",
			res.code, exitMatched, topic, res.stdout, res.stderr)
	}
	evs := events(t, res.stdout)
	match, ok := find(evs, "match")
	if !ok {
		t.Fatalf("no match event:\n%s", res.stdout)
	}
	// The match has to be the message that was actually sent, not just
	// any traffic on the topic.
	if !strings.Contains(res.stdout, nonce) {
		t.Errorf("the match event does not carry the published nonce %q: %v", nonce, match)
	}
}

// publish posts a message to an ntfy topic, reporting whether it was accepted.
func publish(t *testing.T, url, body string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build the publish request: %v", err)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Logf("publish to %s failed: %v", url, err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		t.Logf("publish to %s answered HTTP %d", url, resp.StatusCode)
		return false
	}
	return true
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("read random bytes: %v", err)
	}
	return hex.EncodeToString(b)
}

// --- MCP: only when a real server is wired up -------------------------------

// TestMCPReachesARealServer proves the mcp source's whole handshake against a
// real MCP server: the process starts, initialize negotiates, tools/list
// confirms the tool exists, and tools/call returns something. It cannot assert
// a particular result — nobody is going to change a real issue tracker on cue
// — so it asserts the thing that actually breaks, which is everything before
// the matcher: a clean timeout rather than exit 3.
//
// It needs a server, so it runs only where one is configured. Set
// MONTITAUR_LIVE_MCP_CMD to the command that starts it and
// MONTITAUR_LIVE_MCP_TOOL to a tool it offers, for example:
//
//	MONTITAUR_LIVE_MCP_CMD='npx -y @modelcontextprotocol/server-everything'
//	MONTITAUR_LIVE_MCP_TOOL=echo
//
// MONTITAUR_LIVE_MCP_ARGS optionally carries that tool's arguments as JSON.
func TestMCPReachesARealServer(t *testing.T) {
	serverCmd := os.Getenv("MONTITAUR_LIVE_MCP_CMD")
	if serverCmd == "" {
		t.Skip("MONTITAUR_LIVE_MCP_CMD is not set; skipping the live MCP check")
	}
	tool := os.Getenv("MONTITAUR_LIVE_MCP_TOOL")
	if tool == "" {
		t.Skip("MONTITAUR_LIVE_MCP_TOOL is not set; skipping the live MCP check")
	}

	args := []string{
		"wait", "mcp",
		"--server-cmd", serverCmd,
		"--tool", tool,
		"--regex", "montitaur-live-probe-never-returned",
		"--interval", "2s",
		"--timeout", "20s",
	}
	if toolArgs := os.Getenv("MONTITAUR_LIVE_MCP_ARGS"); toolArgs != "" {
		args = append(args, "--args", toolArgs)
	}

	res := run(t, 90*time.Second, args...)

	// Exit 3 is the interesting failure: the server would not start, the
	// tool does not exist, or the arguments were refused — exactly what
	// this test is here to notice.
	if res.code == exitFatal {
		t.Fatalf("the MCP server, tool or arguments were refused\nstdout:\n%s\nstderr:\n%s",
			res.stdout, res.stderr)
	}
	if res.code != exitTimeout {
		t.Fatalf("exit code = %d, want %d (no result matching the probe pattern)\nstdout:\n%s\nstderr:\n%s",
			res.code, exitTimeout, res.stdout, res.stderr)
	}
	if _, ok := find(events(t, res.stdout), "open"); !ok {
		t.Error("no open event: the source never connected")
	}
}
