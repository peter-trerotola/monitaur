package mcpsrc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/peter-trerotola/montitaur/internal/source"
)

func TestClassify(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want kind
	}{
		{"nil", nil, kindOther},
		{"network", errors.New("dial tcp 10.0.0.1:443: connect: connection refused"), kindOther},
		{"starting up", errors.New("server is still warming up"), kindOther},

		{"401", errors.New(`calling "tools/call": 401 Unauthorized`), kindAuth},
		{"403", errors.New("403 forbidden"), kindAuth},
		{"bad credentials", errors.New("github says: Bad credentials"), kindAuth},
		{"expired", errors.New("token expired at 2026-01-01"), kindAuth},

		{"oauth challenge", errors.New(`401 unauthorized: WWW-Authenticate: Bearer resource_metadata=...`), kindOAuth},
		// "oauth" without a refusal is not an OAuth demand: a server may
		// simply have the word in its name.
		{"oauth in passing", errors.New("starting oauth-proxy-mcp server"), kindOther},

		{"unknown tool", errors.New(`unknown tool "list_isues"`), kindMissingTool},
		{"method not found", &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "no"}, kindMissingTool},

		{"invalid params text", errors.New(`invalid params: field "repo" is required`), kindRequest},
		{"invalid params code", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "no"}, kindRequest},
		{"schema", errors.New("schema validation failed for argument limit"), kindRequest},

		// The transport reports a refused credential by closing the
		// connection, so the sentinel and the 401 arrive together. The
		// 401 is what matters: this is auth, not a flaky link. Linux
		// produced exactly this string where macOS did not, so it is
		// pinned here rather than left to the platform.
		{"401 wrapped in a closed connection",
			fmt.Errorf("%w: calling \"initialize\": sending \"initialize\": Unauthorized", mcpsdk.ErrConnectionClosed),
			kindAuth},

		{"session missing", mcpsdk.ErrSessionMissing, kindSession},
		{"connection closed", mcpsdk.ErrConnectionClosed, kindSession},
		{"wrapped session", fmt.Errorf("call: %w", mcpsdk.ErrSessionMissing), kindSession},
		{"broken pipe", errors.New("write |1: broken pipe"), kindSession},
		{"killed", errors.New("process exited: signal: killed"), kindSession},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := classify(tc.err); got != tc.want {
				t.Errorf("classify(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// TestWrapIsFatalOnlyWhenWaitingCannotHelp pins the policy, because the whole
// value of the classification is which errors end the run.
func TestWrapIsFatalOnlyWhenWaitingCannotHelp(t *testing.T) {
	t.Parallel()
	s := &Source{cfg: Config{ServerCmd: "fake", Tool: "probe"}, target: "probe@fake"}

	fatal := map[kind]bool{
		kindAuth: true, kindOAuth: true, kindMissingTool: true, kindRequest: true,
		kindSession: false, kindOther: false,
	}
	samples := map[kind]error{
		kindAuth:        errors.New("401 unauthorized"),
		kindOAuth:       errors.New("401 unauthorized: www-authenticate: Bearer"),
		kindMissingTool: errors.New("unknown tool"),
		kindRequest:     errors.New("invalid params"),
		kindSession:     mcpsdk.ErrConnectionClosed,
		kindOther:       errors.New("connection refused"),
	}
	for k, want := range fatal {
		err := s.wrap("call probe", samples[k])
		if got := source.IsFatal(err); got != want {
			t.Errorf("kind %d: fatal = %v, want %v (error: %v)", k, got, want, err)
		}
	}
	if s.wrap("call probe", nil) != nil {
		t.Error("wrap turned a nil error into an error")
	}
}
