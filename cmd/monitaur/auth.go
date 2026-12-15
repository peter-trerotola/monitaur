package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"

	"github.com/peter-trerotola/monitaur/internal/secret"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
)

// agentMarkers are environment variables an agent runtime sets in the shells it
// starts. A login refuses to run where one is present: signing in is a
// person's act, and a shell that an agent started is not a person's shell even
// when a person is watching it.
var agentMarkers = []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CURSOR_AGENT", "CODEX_SANDBOX"}

// loginTimeout bounds how long a login waits for the person to finish in the
// browser.
const loginTimeout = 5 * time.Minute

// authDeps are the parts of `auth` a test replaces: the credential store, the
// human check, and the browser.
type authDeps struct {
	vault       *secret.OAuthVault
	requireUser func(cmd *cobra.Command) error
	openBrowser func(url string) error
	getenv      func(string) string
}

func defaultAuthDeps() *authDeps {
	return &authDeps{
		vault:       secret.NewOAuthVault(),
		requireUser: requireHuman,
		openBrowser: openInBrowser,
		getenv:      os.Getenv,
	}
}

func newAuthCmd() *cobra.Command { return newAuthCmdWith(defaultAuthDeps()) }

func newAuthCmdWith(d *authDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Sign monitaur in to a server that uses OAuth (people only)",
		Long: "auth manages the logins monitaur uses to wait on an MCP server that signs\n" +
			"people in with OAuth, such as a hosted Slack or Linear server.\n\n" +
			"`auth login` opens a browser and takes a person's consent. It refuses to\n" +
			"run for an agent or a script, and nothing else in monitaur can start one:\n" +
			"a wait only ever uses, and refreshes, a login a person already made.\n" +
			"Logins are kept in the OS keychain, the way Claude Code keeps its own.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newAuthLoginCmd(d), newAuthStatusCmd(d), newAuthLogoutCmd(d))
	return cmd
}

type loginFlags struct {
	configRef    string
	clientID     string
	clientSecret string
	port         int
	noBrowser    bool
	timeout      time.Duration
}

func newAuthLoginCmd(d *authDeps) *cobra.Command {
	var lf loginFlags
	cmd := &cobra.Command{
		Use:   "login [<server-url>] [--config-ref FILE#NAME]",
		Short: "Sign in to an OAuth MCP server in a browser (people only)",
		Long: "login signs monitaur in to a streamable-HTTP MCP server. It discovers the\n" +
			"server's authorization server, registers monitaur with it (or uses the\n" +
			"client you give with --client-id), opens your browser for consent, and\n" +
			"stores the resulting login. Later `wait mcp` runs use and refresh it\n" +
			"without a browser, until the server revokes it.\n\n" +
			"It must be run by a person, in a terminal of their own: not from an agent,\n" +
			"a script, or a shell an agent started. Inside Claude Code, open a separate\n" +
			"terminal; `!` runs without a terminal and is refused.",
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAuthLogin(cmd, d, &lf, args)
		},
	}
	f := cmd.Flags()
	f.StringVar(&lf.configRef, "config-ref", "", "take the server URL from an MCP config entry, FILE#NAME")
	f.StringVar(&lf.clientID, "client-id", "", "a client you registered with the server, instead of registering monitaur automatically")
	f.StringVar(&lf.clientSecret, "client-secret", "", "the registered client's secret, by reference only, such as env:NAME")
	f.IntVar(&lf.port, "port", 0, "loopback port for the browser redirect (default: any free port); a registered client's redirect URI fixes it")
	f.BoolVar(&lf.noBrowser, "no-browser", false, "print the URL instead of opening a browser")
	f.DurationVar(&lf.timeout, "timeout", loginTimeout, "how long to wait for you to finish in the browser")
	return cmd
}

func newAuthStatusCmd(d *authDeps) *cobra.Command {
	return &cobra.Command{
		Use:           "status [<server-url>]",
		Short:         "Show which logins are stored, without showing any token",
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAuthStatus(cmd, d, args)
		},
	}
}

func newAuthLogoutCmd(d *authDeps) *cobra.Command {
	return &cobra.Command{
		Use:   "logout <server-url>",
		Short: "Forget the stored login for a server",
		Long: "logout deletes the stored login on this machine. It does not revoke the\n" +
			"token at the server; do that in the service's own settings if it matters.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := secret.NormalizeServerURL(args[0])
			if err != nil {
				return usageErr(err)
			}
			existed, err := d.vault.Delete(key)
			if err != nil {
				return fmt.Errorf("remove the login: %w", err)
			}
			if !existed {
				cmd.Printf("no stored login for %s\n", key)
				return nil
			}
			cmd.Printf("removed the stored login for %s (the token is still valid at the server until it expires or you revoke it there)\n", key)
			return nil
		},
	}
}

// requireHuman refuses unless a person is at a terminal: stdin and stderr must
// both be one, and no agent runtime may have marked the environment. None of
// this stops a determined program that allocates its own terminal — the
// browser consent is what no program can supply — but it stops the ordinary
// way an agent would try, and it says why.
func requireHuman(cmd *cobra.Command) error {
	return checkHuman(os.Getenv, os.Stdin, os.Stderr)
}

