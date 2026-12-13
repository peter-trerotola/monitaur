package main

import (
	"fmt"
	"strings"

	"github.com/spf13/pflag"

	"github.com/peter-trerotola/monitaurus/internal/config"
)

// runFlags is the flag surface shared by `wait` and `watch`: everything that
// is not specific to one source. Durations are kept as the strings the user
// typed so that [config.FlagConfig] parses them and reports a bad value
// against the flag that carried it, rather than pflag rejecting it with a
// message that does not mention monitaurus at all.
type runFlags struct {
	configPath string

	name       string
	timeout    string
	intervalIn string
	debounce   string
	keepalive  string
	maxPayload int64

	count     int
	ack       int
	runID     string
	resumable bool

	any bool
	all bool

	prove string

	items  string
	key    string
	cursor string
	emit   string

	fingerprint    string
	fingerprintCap int

	absent   bool
	minCount int
	window   string
	payload  string

	regex    string
	jq       string
	css      string
	jsonpath string
	glob     string
	status   string
	negate   bool
	extract  []string
}

func registerRunFlags(f *pflag.FlagSet, rf *runFlags) {
	f.StringVarP(&rf.configPath, "config", "c", "", "read conditions from a YAML or JSON configuration file")
	f.StringVar(&rf.name, "name", "", `name the condition in emitted events (default "default")`)

	f.StringVar(&rf.timeout, "timeout", "", "give up after this long (empty waits forever)")
	f.StringVar(&rf.intervalIn, "interval", "", "poll cadence for sources that poll")
	f.StringVar(&rf.debounce, "debounce", "", "hold a match for this long before reporting it")
	f.StringVar(&rf.keepalive, "keepalive", "", "emit a keepalive event on this cadence")
	f.Int64Var(&rf.maxPayload, "max-payload", 0, "cap the bytes of payload carried on an event")

	f.IntVar(&rf.count, "count", 0, "number of matches required before exiting")
	f.IntVar(&rf.ack, "ack", 0, "acknowledge persisted events up to this sequence number")
	f.StringVar(&rf.runID, "run-id", "", "resume the run with this id")
	f.BoolVar(&rf.resumable, "resumable", false, "keep run state on timeout and exit 75")

	f.BoolVar(&rf.any, "any", false, "finish as soon as one condition matches")
	f.BoolVar(&rf.all, "all", false, "finish only once every condition has matched")

	f.StringVar(&rf.prove, "prove", "", "refuse to start unless the matchers match this sample file first")

	registerStreamFlags(f, rf)

	f.BoolVar(&rf.absent, "absent", false, "fire when nothing matches for a whole --window; any match resets it")
	f.IntVar(&rf.minCount, "min-count", 0, "fire only once this many matches land inside one sliding --window")
	f.StringVar(&rf.window, "window", "", "the span --absent and --min-count measure over, such as 90s or 10m")
	f.StringVar(&rf.payload, "payload", "", `how much of an observation a match event carries: "full" (default), "extracted" (only --extract fields) or "none"`)

	f.StringVar(&rf.fingerprint, "fingerprint", "", `count recurrences by this jq expression, or "auto" for the item's key`)
	f.IntVar(&rf.fingerprintCap, "fingerprint-cap", 0, "how many distinct fingerprints to remember (default 10000)")

	registerMatcherFlags(f, rf)
}

// registerStreamFlags adds the item-streaming surface alone. It is separate
// from [registerRunFlags] for the same reason [registerMatcherFlags] is: a
// filter is only proved if the thing proving it splits the payload the way the
// run will, so `match` has to offer these four flags with the same spelling and
// the same help text as the `wait` it is rehearsing for. Declaring them once
// means they cannot drift apart.
func registerStreamFlags(f *pflag.FlagSet, rf *runFlags) {
	f.StringVar(&rf.items, "items", "", "split a polled payload into items with a jq expression, such as '.messages[]'")
	f.StringVar(&rf.key, "key", "", "jq expression giving an item's identity, such as '.id'")
	f.StringVar(&rf.cursor, "cursor", "", "jq expression giving an item's high-water mark, such as '.createdAt'")
	f.StringVar(&rf.emit, "emit", "", `which items to report: "all" (default) or "new"`)
}

// streamFlagNames are the flags [registerStreamFlags] adds, in help order.
// `match` walks the list for the same reason it walks [matcherFlagNames]: to
// tell a caller that mixing -c with one of them describes the stream twice.
var streamFlagNames = []string{"items", "key", "cursor", "emit"}

// registerMatcherFlags adds the matcher surface alone. It is separate from
// [registerRunFlags] so that `match`, which tests a matcher set against a
// captured sample and runs nothing, offers exactly the same flags — spelling,
// repeatability and help text included — as the `wait` it is rehearsing for.
func registerMatcherFlags(f *pflag.FlagSet, rf *runFlags) {
	f.StringVar(&rf.regex, "regex", "", "match the body against a regular expression")
	f.StringVar(&rf.jq, "jq", "", "match the body against a jq expression")
	f.StringVar(&rf.css, "css", "", "match the body against a CSS selector")
	f.StringVar(&rf.jsonpath, "jsonpath", "", "match the body against a JSONPath expression")
	f.StringVar(&rf.glob, "glob", "", "match the observed target against a glob")
	f.StringVar(&rf.status, "status", "", `match a status code, such as "2xx" or "200-204"`)
	f.BoolVar(&rf.negate, "negate", false, "invert the matchers")
	f.StringArrayVar(&rf.extract, "extract", nil, "attach an extracted field, as name=expr (repeatable)")
}

