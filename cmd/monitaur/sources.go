package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/peter-trerotola/monitaur/internal/config"
	"github.com/peter-trerotola/monitaur/internal/source"
	"github.com/peter-trerotola/monitaur/internal/source/execsrc"
	"github.com/peter-trerotola/monitaur/internal/source/filesrc"
	"github.com/peter-trerotola/monitaur/internal/source/ghsrc"
	"github.com/peter-trerotola/monitaur/internal/source/grpcsrc"
	"github.com/peter-trerotola/monitaur/internal/source/httpsrc"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
	"github.com/peter-trerotola/monitaur/internal/source/pgsrc"
	"github.com/peter-trerotola/monitaur/internal/source/ssesrc"
	"github.com/peter-trerotola/monitaur/internal/source/webhooksrc"
	"github.com/peter-trerotola/monitaur/internal/source/wssrc"
)

// defaultInterval is the poll cadence used when a polling source is given no
// interval. Sources that poll refuse a zero interval, and "wait for this
// endpoint once a second" is the obvious thing someone means.
const defaultInterval = time.Second

// sourceOpts carries the source-specific flag values for one invocation. One
// struct holds every source's flags because exactly one source subcommand
// runs per process, which keeps the registry entries to a single field each.
type sourceOpts struct {
	// file, and grpc: both spell their observation mode --mode, and only
	// one source runs per process, so one field carries both.
	path      string
	mode      string
	poll      bool
	fromStart bool

	// exec
	cmd     string
	envPass []string

	// http, sse, ws
	url          string
	method       string
	send         string
	token        string
	headers      []string
	pingInterval string

	// grpc
	addr               string
	request            string
	proto              string
	reflection         bool
	useTLS             bool
	insecureSkipVerify bool

	// github
	repo      string
	event     string
	pr        int
	workflow  string
	transport string

	// pg
	dsn      string
	channels []string
	query    string

	// webhook
	listen     string
	hookPath   string
	hmacSecret string
	hmacHeader string

	// mcp
	serverCmd string
	configRef string
	tool      string
	toolArgs  string
	env       []string
}

// sourceDef registers one compiled-in source: its subcommand surface and the
// function that turns a validated condition into a running source.
//
// Adding a source is one entry in [sourceDefs]; nothing else in the CLI knows
// the set of sources, so a later wave plugs its source in here alone.
type sourceDef struct {
	// name is the subcommand name, matching the config file's source kind.
	name string
	// short is the subcommand's one-line help.
	short string
	// argDoc documents the optional positional argument, which is an
	// alternative spelling of the source's principal flag.
	argDoc string
	// target returns the source's principal argument from the flags.
	target func(*sourceOpts) string
	// flags registers the source's own flags.
	flags func(*pflag.FlagSet, *sourceOpts)
	// input routes the flags only this source has onto the condition it
	// describes. It is nil for a source whose whole surface is already in
	// the shared mapping (a url, a method, headers, a body, a token).
	input func(*sourceOpts, *config.FlagInput)
	// build constructs the source from a validated condition.
	build func(*buildCtx, config.Condition) (source.Source, error)
}

// sourceDefs is the registry of compiled-in sources, in display order.
var sourceDefs = []*sourceDef{
	fileSourceDef, execSourceDef, httpSourceDef, sseSourceDef,
	wsSourceDef, grpcSourceDef, mcpSourceDef, githubSourceDef,
	pgSourceDef, webhookSourceDef,
}

func lookupSource(name string) (*sourceDef, bool) {
	for _, d := range sourceDefs {
		if d.name == name {
			return d, true
		}
	}
	return nil, false
}

// interval picks the poll cadence for a condition, falling back to
// [defaultInterval] so that a source which refuses zero still runs.
func interval(c config.Condition) time.Duration {
	if d := c.Interval.Duration(); d > 0 {
		return d
	}
	return defaultInterval
}

