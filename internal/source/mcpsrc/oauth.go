package mcpsrc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/oauth2"

	"github.com/peter-trerotola/monitaur/internal/secret"
)

// ErrLoginRequired reports that the stored login can no longer be used and only
// a person can replace it: the refresh token was revoked or has expired, or
// the server rejected a token that should have worked.
//
// It is deliberately not something a wait can fix by itself. Signing in takes
// a browser and a human's consent, and a poller that opened one on its own
// would be a credential prompt nobody is watching.
var ErrLoginRequired = errors.New("login required")

// GrantStore is where a refreshed token is written back. The refresh token can
// rotate on every refresh, so a refresh that is not saved can leave the next
// process holding a token the server already invalidated.
type GrantStore interface {
	Save(secret.OAuthGrant) (string, error)
}

// StoredOAuthHooks are the optional callbacks of a [StoredOAuth].
type StoredOAuthHooks struct {
	// OnToken is told every token value the handler comes to hold, so the
	// caller can hand it to the event redactor. A token must never reach
	// the event stream, and a refreshed one is new to the redactor.
	OnToken func(string)
	// Warn reports a problem that does not stop the wait, such as a
	// refreshed token that could not be saved.
	Warn func(string)
}

// StoredOAuth is an OAuth handler that uses the login `monitaur auth login`
// stored, and refreshes it, but never starts a login of its own. It implements
// the MCP SDK's OAuthHandler.
type StoredOAuth struct {
	store GrantStore
	hooks StoredOAuthHooks

	mu    sync.Mutex
	grant secret.OAuthGrant
	src   oauth2.TokenSource
}

// NewStoredOAuth returns a handler for g. Each refreshed token is saved to
// store.
func NewStoredOAuth(g secret.OAuthGrant, store GrantStore, hooks StoredOAuthHooks) *StoredOAuth {
	o := &StoredOAuth{store: store, hooks: hooks, grant: g}
	o.noteToken(g.Token.AccessToken, g.Token.RefreshToken)
	return o
}

func (o *StoredOAuth) noteToken(values ...string) {
	if o.hooks.OnToken == nil {
		return
	}
	for _, v := range values {
		if v != "" {
			o.hooks.OnToken(v)
		}
	}
}

// TokenSource implements the SDK's OAuthHandler.
func (o *StoredOAuth) TokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.src != nil {
		return o.src, nil
	}
	g := o.grant
	cfg := &oauth2.Config{
		ClientID:     g.ClientID,
		ClientSecret: g.ClientSecret,
		Scopes:       g.Scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:   g.AuthURL,
			TokenURL:  g.TokenURL,
			AuthStyle: oauth2.AuthStyle(g.AuthStyle),
		},
	}
	tok := &oauth2.Token{
		AccessToken:  g.Token.AccessToken,
		TokenType:    g.Token.TokenType,
		RefreshToken: g.Token.RefreshToken,
		Expiry:       g.Token.Expiry,
	}
	// The refresher outlives this request, so it must not be tied to the
	// request's context: a cancelled request would otherwise cancel every
	// refresh after it.
	o.src = &persistingSource{o: o, base: cfg.TokenSource(context.WithoutCancel(ctx), tok)}
	return o.src, nil
}

// Authorize implements the SDK's OAuthHandler. It is called when the server
// answers 401 or 403, and the answer is always the same: a person has to sign
// in again.
func (o *StoredOAuth) Authorize(_ context.Context, _ *http.Request, resp *http.Response) error {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return fmt.Errorf("%w: the server rejected the stored login", ErrLoginRequired)
}

// persistingSource wraps the refreshing token source and writes back whatever
// it learns.
type persistingSource struct {
	o    *StoredOAuth
	base oauth2.TokenSource

	mu          sync.Mutex
	lastAccess  string
	lastRefresh string
}

func (p *persistingSource) Token() (*oauth2.Token, error) {
	t, err := p.base.Token()
	if err != nil {
		var re *oauth2.RetrieveError
		switch {
		case errors.As(err, &re) && re.ErrorCode == "invalid_grant":
			return nil, fmt.Errorf("%w: the server revoked or expired the refresh token", ErrLoginRequired)
		case strings.Contains(err.Error(), "refresh token is not set"):
			return nil, fmt.Errorf("%w: the access token expired and there is no refresh token", ErrLoginRequired)
		}
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastAccess == "" {
		// First call: whatever the base returned for the stored token is
		// already what is on disk, unless it was just refreshed.
		p.lastAccess, p.lastRefresh = p.o.grant.Token.AccessToken, p.o.grant.Token.RefreshToken
	}
	if t.AccessToken == p.lastAccess && t.RefreshToken == p.lastRefresh {
		return t, nil
	}
	p.o.noteToken(t.AccessToken, t.RefreshToken)
	g := p.o.grant
	g.Token = secret.OAuthToken{
		AccessToken:  t.AccessToken,
		TokenType:    t.TokenType,
		RefreshToken: t.RefreshToken,
		Expiry:       t.Expiry,
	}
	if g.Token.RefreshToken == "" {
		// Some servers omit the refresh token on a refresh response
		// when it has not changed; keep the one we hold.
		g.Token.RefreshToken = p.lastRefresh
	}
	if p.o.store != nil {
		if _, serr := p.o.store.Save(g); serr != nil && p.o.hooks.Warn != nil {
			p.o.hooks.Warn(fmt.Sprintf("could not save the refreshed login for %s: %v; the next run may need a new login", g.ServerURL, serr))
		}
	}
	p.o.grant = g
	p.lastAccess, p.lastRefresh = g.Token.AccessToken, g.Token.RefreshToken
	return t, nil
}