// matcherFlagNames are the flags [registerMatcherFlags] adds, in help order.
// `match` walks the list to tell a caller that mixing -c with matcher flags
// describes two different matcher sets.
var matcherFlagNames = []string{"regex", "jq", "css", "jsonpath", "glob", "status", "negate", "extract"}

// mode resolves --any/--all into the mode string config and the engine use.
// An empty result leaves whatever the document said in place.
func (rf *runFlags) mode() (string, error) {
	switch {
	case rf.any && rf.all:
		return "", fmt.Errorf("--any and --all are mutually exclusive")
	case rf.any:
		return "any", nil
	case rf.all:
		return "all", nil
	}
	return "", nil
}

// parseKV splits a repeatable "Name: value" flag into its halves. The value
// may itself contain colons, which URLs in header values routinely do.
func parseKV(flag, arg string) (string, string, error) {
	k, v, ok := strings.Cut(arg, ":")
	if !ok {
		return "", "", fmt.Errorf("--%s %q: want \"name:value\"", flag, arg)
	}
	k, v = strings.TrimSpace(k), strings.TrimSpace(v)
	if k == "" {
		return "", "", fmt.Errorf("--%s %q: the name must not be empty", flag, arg)
	}
	return k, v, nil
}

func parseKVs(flag string, args []string) (map[string]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(args))
	for _, a := range args {
		k, v, err := parseKV(flag, a)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// parseEnvs splits the repeatable --env flag into the map a condition carries.
// It splits on '=' rather than ':' because an environment value is routinely a
// credential reference — `--env LINEAR_API_KEY=env:LINEAR_API_KEY` — and a
// colon split would cut that in half.
func parseEnvs(args []string) (map[string]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(args))
	for _, a := range args {
		name, value, ok := strings.Cut(a, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("--env %q: want \"NAME=value\"", a)
		}
		out[name] = value
	}
	return out, nil
}

// parseExtracts turns the repeatable --extract flag into the name=expr map a
// condition carries. It reuses the matcher package's parser so that the flag
// and the config file agree on what a name may be.
func parseExtracts(args []string) (map[string]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(args))
	for _, a := range args {
		name, expr, ok := strings.Cut(a, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" || strings.TrimSpace(expr) == "" {
			return nil, fmt.Errorf("--extract %q: want \"name=expression\"", a)
		}
		out[name] = expr
	}
	return out, nil
}

// flagInput assembles the flag-shaped description of the single condition a
// source subcommand invocation describes. The positional argument is an
// alternative spelling of the source's principal flag; the flag wins when
// both are given, because an explicit flag is the less ambiguous of the two.
func flagInput(rf *runFlags, d *sourceDef, so *sourceOpts, args []string) (config.FlagInput, error) {
	target := d.target(so)
	if target == "" && len(args) == 1 {
		target = args[0]
	}
	if len(args) > 1 {
		return config.FlagInput{}, fmt.Errorf("%s accepts at most one positional argument", d.name)
	}

	headers, err := parseKVs("header", so.headers)
	if err != nil {
		return config.FlagInput{}, err
	}
	extract, err := parseExtracts(rf.extract)
	if err != nil {
		return config.FlagInput{}, err
	}
	env, err := parseEnvs(so.env)
	if err != nil {
		return config.FlagInput{}, err
	}
	mode, err := rf.mode()
	if err != nil {
		return config.FlagInput{}, err
	}

	in := config.FlagInput{
		Name:           rf.name,
		Source:         d.name,
		Target:         target,
		Method:         so.method,
		Headers:        headers,
		Send:           so.send,
		Token:          so.token,
		Env:            env,
		Regex:          rf.regex,
		JQ:             rf.jq,
		CSS:            rf.css,
		JSONPath:       rf.jsonpath,
		Glob:           rf.glob,
		Status:         rf.status,
		Negate:         rf.negate,
		Extract:        extract,
		Items:          rf.items,
		Key:            rf.key,
		Cursor:         rf.cursor,
		Emit:           rf.emit,
		Fingerprint:    rf.fingerprint,
		FingerprintCap: rf.fingerprintCap,
		Interval:       rf.intervalIn,
		Timeout:        rf.timeout,
		Debounce:       rf.debounce,
		Keepalive:      rf.keepalive,
		Mode:           mode,
		MaxPayload:     rf.maxPayload,
		Absent:         rf.absent,
		MinCount:       rf.minCount,
		Window:         rf.window,
		Payload:        rf.payload,
	}
	// A field only one source has is routed by that source's own entry,
	// so that a flag another source happens to share the name of — file
	// and grpc both say --mode — never lands on the wrong condition.
	if d.input != nil {
		d.input(so, &in)
	}
	return in, nil
}
