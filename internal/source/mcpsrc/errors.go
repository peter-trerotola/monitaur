package mcpsrc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/peter-trerotola/monitaur/internal/source"
)

// kind is how an MCP failure should be treated.
type kind int

const (
	// kindOther is every failure that waiting might fix: a network error,
	// a server that is still starting, an unrecognised JSON-RPC error.
	kindOther kind = iota
	// kindAuth is a refused credential, which is worth one re-resolution
	// and is fatal after that.
	kindAuth
	// kindMissingTool is a tool the server does not have.
	kindMissingTool
	// kindRequest is a request the server will refuse however often it is
	// sent: arguments that fail its input schema, a method it does not
	// implement.
	kindRequest
	// kindSession is a session that is gone: the process exited, the HTTP
	// session id was forgotten, the connection closed. Reconnecting is
	// exactly the right response, so this is retryable.
	kindSession
	// kindOAuth is a server demanding the interactive authorization flow
	// this version does not implement.
	kindOAuth
	// kindUnstartable is a stdio server command that cannot be started at
	// all: a missing executable, an unusable path. It will not start on a
	// later tick either.
	kindUnstartable
)

// missingToolHints are the phrases servers use for a tool that is not there.
// The protocol gives no dedicated code — the SDK and most servers answer
// tools/call for an unknown name with invalid-params and a sentence — so the
// text is what there is to go on.
var missingToolHints = []string{
	"unknown tool", "tool not found", "no such tool", "unknown method",
	"tool does not exist", "not a valid tool",
}

// authHints are the phrases that mean the credential was refused. The HTTP
// transport surfaces a 401 or 403 as an error mentioning the status, and a
// stdio server that wraps an API usually says so in words.
var authHints = []string{
	"401", "403", "unauthorized", "unauthenticated", "forbidden",
	"invalid token", "invalid_token", "invalid api key", "invalid_api_key",
	"token expired", "expired token", "bad credentials", "permission denied",
	"authentication failed", "not authenticated",
}

// oauthHints are the phrases that mean the server wants an interactive
// authorization flow rather than a static credential.
var oauthHints = []string{
	"www-authenticate", "oauth", "authorization_required",
	"authorization server", "dynamic client registration",
}

// requestHints are the phrases that mean the request itself is wrong, so
// repeating it unchanged cannot help: arguments that fail the tool's input
// schema, a malformed call.
var requestHints = []string{
	"invalid params", "invalid_params", "invalid arguments", "invalid argument",
	"invalid request", "invalid_request", "validation failed", "schema validation",
	"does not validate", "missing required",
}

// sessionHints are the phrases that mean the session is gone and a fresh
// connection is the fix.
var sessionHints = []string{
	"session not found", "connection closed", "broken pipe",
	"eof", "use of closed network connection", "process exited",
	"server closed", "no such session", "signal:",
}

// classify reads an MCP failure.
//
// A JSON-RPC error's code is used where it is decisive and its message where
// it is not: the protocol reserves no code for "that tool does not exist", so
// a server's own wording is the only signal available. The hint lists are
// deliberately small, and anything unrecognised is retryable — the engine
// backing off and trying again is the safe default, and a wait that should
// have stopped still stops at its --timeout.
func classify(err error) kind {
	if err == nil {
		return kindOther
	}
	// A command that cannot be started is checked first: it is the one
	// failure whose cause is certain, and its message ("not found") would
	// otherwise be read as prose by the hint lists.
	var execErr *exec.Error
	var pathErr *fs.PathError
	if errors.Is(err, exec.ErrNotFound) || errors.As(err, &execErr) || errors.As(err, &pathErr) {
		return kindUnstartable
	}

	msg := strings.ToLower(err.Error())
	var wire *jsonrpc.Error
	code := int64(0)
	if errors.As(err, &wire) {
		code = wire.Code
	}

	switch {
	case containsAny(msg, oauthHints) && containsAny(msg, authHints):
		// A bare "oauth" in a message says little; a 401 that also
		// names the authorization server is the real thing.
		return kindOAuth
	case containsAny(msg, authHints):
		return kindAuth
	case containsAny(msg, missingToolHints):
		return kindMissingTool
	case containsAny(msg, requestHints):
		return kindRequest
	case code == jsonrpc.CodeMethodNotFound:
		return kindMissingTool
	case code == jsonrpc.CodeInvalidParams, code == jsonrpc.CodeInvalidRequest, code == jsonrpc.CodeParseError:
		return kindRequest
	case errors.Is(err, mcpsdk.ErrSessionMissing), errors.Is(err, mcpsdk.ErrConnectionClosed):
		// Checked after the message, not before it: the transport
		// reports a refused credential by closing the connection and
		// wrapping it, so this sentinel arrives on top of genuine auth
		// failures as well as genuine drops — `connection closed:
		// calling "initialize": Unauthorized` is a 401, not a flaky
		// link, and retrying it forever would be the wrong answer.
		return kindSession
	case containsAny(msg, sessionHints):
		return kindSession
	default:
		return kindOther
	}
}

