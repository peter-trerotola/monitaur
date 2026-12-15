package mcpsrc_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/peter-trerotola/monitaur/internal/secret"
	"github.com/peter-trerotola/monitaur/internal/source"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
	"github.com/peter-trerotola/monitaur/internal/testkit"
)

// tokenEndpoint is a fake authorization server's token endpoint.
type tokenEndpoint struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls int
}

func newTokenEndpoint(t *testing.T, status int, body map[string]any) *tokenEndpoint {
	t.Helper()
	te := &tokenEndpoint{}
	te.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		te.mu.Lock()
		te.calls++
		te.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(te.srv.Close)
	return te
}

func (te *tokenEndpoint) count() int {
	te.mu.Lock()
	defer te.mu.Unlock()
	return te.calls
}

func oauthGrant(serverURL, tokenURL string, tok secret.OAuthToken) secret.OAuthGrant {
	return secret.OAuthGrant{
		ServerURL: serverURL,
		ClientID:  "client-1",
		TokenURL:  tokenURL,
		Token:     tok,
	}
}

func TestStoredOAuthUsesAValidToken(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})
	te := newTokenEndpoint(t, 200, map[string]any{})
	vault := secret.NewOAuthVaultWith(&secret.MemoryBlobBackend{})
	g := oauthGrant(url, te.srv.URL, secret.OAuthToken{
		AccessToken: "good-token", TokenType: "Bearer", RefreshToken: "r1",
		Expiry: time.Now().Add(time.Hour),
	})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:      url,
		OAuth:    mcpsrc.NewStoredOAuth(g, vault, mcpsrc.StoredOAuthHooks{}),
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("a valid stored login was refused: %v", err)
	}
	if te.count() != 0 {
		t.Errorf("the token endpoint was called %d times for an unexpired token", te.count())
	}
}

func TestStoredOAuthRefreshesAndWritesBack(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})
	te := newTokenEndpoint(t, 200, map[string]any{
		"access_token": "good-token", "token_type": "Bearer",
		"refresh_token": "r2", "expires_in": 3600,
	})
	mem := &secret.MemoryBlobBackend{}
	vault := secret.NewOAuthVaultWith(mem)
	g := oauthGrant(url, te.srv.URL, secret.OAuthToken{
		AccessToken: "stale", TokenType: "Bearer", RefreshToken: "r1",
		Expiry: time.Now().Add(-time.Hour),
	})
	if _, err := vault.Save(g); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seen []string
	_, err := firstObservationErr(t, mcpsrc.Config{
		URL: url,
		OAuth: mcpsrc.NewStoredOAuth(g, vault, mcpsrc.StoredOAuthHooks{
			OnToken: func(v string) { mu.Lock(); seen = append(seen, v); mu.Unlock() },
		}),
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("an expired token with a refresh token was not refreshed: %v", err)
	}
	if te.count() != 1 {
		t.Errorf("token endpoint calls = %d, want 1", te.count())
	}

	saved, err := vault.Load(url)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Token.AccessToken != "good-token" || saved.Token.RefreshToken != "r2" {
		t.Errorf("the refreshed token was not written back: %+v", saved.Token)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(seen, ",")
	for _, want := range []string{"stale", "r1", "good-token", "r2"} {
		if !strings.Contains(joined, want) {
			t.Errorf("OnToken never saw %q (saw %q), so the redactor would not know it", want, joined)
		}
	}
}

func TestStoredOAuthRevokedRefreshTokenNeedsALogin(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})
	te := newTokenEndpoint(t, 400, map[string]any{"error": "invalid_grant"})
	g := oauthGrant(url, te.srv.URL, secret.OAuthToken{
		AccessToken: "stale", TokenType: "Bearer", RefreshToken: "revoked",
		Expiry: time.Now().Add(-time.Hour),
	})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:      url,
		OAuth:    mcpsrc.NewStoredOAuth(g, nil, mcpsrc.StoredOAuthHooks{}),
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a revoked refresh token was not reported")
	}
	if !source.IsFatal(err) {
		t.Errorf("error %v is not fatal; retrying cannot fix a revoked login", err)
	}
	for _, want := range []string{"sign in again", "monitaur auth login", url, "agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if !errors.Is(err, mcpsrc.ErrLoginRequired) {
		t.Errorf("error %v does not wrap ErrLoginRequired", err)
	}
}

func TestStoredOAuthRejectedTokenNeedsALoginAndNeverStartsOne(t *testing.T) {
	t.Parallel()
	url := testkit.MCPHTTPServer(t, testkit.MCPScript{Tools: []string{"probe"}, Token: "good-token"})
	te := newTokenEndpoint(t, 200, map[string]any{})
	g := oauthGrant(url, te.srv.URL, secret.OAuthToken{
		AccessToken: "wrong-but-unexpired", TokenType: "Bearer", RefreshToken: "r1",
		Expiry: time.Now().Add(time.Hour),
	})

	_, err := firstObservationErr(t, mcpsrc.Config{
		URL:      url,
		OAuth:    mcpsrc.NewStoredOAuth(g, nil, mcpsrc.StoredOAuthHooks{}),
		Tool:     "probe",
		Interval: 10 * time.Millisecond,
	})
	if err == nil || !source.IsFatal(err) {
		t.Fatalf("a rejected stored token = %v, want a fatal error", err)
	}
	if !strings.Contains(err.Error(), "monitaur auth login") {
		t.Errorf("error %q does not say how to fix it", err)
	}
	if strings.Contains(err.Error(), "sent no Authorization header") {
		t.Errorf("error %q wrongly claims no credential was sent", err)
	}
}