var fileSourceDef = &sourceDef{
	name:   "file",
	short:  "Watch a file, a directory or a glob for new content",
	argDoc: "[<path>]",
	target: func(o *sourceOpts) string { return o.path },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.path, "path", "", "file, directory or doublestar glob to watch")
		f.StringVar(&o.mode, "mode", string(filesrc.ModeLines), `report new "lines" or whole-file "content"`)
		f.BoolVar(&o.poll, "poll", false, "stat instead of using filesystem notifications")
		f.BoolVar(&o.fromStart, "from-start", false, "read an existing file from byte zero instead of its end")
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		mode := filesrc.Mode(bc.opts.mode)
		if mode == "" {
			mode = filesrc.ModeLines
		}
		return filesrc.New(filesrc.Config{
			Path:         c.Path,
			Mode:         mode,
			Poll:         bc.opts.poll,
			PollInterval: c.Interval.Duration(),
			FromStart:    bc.opts.fromStart,
		})
	},
}

var execSourceDef = &sourceDef{
	name:   "exec",
	short:  "Run a command on an interval and observe its output",
	argDoc: "[<command>]",
	target: func(o *sourceOpts) string { return o.cmd },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.cmd, "cmd", "", "command line to run on each tick")
		f.StringSliceVar(&o.envPass, "env-pass", nil, "parent environment variables to forward to the child (repeatable)")
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		cfg := execsrc.Config{
			Interval: interval(c),
			EnvPass:  bc.opts.envPass,
		}
		switch len(c.Cmd) {
		case 0:
			return nil, fmt.Errorf("exec source needs a command")
		case 1:
			cfg.Cmd = c.Cmd[0]
		default:
			cfg.Argv = c.Cmd
		}
		return execsrc.New(cfg)
	},
}

var httpSourceDef = &sourceDef{
	name:   "http",
	short:  "Poll an HTTP endpoint and observe each response",
	argDoc: "[<url>]",
	target: func(o *sourceOpts) string { return o.url },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.url, "url", "", "endpoint to poll")
		f.StringVar(&o.method, "method", "", "HTTP method (default GET)")
		f.StringArrayVar(&o.headers, "header", nil, "request header as \"Name: value\" (repeatable)")
		f.StringVar(&o.token, "token", "", "credential reference, such as env:GITHUB_TOKEN")
		f.StringVar(&o.send, "send", "", "request body")
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		headers, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		cfg := httpsrc.Config{
			URL:        c.URL,
			Method:     c.Method,
			Headers:    headers,
			TokenValue: token.value,
			Body:       c.Send,
			Interval:   interval(c),
		}
		if token.reresolve != nil {
			cfg.Reresolve = token.reresolve
		}
		return httpsrc.New(cfg)
	},
}

var sseSourceDef = &sourceDef{
	name:   "sse",
	short:  "Stream a server-sent-events endpoint",
	argDoc: "[<url>]",
	target: func(o *sourceOpts) string { return o.url },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.url, "url", "", "event-stream endpoint to connect to")
		f.StringArrayVar(&o.headers, "header", nil, "request header as \"Name: value\" (repeatable)")
		f.StringVar(&o.token, "token", "", "credential reference, such as env:API_TOKEN")
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		headers, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		return ssesrc.New(ssesrc.Config{
			URL:        c.URL,
			Headers:    headers,
			TokenValue: token.value,
		})
	},
}

var wsSourceDef = &sourceDef{
	name:   "ws",
	short:  "Subscribe to a websocket and observe every message",
	argDoc: "[<url>]",
	target: func(o *sourceOpts) string { return o.url },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.url, "url", "", "ws or wss endpoint to connect to")
		f.StringArrayVar(&o.headers, "header", nil, "handshake header as \"Name: value\" (repeatable)")
		f.StringVar(&o.token, "token", "", "credential reference, such as env:API_TOKEN")
		f.StringVar(&o.send, "send", "", "message sent once after each handshake, such as a subscribe frame")
		f.StringVar(&o.pingInterval, "ping-interval", "", "liveness ping cadence (negative disables pinging)")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.PingInterval = o.pingInterval
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		headers, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		return wssrc.New(wssrc.Config{
			URL:          c.URL,
			Headers:      headers,
			TokenValue:   token.value,
			Send:         c.Send,
			PingInterval: c.PingInterval.Duration(),
		})
	},
}

