package main

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaur/internal/config"
	"github.com/peter-trerotola/monitaur/internal/engine"
	"github.com/peter-trerotola/monitaur/internal/event"
	"github.com/peter-trerotola/monitaur/internal/mcp"
	"github.com/peter-trerotola/monitaur/internal/secret"
)

func newServeCmd() *cobra.Command {
	var transport string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve monitaur as a Model Context Protocol server",
		Long: "serve speaks the Model Context Protocol on stdin and stdout, so an agent\n" +
			"can start a wait as a tool call instead of spawning a process per wait.\n" +
			"Messages are newline-delimited JSON-RPC 2.0, which is what the MCP stdio\n" +
			"transport prescribes. There is no network listener.\n\n" +
			"The tools are watch_start, watch_result, watch_cancel and watch_list. A\n" +
			"client disconnect cancels every wait the session started and exits 0.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if transport != "stdio" {
				return usagef("unsupported transport %q; serve speaks stdio", transport)
			}
			// stdin is the protocol channel, so the usual
			// interrupt handling is still worth having: a client
			// that dies without closing the pipe leaves the
			// process waiting on a read otherwise.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			srv := mcp.New(serveRunner(), version())
			if err := srv.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout()); err != nil {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&transport, "transport", "stdio", `MCP transport ("stdio")`)
	return cmd
}

// serveRunner builds the function the MCP server starts runs with. It is the
// same path `monitaur wait -c file` takes — resolve credentials, register
// them with the encoder's redactor, compile matchers, construct sources, run —
// with two differences the transport forces:
//
//   - stdin carries the protocol, so it cannot also carry a credential: a
//     "stdin:" reference fails rather than eating a request.
//   - there is no terminal to stream to, so diagnostics are dropped by the
//     encoder the server hands in rather than written to stderr.
//
// A run has `wait` semantics: it is satisfied by its first match and exits 0,
// which is what makes watch_result with wait=true the one call an agent needs.
// Every match the run did produce is still reported, so a run that ends on a
// timeout or a cancellation reports what it saw.
func serveRunner() mcp.RunFunc {
	return func(ctx context.Context, f *config.File, enc *event.Encoder) (engine.Result, error) {
		bc := &buildCtx{
			opts:    &sourceOpts{},
			secrets: secret.NewStore(strings.NewReader("")),
		}

		bc.oauth = secret.NewOAuthVault()
		bc.redact = enc.Redactor().Register

		opts, st, _, err := engineOptions(f, &runFlags{}, bc, enc, false)
		if err != nil {
			return engine.Result{ExitCode: exitUsage, Reason: err.Error()}, err
		}

		// Nothing the server writes may contain a credential, exactly
		// as on the command line.
		bc.secrets.RegisterWithRedactor(enc.Redactor().Register)
		for _, w := range bc.secrets.Warnings() {
			_ = enc.Encode(event.Log(nowUTC(), w.Error()))
		}

		res, runErr := engine.Run(ctx, opts)
		if st != nil && res.ExitCode == engine.ExitMatched {
			_ = st.Remove()
		}
		return res, runErr
	}
}