func checkHuman(getenv func(string) string, stdin, stderr *os.File) error {
	for _, m := range agentMarkers {
		if getenv(m) != "" {
			return usagef("`monitaur auth login` is for people, and %s says this shell belongs to an agent. "+
				"Open a terminal of your own and run it there", m)
		}
	}
	if !isInteractive(stdin) || !isInteractive(stderr) {
		return usagef("`monitaur auth login` needs a person at a terminal: stdin and stderr must both be one. " +
			"Run it in a terminal window, not from a script, a pipe, or an agent")
	}
	return nil
}

// isInteractive reports whether f is a terminal. A character device that is
// not /dev/null is the closest the standard library offers; /dev/null is
// excluded because it is the one a script redirects to.
func isInteractive(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(fi, null)
}

func runAuthLogin(cmd *cobra.Command, d *authDeps, lf *loginFlags, args []string) error {
	if err := d.requireUser(cmd); err != nil {
		return err
	}
	serverURL, err := loginTarget(lf, args)
	if err != nil {
		return usageErr(err)
	}
	u, _ := url.Parse(serverURL)

	cmd.PrintErrf("Signing in to %s. monitaur will ask it to let it read on your behalf, and keep the login on this machine.\n", u.Hostname())

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", lf.port))
	if err != nil {
		return usageErr(fmt.Errorf("listen for the browser redirect: %w", err))
	}
	defer func() { _ = ln.Close() }()
	redirect := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	if lf.clientID != "" {
		// A hand-registered client's redirect URI is matched exactly, and
		// the apps people register name localhost, not the numeric address.
		redirect = fmt.Sprintf("http://localhost:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	}

	cb := newCallbackServer(ln)
	defer cb.close()

	var captured struct {
		cfg *oauth2.Config
		tok *oauth2.Token
	}
	hcfg := &auth.AuthorizationCodeHandlerConfig{
		RedirectURL:         redirect,
		RequestRefreshToken: true,
		AuthorizationCodeFetcher: func(ctx context.Context, a *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			cmd.PrintErrf("\nSign in to %s in your browser:\n\n  %s\n\n", u.Hostname(), a.URL)
			if !lf.noBrowser {
				if err := d.openBrowser(a.URL); err != nil {
					cmd.PrintErrf("(could not open a browser: %v; open the URL above yourself)\n", err)
				}
			}
			cmd.PrintErrf("Waiting for you to finish in the browser...\n")
			return cb.wait(ctx)
		},
		NewTokenSource: func(ctx context.Context, cfg *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			captured.cfg, captured.tok = cfg, tok
			return cfg.TokenSource(ctx, tok), nil
		},
	}
	if lf.clientID != "" {
		creds := &oauthex.ClientCredentials{ClientID: lf.clientID}
		if lf.clientSecret != "" {
			sec, rerr := secret.NewStore(strings.NewReader("")).Resolve(lf.clientSecret)
			if rerr != nil {
				return usageErr(fmt.Errorf("client secret %s: %w", lf.clientSecret, rerr))
			}
			creds.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: sec.Value}
		}
		hcfg.PreregisteredClient = creds
	} else {
		if lf.clientSecret != "" {
			return usagef("--client-secret needs --client-id")
		}
		hcfg.DynamicClientRegistrationConfig = &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				RedirectURIs:  []string{redirect},
				ClientName:    "monitaur",
				GrantTypes:    []string{"authorization_code", "refresh_token"},
				ResponseTypes: []string{"code"},
			},
		}
	}
	handler, err := auth.NewAuthorizationCodeHandler(hcfg)
	if err != nil {
		return usageErr(fmt.Errorf("set up the login: %w", err))
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), lf.timeout)
	defer cancel()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "monitaur", Version: version()}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:             serverURL,
		OAuthHandler:         handler,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the login was not finished in time (%s): %w", lf.timeout, err)
		}
		if strings.Contains(err.Error(), "no configured client registration methods") {
			return fmt.Errorf("%s does not let programs register themselves, so it needs a client id from "+
				"an app registered with it. Pass --client-id (and --client-secret env:NAME if it has one), "+
				"or use a config entry that carries an oauth.clientId: %w", u.Hostname(), err)
		}
		return fmt.Errorf("the login failed: %w", err)
	}
	_ = sess.Close()

	if captured.cfg == nil || captured.tok == nil {
		cmd.Printf("%s did not ask for a login; nothing was stored. It may not need one.\n", serverURL)
		return nil
	}
	g := secret.OAuthGrant{
		ServerURL:    serverURL,
		ClientID:     captured.cfg.ClientID,
		ClientSecret: captured.cfg.ClientSecret,
		AuthURL:      captured.cfg.Endpoint.AuthURL,
		TokenURL:     captured.cfg.Endpoint.TokenURL,
		AuthStyle:    int(captured.cfg.Endpoint.AuthStyle),
		Scopes:       captured.cfg.Scopes,
		Token: secret.OAuthToken{
			AccessToken:  captured.tok.AccessToken,
			TokenType:    captured.tok.TokenType,
			RefreshToken: captured.tok.RefreshToken,
			Expiry:       captured.tok.Expiry,
		},
	}
	where, err := d.vault.Save(g)
	if err != nil {
		return fmt.Errorf("the login worked but could not be stored: %w", err)
	}
	cmd.Printf("signed in to %s\nstored in %s\n", serverURL, where)
	if g.Token.RefreshToken == "" {
		cmd.Printf("note: the server issued no refresh token, so this login stops working when the access token expires%s and you will need to sign in again\n",
			expirySuffix(g.Token.Expiry))
	}
	return nil
}