var grpcSourceDef = &sourceDef{
	name:   "grpc",
	short:  "Poll a unary gRPC method or follow a server stream",
	argDoc: "[<addr>]",
	target: func(o *sourceOpts) string { return o.addr },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.addr, "addr", "", "server address, such as api.example.com:443")
		f.StringVar(&o.method, "method", "", "fully qualified method, as pkg.Service/Method")
		f.StringVar(&o.mode, "mode", "", `observe by "stream", by "poll", or "auto" to decide from the method`)
		f.StringVar(&o.request, "request", "", "request message in protobuf JSON")
		f.StringVar(&o.proto, "proto", "", "FileDescriptorSet describing the method, from protoc --descriptor_set_out")
		f.BoolVar(&o.reflection, "reflection", false, "describe the method from the server's reflection service instead")
		f.BoolVar(&o.useTLS, "tls", false, "dial with transport credentials")
		f.BoolVar(&o.insecureSkipVerify, "insecure-skip-verify", false, "do not verify the server certificate (--tls only)")
		f.StringVar(&o.token, "token", "", "credential reference sent as bearer metadata, such as env:API_TOKEN")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.SourceMode = o.mode
		in.Request = o.request
		in.Reflection = o.reflection
		in.Proto = o.proto
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		_, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		// request is the grpc spelling; send is accepted as a synonym so
		// that one condition shape serves every body-carrying source.
		body := c.Request
		if body == "" {
			body = c.Send
		}
		cfg := grpcsrc.Config{
			Addr:               c.Addr,
			Method:             c.Method,
			Mode:               grpcsrc.Mode(c.Mode),
			RequestJSON:        body,
			Proto:              c.Proto,
			UseReflection:      c.Reflection,
			Interval:           interval(c),
			TokenValue:         token.value,
			TLS:                bc.opts.useTLS,
			InsecureSkipVerify: bc.opts.insecureSkipVerify,
		}
		if token.reresolve != nil {
			cfg.Reresolve = token.reresolve
		}
		return grpcsrc.New(cfg)
	},
}

var githubSourceDef = &sourceDef{
	name:   "github",
	short:  "Poll GitHub for checks, reviews, comments, workflow runs or releases",
	argDoc: "[<owner/name>]",
	target: func(o *sourceOpts) string { return o.repo },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.repo, "repo", "", "repository as owner/name")
		f.StringVar(&o.event, "event", "", `what to watch: `+strings.Join(config.GitHubEvents, ", "))
		f.IntVar(&o.pr, "pr", 0, "pull request (or issue) number, for the per-PR events")
		f.StringVar(&o.workflow, "workflow", "", "restrict workflow-run watching to one workflow name, file or path")
		f.StringVar(&o.transport, "transport", "", `call the API via "gh", via "rest", or "auto" to prefer gh when it is on PATH`)
		f.StringVar(&o.token, "token", "", "credential reference for the rest transport, such as env:GITHUB_TOKEN")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.Event = o.event
		in.PR = o.pr
		in.Workflow = o.workflow
		in.Transport = o.transport
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		_, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		cfg := ghsrc.Config{
			Repo:       c.Repo,
			Event:      ghsrc.Event(c.Event),
			PR:         c.PR,
			Workflow:   c.Workflow,
			Interval:   interval(c),
			Transport:  ghsrc.Transport(c.Transport),
			TokenValue: token.value,
		}
		if token.reresolve != nil {
			cfg.Reresolve = token.reresolve
		}
		return ghsrc.New(cfg)
	},
}

