package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaur/internal/secret"
	"github.com/peter-trerotola/monitaur/internal/source"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
	"github.com/peter-trerotola/monitaur/internal/testkit"
)

// fakeOAuth is an MCP server that wants a sign-in: an authorization server and
// a protected MCP endpoint on one host, enough of RFC 9728, 8414, 7591, 7636
// and 6749 for the SDK's login flow to complete.
type fakeOAuth struct {
	srv *httptest.Server

	mu       sync.Mutex
	access   string // the access token the MCP endpoint currently accepts
	refresh  int    // refreshes served
	verifier bool   // a PKCE verifier was presented at the token endpoint
	noDCR    bool   // the authorization server offers no client registration
}

func newFakeOAuth(t *testing.T) *fakeOAuth {
	t.Helper()
	f := &fakeOAuth{access: "access-1"}
	backend, err := url.Parse(testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}}))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(backend)

	mux := http.NewServeMux()
	var base string
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "protected-resource") {
			writeJSON(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
			return
		}
		meta := map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"registration_endpoint":                 base + "/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		}
		if f.noDCR {
			delete(meta, "registration_endpoint")
		}
		writeJSON(w, meta)
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]any{"client_id": "dyn-client", "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		dest := q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(q.Get("state"))
		http.Redirect(w, r, dest, http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			f.verifier = r.Form.Get("code_verifier") != ""
			writeJSON(w, map[string]any{"access_token": "access-1", "token_type": "Bearer", "refresh_token": "refresh-1", "expires_in": 3600})
		case "refresh_token":
			if r.Form.Get("refresh_token") != "refresh-1" {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "invalid_grant"})
				return
			}
			f.refresh++
			f.access = "access-2"
			writeJSON(w, map[string]any{"access_token": "access-2", "token_type": "Bearer", "refresh_token": "refresh-2", "expires_in": 3600})
		default:
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "unsupported_grant_type"})
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		want := "Bearer " + f.access
		f.mu.Unlock()
		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.URL.Path = "/"
		proxy.ServeHTTP(w, r)
	})
	f.srv = httptest.NewServer(mux)
	base = f.srv.URL
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOAuth) endpoint() string { return f.srv.URL + "/mcp" }

func testAuthDeps(vault *secret.OAuthVault) *authDeps {
	return &authDeps{
		vault:       vault,
		requireUser: func(*cobra.Command) error { return nil },
		// The "browser" follows the authorization URL, which redirects to
		// the loopback callback exactly as a person's browser would.
		openBrowser: func(u string) error {
			go func() {
				resp, err := http.Get(u) //nolint:gosec,noctx // a test double for a browser
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		getenv: func(string) string { return "" },
	}
}

func runAuth(t *testing.T, d *authDeps, stdin string, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	cmd := newAuthCmdWith(d)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestAuthLoginStoresALoginThatARunUsesAndRefreshes(t *testing.T) {
	t.Parallel()
	f := newFakeOAuth(t)
	vault := secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})
	d := testAuthDeps(vault)

	out, err := runAuth(t, d, "127.0.0.1\n", "login", f.endpoint(), "--timeout", "30s")
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if !f.verifier {
		t.Error("the token request carried no PKCE verifier")
	}
	if !strings.Contains(out, "signed in to") {
		t.Errorf("output %q does not say it signed in", out)
	}
	for _, secretValue := range []string{"access-1", "refresh-1"} {
		if strings.Contains(out, secretValue) {
			t.Errorf("login printed a token: %q", out)
		}
	}

	g, err := vault.Load(f.endpoint())
	if err != nil {
		t.Fatalf("no login was stored: %v", err)
	}
	if g.ClientID != "dyn-client" || g.Token.AccessToken != "access-1" || g.Token.RefreshToken != "refresh-1" {
		t.Errorf("stored grant = %+v", g)
	}

	// status shows state and never a token.
	st, err := runAuth(t, d, "", "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{f.endpoint(), "dyn-client", "valid for", "held"} {
		if !strings.Contains(st, want) {
			t.Errorf("status %q does not contain %q", st, want)
		}
	}
	for _, secretValue := range []string{"access-1", "refresh-1"} {
		if strings.Contains(st, secretValue) {
			t.Errorf("status printed a token: %q", st)
		}
	}

	// A run picks the stored login up by itself, with no flags.
	bc := &buildCtx{oauth: vault}
	var redacted []string
	var mu sync.Mutex
	bc.redact = func(_, v string) { mu.Lock(); redacted = append(redacted, v); mu.Unlock() }
	cfg := mcpsrc.Config{URL: f.endpoint(), Tool: "probe", Interval: 10 * time.Millisecond}
	bc.attachStoredLogin(&cfg)
	if cfg.OAuth == nil {
		t.Fatal("a stored login was not attached to the run")
	}
	runOnce(t, cfg)

	// Expire the access token on the server side and in the store: the next
	// run must refresh, silently, and write the new tokens back.
	f.mu.Lock()
	f.access = "access-2"
	f.mu.Unlock()
	g.Token.Expiry = time.Now().Add(-time.Minute)
	if _, err := vault.Save(g); err != nil {
		t.Fatal(err)
	}
	cfg2 := mcpsrc.Config{URL: f.endpoint(), Tool: "probe", Interval: 10 * time.Millisecond}
	bc.attachStoredLogin(&cfg2)
	runOnce(t, cfg2)

	if f.refresh != 1 {
		t.Errorf("refreshes = %d, want 1", f.refresh)
	}
	g2, _ := vault.Load(f.endpoint())
	if g2.Token.AccessToken != "access-2" || g2.Token.RefreshToken != "refresh-2" {
		t.Errorf("the rotated tokens were not written back: %+v", g2.Token)
	}
	mu.Lock()
	joined := strings.Join(redacted, ",")
	mu.Unlock()
	for _, want := range []string{"access-1", "refresh-1", "access-2", "refresh-2"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the redactor was never taught %q", want)
		}
	}

	// logout forgets it.
	if _, err := runAuth(t, d, "", "logout", f.endpoint()); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Load(f.endpoint()); err == nil {
		t.Error("logout left the login in place")
	}
}