func expirySuffix(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return " (" + t.Local().Format(time.RFC1123) + ")"
}

// loginTarget works out which endpoint to sign in to, from a URL or from an MCP
// config entry.
func loginTarget(lf *loginFlags, args []string) (string, error) {
	switch {
	case lf.configRef != "" && len(args) > 0:
		return "", errors.New("give a server URL or --config-ref, not both")
	case lf.configRef != "":
		spec, err := mcpsrc.LoadConfigRef(lf.configRef)
		if err != nil {
			return "", err
		}
		if spec.Stdio() {
			return "", fmt.Errorf("%s is a local stdio server, which has no login to make", lf.configRef)
		}
		// The entry's pre-registered client is the default; a flag overrides it.
		if lf.clientID == "" {
			lf.clientID = spec.OAuthClientID
		}
		if lf.port == 0 {
			lf.port = spec.OAuthCallbackPort
		}
		return secret.NormalizeServerURL(spec.URL)
	case len(args) == 1:
		return secret.NormalizeServerURL(args[0])
	default:
		return "", errors.New("give a server URL or --config-ref FILE#NAME")
	}
}

func runAuthStatus(cmd *cobra.Command, d *authDeps, args []string) error {
	var grants []secret.OAuthGrant
	if len(args) == 1 {
		g, err := d.vault.Load(args[0])
		if errors.Is(err, secret.ErrNotFound) {
			cmd.Printf("no stored login for %s\n", args[0])
			return nil
		}
		if err != nil {
			return err
		}
		grants = []secret.OAuthGrant{g}
	} else {
		var err error
		if grants, err = d.vault.List(); err != nil {
			return err
		}
	}
	if len(grants) == 0 {
		cmd.Println("no stored logins")
		return nil
	}
	now := time.Now()
	for _, g := range grants {
		cmd.Printf("%s\n", g.ServerURL)
		cmd.Printf("  client:   %s\n", g.ClientID)
		cmd.Printf("  access:   %s\n", accessState(g.Token, now))
		cmd.Printf("  refresh:  %s\n", refreshState(g.Token))
		if len(g.Scopes) > 0 {
			cmd.Printf("  scopes:   %s\n", strings.Join(g.Scopes, " "))
		}
	}
	return nil
}

func accessState(t secret.OAuthToken, now time.Time) string {
	switch {
	case t.AccessToken == "":
		return "none"
	case t.Expiry.IsZero():
		return "no expiry recorded"
	case t.Expiry.After(now):
		return "valid for " + t.Expiry.Sub(now).Round(time.Second).String()
	default:
		return "expired " + now.Sub(t.Expiry).Round(time.Second).String() + " ago"
	}
}

func refreshState(t secret.OAuthToken) string {
	if t.RefreshToken == "" {
		return "none: this login ends when the access token expires"
	}
	return "held: monitaur renews the access token itself"
}

// callbackServer receives the browser's redirect on the loopback listener.
type callbackServer struct {
	srv *http.Server
	ch  chan callbackResult
}

type callbackResult struct {
	res *auth.AuthorizationResult
	err error
}

func newCallbackServer(ln net.Listener) *callbackServer {
	cb := &callbackServer{ch: make(chan callbackResult, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := q.Get("error"); e != "" {
			msg := e
			if d := q.Get("error_description"); d != "" {
				msg += ": " + d
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<p>Sign-in failed: %s</p><p>You can close this tab.</p>", html.EscapeString(msg))
			select {
			case cb.ch <- callbackResult{err: fmt.Errorf("the server refused the sign-in: %s", msg)}:
			default:
			}
			return
		}
		if q.Get("code") == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "<p>Signed in. You can close this tab and return to the terminal.</p>")
		select {
		case cb.ch <- callbackResult{res: &auth.AuthorizationResult{
			Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss"),
		}}:
		default:
		}
	})
	cb.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = cb.srv.Serve(ln) }()
	return cb
}

func (c *callbackServer) wait(ctx context.Context) (*auth.AuthorizationResult, error) {
	select {
	case r := <-c.ch:
		return r.res, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *callbackServer) close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = c.srv.Shutdown(ctx)
}

// openInBrowser opens u in the default browser.
func openInBrowser(u string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", u)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		c = exec.Command("xdg-open", u)
	}
	return c.Start()
}