// containsAny reports whether msg names one of the hints.
func containsAny(msg string, hints []string) bool {
	for _, h := range hints {
		if strings.Contains(msg, h) {
			return true
		}
	}
	return false
}

// wrap turns an MCP failure into the error the engine should see: fatal for
// anything no amount of waiting fixes, plain for everything else.
//
// A credential error reaching here has already had its one re-resolution, so
// it is fatal by the time it is wrapped.
func (s *Source) wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrLoginRequired) || strings.Contains(err.Error(), ErrLoginRequired.Error()) {
		return source.Fatal(fmt.Errorf("mcpsrc: %s: %s needs a person to sign in again (%w). "+
			"Run `monitaur auth login %s` in a terminal yourself; an agent or a script cannot do it",
			what, s.serverLabel(), err, s.cfg.URL))
	}
	switch classify(err) {
	case kindAuth:
		return source.Fatal(fmt.Errorf("mcpsrc: %s: %s refused the credential: %w%s",
			what, s.serverLabel(), err, s.noCredentialHint()))
	case kindUnstartable:
		return source.Fatal(fmt.Errorf("mcpsrc: %s: cannot start the server %q: %w; check the command is installed and on PATH",
			what, s.serverLabel(), err))
	case kindOAuth:
		return source.Fatal(fmt.Errorf("mcpsrc: %s: %s wants an interactive OAuth flow, which this version does not do (%w); "+
			"use a server that accepts a static token, or run it locally over stdio with --server-cmd", what, s.serverLabel(), err))
	case kindMissingTool:
		return source.Fatal(fmt.Errorf("mcpsrc: %s: %s has no such tool (%w); run the server and list its tools to see the names it offers",
			what, s.serverLabel(), err))
	case kindRequest:
		return source.Fatal(fmt.Errorf("mcpsrc: %s: %s rejected the request (%w); check --args against the tool's input schema",
			what, s.serverLabel(), err))
	default:
		// A dropped session and everything unrecognised are plain
		// errors: the engine reconnects after a backoff, which is the
		// right answer to a server that restarted.
		return fmt.Errorf("mcpsrc: %s: %w", what, err)
	}
}

// noCredentialHint explains a 401 from a remote server that was never sent a
// credential. A bare "Unauthorized" there reads like a bad token, when the
// real situation is that nothing was offered: either the server wants a static
// token monitaur was not given, or it only speaks interactive OAuth, which a
// headless poller cannot do. It is empty when a credential was sent, since
// then the plain message is already the whole story.
func (s *Source) noCredentialHint() string {
	if s.cfg.URL == "" || s.cfg.OAuth != nil {
		return ""
	}
	for k := range s.cfg.Headers {
		if strings.EqualFold(k, "Authorization") {
			return ""
		}
	}
	return "; monitaur sent no Authorization header. If the server accepts a static token, " +
		"pass --token env:NAME (or --header). If it signs people in with OAuth, " +
		"a person can run `monitaur auth login " + s.cfg.URL + "` in a terminal once"
}
