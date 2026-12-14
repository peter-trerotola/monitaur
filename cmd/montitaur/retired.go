package main

import (
	"github.com/spf13/cobra"
)

// retiredSource is a source that used to exist. It keeps its subcommand name
// claimed so that an invocation written against an older version fails with a
// sentence that says where the capability went, rather than with cobra's
// "unknown command" — which reads, wrongly, as a typo.
type retiredSource struct {
	// name is the subcommand that used to be a source.
	name string
	// short is the one-line help, which says it is gone.
	short string
	// advice is the migration note, printed to stderr. It is deliberately
	// two lines: what replaced it, and the command to run instead.
	advice string
}

// retiredSources are the sources this build no longer has.
var retiredSources = []retiredSource{
	{
		name:  "slack",
		short: "Removed in v2: wait on Slack through the mcp source",
		advice: "the slack source was removed in v2: Slack is waited on through the mcp source, " +
			"which reaches it via any Slack MCP server and needs no custom Slack app.\n" +
			"Try: montitaur wait mcp --config-ref ~/.claude.json#slack --tool get_channel_history " +
			`--args '{"channel_id":"C0123ABCD"}' --jq 'any(.messages[]?.text; test("ship it"))' ` +
			"— see `montitaur skill` or the cookbook for the whole recipe.",
	},
}

// newRetiredSourceCmd builds the subcommand that reports one retired source.
// It exits 2, the usage code: the invocation describes a run this build cannot
// carry out, which is exactly what exit 2 means everywhere else.
func newRetiredSourceCmd(r retiredSource) *cobra.Command {
	return &cobra.Command{
		Use:           r.name,
		Short:         r.short,
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		// Flags the old source took are still accepted and ignored, so
		// that an old command line reaches this message instead of
		// failing on an unknown flag first.
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		RunE: func(*cobra.Command, []string) error {
			return usagef("%s", r.advice)
		},
	}
}