var mcpSourceDef = &sourceDef{
	name:   "mcp",
	short:  "Call a tool on an MCP server on an interval and observe its result",
	argDoc: "[<tool>]",
	target: func(o *sourceOpts) string { return o.tool },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.tool, "tool", "", "tool to call on every tick, such as list_issues")
		f.StringVar(&o.toolArgs, "args", "", `tool arguments as a JSON object, such as '{"team":"ENG"}'`)
		f.StringVar(&o.serverCmd, "server-cmd", "", "command line that starts a local stdio MCP server")
		f.StringVar(&o.url, "url", "", "streamable-http MCP endpoint to call instead of starting a server")
		f.StringVar(&o.configRef, "config-ref", "", "server an agent already has configured, as <file>#<server>")
		f.StringArrayVar(&o.env, "env", nil, "environment entry for a stdio server, as NAME=value (repeatable); a credential must be a reference")
		f.StringArrayVar(&o.headers, "header", nil, "request header for --url, as \"Name: value\" (repeatable)")
		f.StringVar(&o.token, "token", "", "credential reference for --url, such as env:MCP_TOKEN")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.ServerCmd = o.serverCmd
		in.ConfigRef = o.configRef
		in.Args = o.toolArgs
		in.ServerURL = o.url
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		headers, token, err := bc.resolveAuth(c)
		if err != nil {
			return nil, err
		}
		env, err := bc.resolveEnv(c.Env)
		if err != nil {
			return nil, err
		}
		cfg := mcpsrc.Config{
			Tool:       c.Tool,
			Args:       c.Args,
			Headers:    headers,
			TokenValue: token.value,
			Env:        env,
			Interval:   interval(c),
		}
		if token.reresolve != nil {
			cfg.Reresolve = token.reresolve
		}

		switch {
		case c.ConfigRef != "":
			spec, lerr := mcpsrc.LoadConfigRef(c.ConfigRef)
			if lerr != nil {
				return nil, lerr
			}
			cfg.ServerName = spec.Name
			if spec.Stdio() {
				cfg.ServerArgv = append([]string{spec.Command}, spec.Argv...)
				// The file's own env is somebody else's config and
				// may hold literal credentials, so it is merged
				// through the secret store: that registers every
				// value with the redactor, which is what keeps one
				// out of the event stream. An --env of our own wins.
				fromFile, rerr := bc.registerLiterals(spec.Env)
				if rerr != nil {
					return nil, rerr
				}
				cfg.Env = mergeEnv(fromFile, env)
			} else {
				cfg.URL = spec.URL
				fromFile, rerr := bc.registerLiterals(spec.Headers)
				if rerr != nil {
					return nil, rerr
				}
				cfg.Headers = mergeEnv(fromFile, headers)
			}
		case c.ServerCmd != "":
			cfg.ServerCmd = c.ServerCmd
		default:
			cfg.URL = c.URL
		}
		bc.attachStoredLogin(&cfg)
		return mcpsrc.New(cfg)
	},
}

// pgSourceDef registers the two ways to watch a database. The LISTEN form is
// the point of it: a held connection on which every NOTIFY is an observation
// the instant the transaction that sent it commits, with no polling anywhere.
// The query form is the convenience, and composes with the item-streaming
// flags: a result set *is* a list of items.
var pgSourceDef = &sourceDef{
	name:   "pg",
	short:  "Hold a PostgreSQL LISTEN connection, or poll a query",
	argDoc: "[<dsn-reference>]",
	target: func(o *sourceOpts) string { return o.dsn },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.dsn, "dsn", "", "connection string, by reference only, such as env:DATABASE_URL")
		f.StringArrayVar(&o.channels, "listen", nil, "NOTIFY channel to listen on (repeatable); each notification is one observation")
		f.StringVar(&o.query, "query", "", "SQL to run on each --interval instead of listening; its rows are the items")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.DSN = o.dsn
		in.Channels = o.channels
		in.Query = o.query
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		dsn, err := bc.secrets.Resolve(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("dsn %s: %w", c.DSN, err)
		}
		return pgsrc.New(pgsrc.Config{
			DSN:      dsn.Value,
			Channels: c.Channels,
			Query:    c.Query,
			Interval: interval(c),
		})
	},
}