func runOnce(t *testing.T, cfg mcpsrc.Config) {
	t.Helper()
	s, err := mcpsrc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make(chan source.Observation, 1)
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx, out) }()
	select {
	case <-out:
		cancel()
		<-errc
	case err := <-errc:
		t.Fatalf("run: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out")
	}
}

func TestCheckHumanRefusesAgentsAndNonTerminals(t *testing.T) {
	t.Parallel()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	// Even where the terminal checks would pass, an agent marker refuses.
	env := func(k string) string {
		if k == "CLAUDECODE" {
			return "1"
		}
		return ""
	}
	if err := checkHuman(env, os.Stdin, os.Stderr); err == nil || !strings.Contains(err.Error(), "CLAUDECODE") {
		t.Errorf("an agent shell was not refused by name: %v", err)
	}
	none := func(string) string { return "" }
	for name, f := range map[string]*os.File{"a pipe": r, "/dev/null": null} {
		if err := checkHuman(none, f, f); err == nil {
			t.Errorf("%s was accepted as a person at a terminal", name)
		}
	}
}

func TestAuthLoginRefusesWithoutAHuman(t *testing.T) {
	t.Parallel()
	// The default human check, under `go test`: stdin is not a terminal.
	d := defaultAuthDeps()
	d.vault = secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})
	_, err := runAuth(t, d, "example.com\n", "login", "https://example.com/mcp")
	if err == nil || exitCodeFor(err) != exitUsage {
		t.Fatalf("login from a non-terminal = %v, want a usage error", err)
	}
}

func TestAuthLoginWithoutRegistrationSaysWhatToDo(t *testing.T) {
	t.Parallel()
	f := newFakeOAuth(t)
	f.noDCR = true
	d := testAuthDeps(secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{}))

	_, err := runAuth(t, d, "", "login", f.endpoint(), "--timeout", "10s")
	if err == nil || !strings.Contains(err.Error(), "--client-id") {
		t.Fatalf("login = %v, want a message that points at --client-id", err)
	}
}

func TestAuthLoginTakesTheClientFromTheConfigEntry(t *testing.T) {
	t.Parallel()
	f := newFakeOAuth(t)
	f.noDCR = true
	vault := secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})
	d := testAuthDeps(vault)

	cfg := filepath.Join(t.TempDir(), ".mcp.json")
	doc := `{"mcpServers":{"slack":{"type":"http","url":"` + f.endpoint() + `","oauth":{"clientId":"preset-client"}}}}`
	if err := os.WriteFile(cfg, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runAuth(t, d, "", "login", "--config-ref", cfg+"#slack", "--timeout", "30s")
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	g, err := vault.Load(f.endpoint())
	if err != nil {
		t.Fatalf("no login was stored: %v", err)
	}
	if g.ClientID != "preset-client" {
		t.Errorf("ClientID = %q, want the entry's oauth.clientId", g.ClientID)
	}
}