// webhookSourceDef registers the push source that needs no outbound
// connection at all: whatever can POST to it — a GitHub webhook, an
// Alertmanager route, a CI job's curl — becomes a waitable event.
//
// The default address is loopback on a kernel-chosen port, which is the safe
// default for an agent on a laptop: reaching the outside world is a deliberate
// act, spelled 0.0.0.0, not something a copied command line does by accident.
var webhookSourceDef = &sourceDef{
	name:   "webhook",
	short:  "Serve an HTTP listener and observe every POST",
	argDoc: "[<host:port>]",
	target: func(o *sourceOpts) string { return o.listen },
	flags: func(f *pflag.FlagSet, o *sourceOpts) {
		f.StringVar(&o.listen, "listen", webhooksrc.DefaultListen,
			"address to bind; a port of 0 picks a free one and logs it. Binding beyond loopback takes an explicit 0.0.0.0")
		f.StringVar(&o.hookPath, "path", webhooksrc.DefaultPath, "path to accept POSTs on")
		f.StringVar(&o.hmacSecret, "hmac-secret", "", "verify an HMAC-SHA256 body signature against this credential reference, such as env:WEBHOOK_SECRET")
		f.StringVar(&o.hmacHeader, "hmac-header", "", "header carrying that signature (default "+webhooksrc.DefaultHMACHeader+")")
	},
	input: func(o *sourceOpts, in *config.FlagInput) {
		in.Listen = o.listen
		in.Path = o.hookPath
		in.HMACSecret = o.hmacSecret
		in.HMACHeader = o.hmacHeader
	},
	build: func(bc *buildCtx, c config.Condition) (source.Source, error) {
		var secret string
		if c.HMACSecret != "" {
			r, err := bc.secrets.Resolve(c.HMACSecret)
			if err != nil {
				return nil, fmt.Errorf("hmac-secret %s: %w", c.HMACSecret, err)
			}
			secret = r.Value
		}
		return webhooksrc.New(webhooksrc.Config{
			Listen:     c.Listen,
			Path:       c.Path,
			HMACSecret: secret,
			HMACHeader: c.HMACHeader,
			// The bound address, and every rejected request, reach
			// the caller as log events: a source cannot write to
			// the event stream itself, and a kernel-chosen port is
			// useless if nothing says what it was.
			Announce: bc.announce,
		})
	},
}

// mergeEnv overlays override onto base, returning nil when both are empty so
// that an unconfigured source carries no map at all.
func mergeEnv(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// --- the sources command ---------------------------------------------------

// flagDoc describes one flag in the `sources` output.
type flagDoc struct {
	Name    string `json:"name"`
	Usage   string `json:"usage"`
	Default string `json:"default,omitempty"`
}

// sourceDoc is one entry of the `sources` output.
type sourceDoc struct {
	Name  string    `json:"name"`
	Short string    `json:"short"`
	Arg   string    `json:"arg,omitempty"`
	Flags []flagDoc `json:"flags"`
}

// flagDocs walks a flag set into documentation entries, sorted by name, so
// that `sources` has exactly one source of truth: the flags themselves.
func flagDocs(fs *pflag.FlagSet) []flagDoc {
	docs := []flagDoc{}
	fs.VisitAll(func(f *pflag.Flag) {
		d := flagDoc{Name: f.Name, Usage: f.Usage}
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "[]" {
			d.Default = f.DefValue
		}
		docs = append(docs, d)
	})
	sort.Slice(docs, func(i, j int) bool { return docs[i].Name < docs[j].Name })
	return docs
}

func sourceDocs() []sourceDoc {
	out := make([]sourceDoc, 0, len(sourceDefs))
	for _, d := range sourceDefs {
		fs := pflag.NewFlagSet(d.name, pflag.ContinueOnError)
		d.flags(fs, &sourceOpts{})
		out = append(out, sourceDoc{
			Name:  d.name,
			Short: d.short,
			Arg:   strings.Trim(d.argDoc, "[]"),
			Flags: flagDocs(fs),
		})
	}
	return out
}

// sharedFlagDocs documents the flags every source subcommand accepts.
func sharedFlagDocs() []flagDoc {
	fs := pflag.NewFlagSet("shared", pflag.ContinueOnError)
	registerRunFlags(fs, &runFlags{})
	return flagDocs(fs)
}

func newSourcesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sources",
		Short: "List the compiled-in sources and their flags as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			doc := struct {
				Sources     []sourceDoc `json:"sources"`
				SharedFlags []flagDoc   `json:"shared_flags"`
				Matchers    []string    `json:"matchers"`
			}{
				Sources:     sourceDocs(),
				SharedFlags: sharedFlagDocs(),
				Matchers:    append(append([]string{}, config.Matchers...), "status"),
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(doc)
		},
	}
}
