// Package config turns user input — command-line flags and configuration
// files — into the declarative description of a run: a named set of
// conditions plus run-wide defaults.
//
// A document may be written as YAML or as JSON; the two forms decode to
// identical structures, so everything here is described in terms of field
// names rather than a syntax. Decoding is strict: an unrecognised key is an
// error that names the key's full path, because a typo in a condition name or
// a matcher key would otherwise silently change what a run waits for.
//
// This package is the single place allowed to know about both the CLI surface
// and the engine, which is why nothing else may import it.
package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Version is the config schema version this package understands. A document
// may omit it; if it is present it must equal this value.
const Version = 1

// File is the on-disk configuration format: a named set of conditions plus
// run-wide defaults. Fields are additive, like the event schema.
type File struct {
	// Version is the config schema version. Zero means unspecified.
	Version int `yaml:"version" json:"version"`
	// Defaults applies to every condition that does not override it.
	Defaults Defaults `yaml:"defaults" json:"defaults"`
	// Conditions are the declared waits, keyed by name.
	Conditions map[string]Condition `yaml:"conditions" json:"conditions"`
}

// Defaults holds run-wide settings. Every duration is written the way
// [time.ParseDuration] reads it ("10s", "2m30s"); a bare number is read as
// seconds.
type Defaults struct {
	// Mode is "any" or "all": whether a run ends on the first condition
	// that matches or waits for every one. Empty means "all".
	Mode string `yaml:"mode" json:"mode"`
	// Timeout bounds a run. Zero means wait forever.
	Timeout Duration `yaml:"timeout" json:"timeout"`
	// Interval is the default poll interval for sources that poll.
	Interval Duration `yaml:"interval" json:"interval"`
	// Debounce is how long a match must hold before it is reported, so
	// that a file written in two chunks fires once.
	Debounce Duration `yaml:"debounce" json:"debounce"`
	// Keepalive is the idle period after which a streaming source is
	// considered dead and reconnected. Zero disables the check.
	Keepalive Duration `yaml:"keepalive" json:"keepalive"`
	// MaxPayload caps the bytes read from one observation. Zero means the
	// source's own default.
	MaxPayload int64 `yaml:"max_payload" json:"max_payload"`
	// Absent inverts what the run waits for: the condition fires when
	// nothing matched for a whole Window, and any match resets it. It
	// requires a window, and excludes MinCount.
	Absent bool `yaml:"absent" json:"absent"`
	// MinCount fires only once this many matches land inside one sliding
	// Window. Zero leaves rate watching off; it requires a window, and
	// excludes Absent.
	MinCount int `yaml:"min_count" json:"min_count"`
	// Window is the span the two vigilance modes measure over. It means
	// nothing, and is refused, without one of them.
	Window Duration `yaml:"window" json:"window"`
	// Payload selects how much of an observation a match event carries:
	// "full" (the default), "extracted" (only the named extract fields) or
	// "none". It is a security control: see the threat model in
	// SECURITY.md.
	Payload string `yaml:"payload" json:"payload"`
}

// Condition is one declared wait: where to look, and what about it counts as
// done.
//
// A condition names exactly one source in [Condition.Source] and carries only
// the fields that source understands — see [Sources]. Setting a field that
// belongs to a different source kind is an error rather than a silently
// ignored key, since it almost always means the source field was mistyped.
type Condition struct {
	// Source names the source kind: one of [Sources].
	Source string `yaml:"source" json:"source"`

	// URL is the endpoint for the http, sse and ws sources.
	URL string `yaml:"url" json:"url"`
	// Path is the file or directory the file source watches.
	Path string `yaml:"path" json:"path"`
	// Cmd is the command the exec source runs. It may be written as a
	// single string or as a list of arguments.
	Cmd Strings `yaml:"cmd" json:"cmd"`
	// Addr is the host:port the grpc source dials.
	Addr string `yaml:"addr" json:"addr"`
	// Method is the HTTP method for the http source, or the fully
	// qualified method for the grpc source.
	Method string `yaml:"method" json:"method"`
	// Repo is the "owner/name" the github source watches.
	Repo string `yaml:"repo" json:"repo"`
	// ServerCmd is the command line the mcp source runs to start a local
	// stdio MCP server.
	ServerCmd string `yaml:"server_cmd" json:"server_cmd"`
	// ConfigRef points the mcp source at a server an agent already has
	// configured, as "<file>#<server>".
	ConfigRef string `yaml:"config_ref" json:"config_ref"`
	// Tool is the MCP tool the mcp source calls on every tick.
	Tool string `yaml:"tool" json:"tool"`
	// Args is the mcp tool's arguments, as a JSON object.
	Args string `yaml:"args" json:"args"`
	// Env is the environment an mcp stdio server is started with. Values
	// carrying a credential must be references, not literals.
	Env map[string]string `yaml:"env" json:"env"`
	// Headers are request headers for the http, sse, ws and grpc sources.
	// Credential-carrying values must be references, not literals.
	Headers map[string]string `yaml:"headers" json:"headers"`
	// Send is the body to send: an HTTP request body, a WebSocket
	// subscription frame, or a gRPC request message.
	Send string `yaml:"send" json:"send"`
	// Proto is the path to the descriptor the grpc source reflects over.
	Proto string `yaml:"proto" json:"proto"`
	// Reflection asks the grpc source to describe its method from the
	// server's own reflection service instead of a descriptor file.
	// Exactly one of Proto and Reflection is needed.
	Reflection bool `yaml:"reflection" json:"reflection"`
	// Mode selects how the grpc source observes its method: "auto",
	// "stream" or "poll".
	Mode string `yaml:"mode" json:"mode"`
	// Request is the grpc request message, written in protobuf JSON. It is
	// an alternative spelling of Send for the grpc source.
	Request string `yaml:"request" json:"request"`
	// Event is the thing the github source watches: "checks", "review",
	// "comment", "workflow-run" or "release".
	Event string `yaml:"event" json:"event"`
	// PR is the pull request (or issue) number the github source watches.
	// It is required for the per-PR events and must be absent otherwise.
	PR int `yaml:"pr" json:"pr"`
	// Workflow restricts the github source's "workflow-run" event to runs
	// of one workflow, named by its name, file name or path.
	Workflow string `yaml:"workflow" json:"workflow"`
	// Transport selects how the github source calls the API: "auto", "gh"
	// or "rest".
	Transport string `yaml:"transport" json:"transport"`
	// PingInterval is how often the ws source pings for liveness. Zero
	// means the source's own default; a negative value disables pinging.
	PingInterval Duration `yaml:"ping_interval" json:"ping_interval"`
	// DSN is the PostgreSQL connection string the pg source dials. It
	// carries a password, so it must be a credential reference such as
	// "env:DATABASE_URL" rather than a literal.
	DSN string `yaml:"dsn" json:"dsn"`
	// Channels are the NOTIFY channels the pg source LISTENs on. It may be
	// written as a single string or as a list.
	Channels Strings `yaml:"channels" json:"channels"`
	// Query is the SQL the pg source runs each interval instead of
	// listening. Its rows are the items of one observation.
	Query string `yaml:"query" json:"query"`
	// Listen is the host:port the webhook source binds. A port of 0 asks
	// the kernel for a free one, which is reported as a log event.
	Listen string `yaml:"listen" json:"listen"`
	// HMACSecret is the shared secret the webhook source verifies a
	// request signature with. Like every credential it must be a
	// reference, not a literal.
	HMACSecret string `yaml:"hmac_secret" json:"hmac_secret"`
	// HMACHeader is the header carrying that signature. Empty means the
	// GitHub spelling, X-Hub-Signature-256.
	HMACHeader string `yaml:"hmac_header" json:"hmac_header"`
	// Token is the credential this source authenticates with. It must be a
	// credential reference or a template, never a literal secret.
	Token string `yaml:"token" json:"token"`

	// Regex matches the observation body against a regular expression.
	Regex string `yaml:"regex" json:"regex"`
	// JQ matches the body against a jq expression that must yield true.
	JQ string `yaml:"jq" json:"jq"`
	// CSS matches the body against a CSS selector that must select a node.
	CSS string `yaml:"css" json:"css"`
	// JSONPath matches the body against a JSONPath expression.
	JSONPath string `yaml:"jsonpath" json:"jsonpath"`
	// Glob matches an observed path against a glob pattern.
	Glob string `yaml:"glob" json:"glob"`
	// Status matches an HTTP status: "200", "2xx", or "200-204".
	Status string `yaml:"status" json:"status"`
	// Negate inverts the verdict of the matchers above.
	Negate bool `yaml:"negate" json:"negate"`
	// Extract names capture expressions whose results are attached to the
	// emitted event, keyed by the name to attach them under.
	Extract map[string]string `yaml:"extract" json:"extract"`

	// Items is a jq expression splitting one observation's payload into
	// the items worth matching separately, such as ".messages[]". Empty
	// means the whole payload is one item.
	Items string `yaml:"items" json:"items"`
	// Key is a jq expression giving an item's identity, such as ".id".
	// Empty means the item's own content identifies it.
	Key string `yaml:"key" json:"key"`
	// Cursor is a jq expression giving an item's orderable high-water
	// mark, such as ".createdAt". It is what bounds the state a long
	// watch keeps.
	Cursor string `yaml:"cursor" json:"cursor"`
	// Emit selects which items are reported: "all", the default and the
	// behaviour of every earlier release, or "new", which baselines on the
	// first poll and then reports only items it has not seen.
	Emit string `yaml:"emit" json:"emit"`
	// Fingerprint turns on recurrence counting, by naming the jq
	// expression occurrences are counted by — or the word "auto", which
	// counts by the item's key. Empty leaves counting off.
	Fingerprint string `yaml:"fingerprint" json:"fingerprint"`
	// FingerprintCap bounds how many distinct fingerprints are
	// remembered. Zero means the engine's default.
	FingerprintCap int `yaml:"fingerprint_cap" json:"fingerprint_cap"`

	// Interval overrides [Defaults.Interval] for this condition.
	Interval Duration `yaml:"interval" json:"interval"`
	// Timeout overrides [Defaults.Timeout] for this condition.
	Timeout Duration `yaml:"timeout" json:"timeout"`
}

// Sources lists the source kinds a condition may name, in a stable order so
// that error messages read the same every time.
var Sources = []string{"http", "file", "exec", "sse", "ws", "grpc", "mcp", "github", "pg", "webhook"}

// Matchers lists the body matcher fields, in a stable order. At most one may
// be set on a condition; [Condition.Status] is not in this list because it
// examines response metadata and so may accompany any of them.
var Matchers = []string{"regex", "jq", "css", "jsonpath", "glob"}

// spec describes what one source kind requires and accepts.
type spec struct {
	// require are the fields that must be set.
	require []string
	// accept are the additional source fields that may be set.
	accept []string
	// matchers are the body matchers that make sense for this source.
	matchers []string
	// discrete reports whether an observation is itself the event, so
	// that a matcher is optional: a file changed, a stream delivered a
	// frame.
	discrete bool
	// streams reports whether the item-streaming fields apply even though
	// the source is discrete. Exactly one source needs this: pg both
	// pushes (a NOTIFY is the event) and polls (a query's rows are items),
	// and the fields belong to the second mode.
	streams bool
}

// specs is the per-source field contract. Beyond what is listed here every
// source also accepts "negate", "extract", "interval" and "timeout".
var specs = map[string]spec{
	"http":    {require: []string{"url"}, accept: []string{"method", "headers", "send", "token"}, matchers: []string{"regex", "jq", "css", "jsonpath"}},
	"file":    {require: []string{"path"}, matchers: []string{"regex", "jq", "jsonpath", "glob"}, discrete: true},
	"exec":    {require: []string{"cmd"}, matchers: []string{"regex", "jq", "jsonpath"}},
	"sse":     {require: []string{"url"}, accept: []string{"headers", "token"}, matchers: []string{"regex", "jq", "jsonpath"}, discrete: true},
	"ws":      {require: []string{"url"}, accept: []string{"headers", "send", "token", "ping_interval"}, matchers: []string{"regex", "jq", "jsonpath"}, discrete: true},
	"grpc":    {require: []string{"addr", "method"}, accept: []string{"send", "request", "proto", "reflection", "mode", "token"}, matchers: []string{"regex", "jq", "jsonpath"}},
	"mcp":     {require: []string{"tool"}, accept: []string{"server_cmd", "url", "config_ref", "args", "env", "headers", "token"}, matchers: []string{"regex", "jq", "jsonpath"}},
	"github":  {require: []string{"repo"}, accept: []string{"event", "pr", "workflow", "transport", "token"}, matchers: []string{"regex", "jq", "jsonpath"}, discrete: true},
	"pg":      {require: []string{"dsn"}, accept: []string{"channels", "query"}, matchers: []string{"regex", "jq", "jsonpath"}, discrete: true, streams: true},
	"webhook": {require: []string{"listen"}, accept: []string{"path", "hmac_secret", "hmac_header"}, matchers: []string{"regex", "jq", "jsonpath"}, discrete: true},
}

// streamFields are the item-streaming fields. They belong to every source
// that *polls* — one that re-reads the same snapshot every tick, and so can
// restate an item it already delivered. A discrete source has no use for them:
// its observation is already the event.
var streamFields = []string{"items", "key", "cursor", "emit", "fingerprint", "fingerprint_cap"}

// PayloadModes are the values [Defaults.Payload] may take, mirroring the
// engine's own modes. Empty means the first of them.
var PayloadModes = []string{"full", "extracted", "none"}

// EmitModes are the values [Condition.Emit] may take, mirroring the engine's
// own modes. Empty means the first of them.
var EmitModes = []string{"all", "new"}

// FingerprintAuto is the value of [Condition.Fingerprint] that asks for the
// default basis — the item's key — rather than naming an expression.
const FingerprintAuto = "auto"

// GRPCModes are the values [Condition.Mode] may take, mirroring grpcsrc's own
// modes. Empty means the first of them.
var GRPCModes = []string{"auto", "stream", "poll"}

// GitHubEvents are the values [Condition.Event] may take, mirroring ghsrc's
// own events.
var GitHubEvents = []string{"checks", "review", "comment", "workflow-run", "release"}

// GitHubTransports are the values [Condition.Transport] may take, mirroring
// ghsrc's own transports. Empty means the first of them.
var GitHubTransports = []string{"auto", "gh", "rest"}

// checkOneOf records an error when value is not one of want. The lists above
// duplicate the source packages' constants on purpose: config must not import
// a source, and a stale list is caught by a test that compares the two.
func checkOneOf(path, value string, want []string, errs *ErrorList) {
	for _, w := range want {
		if value == w {
			return
		}
	}
	errs.addf(path, "want one of %s, got %q", strings.Join(want, ", "), value)
}

// statusSources are the sources whose observations carry an HTTP status, and
// so may use the "status" matcher.
var statusSources = map[string]bool{"http": true, "github": true}

// Duration is a [time.Duration] that reads and writes as a duration string.
//
// encoding/json has no duration syntax and yaml.v3's differs from it, so both
// forms go through [time.ParseDuration] here. That is what makes a YAML
// document and its JSON translation decode to the same struct.
type Duration time.Duration

// Duration returns d as a [time.Duration].
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// String implements [fmt.Stringer].
func (d Duration) String() string { return time.Duration(d).String() }

// parseDuration reads a duration from the text a document carried. A bare
// number is read as seconds, which is what someone writing "interval: 5"
// means.
func parseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return Duration(float64(time.Second) * n), nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: want a value like \"30s\", \"5m\" or \"1h30m\"", s)
	}
	return Duration(v), nil
}

// UnmarshalYAML implements [yaml.Unmarshaler].
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("want a duration string, got %s", kindName(node.Kind))
	}
	v, err := parseDuration(node.Value)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// UnmarshalJSON implements [json.Unmarshaler].
func (d *Duration) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		v, err := parseDuration(s)
		if err != nil {
			return err
		}
		*d = v
		return nil
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("want a duration string, got %s", string(raw))
	}
	*d = Duration(float64(time.Second) * n)
	return nil
}

// MarshalYAML implements [yaml.Marshaler].
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// MarshalJSON implements [json.Marshaler].
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Strings is a list of strings that may also be written as a single string,
// so that a command reads as either `cmd: make build` or
// `cmd: [make, build]`.
type Strings []string

// UnmarshalYAML implements [yaml.Unmarshaler].
func (s *Strings) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Value == "" || node.Tag == "!!null" {
			*s = nil
			return nil
		}
		*s = Strings{node.Value}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*s = list
		return nil
	default:
		return fmt.Errorf("want a string or a list of strings, got %s", kindName(node.Kind))
	}
}

// UnmarshalJSON implements [json.Unmarshaler].
func (s *Strings) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		*s = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if one == "" {
			*s = nil
		} else {
			*s = Strings{one}
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("want a string or a list of strings, got %s", string(raw))
	}
	*s = list
	return nil
}

func kindName(k yaml.Kind) string {
	switch k {
	case yaml.DocumentNode:
		return "a document"
	case yaml.SequenceNode:
		return "a list"
	case yaml.MappingNode:
		return "a mapping"
	case yaml.AliasNode:
		return "an alias"
	default:
		return "a scalar"
	}
}

// Format is a configuration file syntax.
type Format int

// The supported syntaxes. [FormatAuto] asks for detection from the file name,
// then from the content.
const (
	FormatAuto Format = iota
	FormatYAML
	FormatJSON
)

// String implements [fmt.Stringer].
func (f Format) String() string {
	switch f {
	case FormatYAML:
		return "yaml"
	case FormatJSON:
		return "json"
	default:
		return "auto"
	}
}

// Error is one problem with one place in a configuration document. Path is
// the dotted path to the offending field, such as
// "conditions.ci-green.interval".
type Error struct {
	// Path is the dotted field path, empty for a document-wide problem.
	Path string
	// Msg says what is wrong, in terms the author can act on.
	Msg string
}

// Error implements error.
func (e *Error) Error() string {
	if e.Path == "" {
		return e.Msg
	}
	return e.Path + ": " + e.Msg
}

// ErrorList is every problem found in one document, in sorted path order.
// Reporting all of them at once means fixing a config is one pass, not one
// round trip per typo.
type ErrorList []*Error

// Error implements error.
func (l ErrorList) Error() string {
	switch len(l) {
	case 0:
		return "no error"
	case 1:
		return l[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d problems in config:", len(l))
	for _, e := range l {
		b.WriteString("\n  ")
		b.WriteString(e.Error())
	}
	return b.String()
}

// err returns the list as an error, nil when it is empty, so that callers
// never return a non-nil error holding an empty list.
func (l ErrorList) err() error {
	if len(l) == 0 {
		return nil
	}
	return l
}

func (l *ErrorList) addf(path, format string, args ...any) {
	*l = append(*l, &Error{Path: path, Msg: fmt.Sprintf(format, args...)})
}

// sortByPath orders the list by field path, so that two runs over the same
// document report the same thing — map iteration order would not.
func (l ErrorList) sortByPath() {
	sort.SliceStable(l, func(i, j int) bool {
		if l[i].Path != l[j].Path {
			return l[i].Path < l[j].Path
		}
		return l[i].Msg < l[j].Msg
	})
}

// Load reads, parses and validates the configuration file at path. The syntax
// is taken from the file extension where there is one, and sniffed from the
// content otherwise.
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	f, err := ParseFile(path, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// ParseFile parses a document whose file name is known, using the extension
// to pick the syntax.
func ParseFile(name string, raw []byte) (*File, error) {
	return ParseAs(raw, formatForName(name))
}

// Parse parses a document of unknown syntax, detecting YAML or JSON from the
// content.
func Parse(raw []byte) (*File, error) { return ParseAs(raw, FormatAuto) }

// ParseAs parses a document in the given syntax, rejecting unknown fields and
// then validating the result. On success every condition has its effective
// interval and timeout filled in from [File.Defaults].
func ParseAs(raw []byte, format Format) (*File, error) {
	if format == FormatAuto {
		format = sniff(raw)
	}

	// The document is read twice: once as a plain tree to check its keys
	// against the schema, and once into File. Checking the tree rather
	// than relying on each decoder's strict mode is what keeps the YAML
	// and JSON forms reporting the same paths in the same words.
	tree, err := decodeTree(raw, format)
	if err != nil {
		return nil, err
	}

	var errs ErrorList
	checkKeys(tree, reflect.TypeOf(File{}), "", &errs)
	errs.sortByPath()
	if err := errs.err(); err != nil {
		return nil, err
	}

	f, err := decodeFile(raw, format)
	if err != nil {
		return nil, err
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	f.ApplyDefaults()
	return f, nil
}

func formatForName(name string) Format {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json":
		return FormatJSON
	case ".yaml", ".yml":
		return FormatYAML
	default:
		return FormatAuto
	}
}

// sniff guesses the syntax from the first meaningful line. JSON is a subset
// of YAML, so guessing YAML for a JSON document would still parse — but the
// JSON decoder's messages are better for JSON, so it is worth asking.
func sniff(raw []byte) Format {
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			return FormatJSON
		}
		return FormatYAML
	}
	return FormatYAML
}

func blank(raw []byte) bool { return strings.TrimSpace(string(raw)) == "" }

func decodeTree(raw []byte, format Format) (any, error) {
	var tree any
	if format == FormatJSON {
		if blank(raw) {
			return nil, nil
		}
		if err := json.Unmarshal(raw, &tree); err != nil {
			return nil, fmt.Errorf("parse json config: %w", err)
		}
		return tree, nil
	}
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, fmt.Errorf("parse yaml config: %w", err)
	}
	return tree, nil
}

func decodeFile(raw []byte, format Format) (*File, error) {
	var f File
	if format == FormatJSON {
		if blank(raw) {
			return &f, nil
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("parse json config: %w", err)
		}
		return &f, nil
	}
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse yaml config: %w", err)
	}
	return &f, nil
}

// checkKeys walks a decoded document against the shape of t and records every
// key that has nowhere to go, naming its full path.
func checkKeys(node any, t reflect.Type, path string, errs *ErrorList) {
	if node == nil {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := node.(map[string]any)
		if !ok {
			errs.addf(path, "want a mapping, got %s", treeKind(node))
			return
		}
		fields := yamlFields(t)
		for _, key := range sortedKeys(m) {
			ft, known := fields[key]
			if !known {
				errs.addf(join(path, key), "unknown field; %s accepts %s",
					describe(t), strings.Join(sortedNames(fields), ", "))
				continue
			}
			checkKeys(m[key], ft, join(path, key), errs)
		}
	case reflect.Map:
		m, ok := node.(map[string]any)
		if !ok {
			errs.addf(path, "want a mapping, got %s", treeKind(node))
			return
		}
		if t.Elem().Kind() != reflect.Struct {
			return // map[string]string and friends: any key is legal
		}
		for _, key := range sortedKeys(m) {
			checkKeys(m[key], t.Elem(), join(path, key), errs)
		}
	default:
		// A duration is checked here rather than left to its
		// unmarshaller, which has no idea which field it is decoding:
		// "invalid duration" is only actionable with the path in
		// front of it.
		if t == durationType {
			checkDurationNode(node, path, errs)
		}
	}
}

var durationType = reflect.TypeOf(Duration(0))

// checkDurationNode validates one duration scalar from the generic tree. The
// two decoders hand over different Go types for the same document — a YAML
// "10s" is a string, a JSON 10 is a float64 — so everything is normalised
// back to text and read by the one parser.
func checkDurationNode(node any, path string, errs *ErrorList) {
	var text string
	switch v := node.(type) {
	case string:
		text = v
	case int:
		text = strconv.Itoa(v)
	case int64:
		text = strconv.FormatInt(v, 10)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		errs.addf(path, "want a duration like \"30s\", got %t", v)
		return
	default:
		errs.addf(path, "want a duration like \"30s\", got %s", treeKind(node))
		return
	}
	if _, err := parseDuration(text); err != nil {
		errs.addf(path, "%v", err)
	}
}

// yamlFields maps a struct's yaml key names to their field types. Duration
// and Strings come back as a named integer and a slice, which the kind switch
// in checkKeys already treats as leaves.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	out := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]any) []string { return sortedNames(m) }

func describe(t reflect.Type) string {
	switch t.Name() {
	case "File":
		return "a config document"
	case "Defaults":
		return "defaults"
	case "Condition":
		return "a condition"
	default:
		return t.Name()
	}
}

func treeKind(node any) string {
	switch node.(type) {
	case map[string]any:
		return "a mapping"
	case []any:
		return "a list"
	default:
		return "a scalar"
	}
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// conditionFields is every yaml key a Condition declares, computed once.
var conditionFields = sortedNames(yamlFields(reflect.TypeOf(Condition{})))

// Validate reports every rule the document breaks. It does not modify the
// document; see [File.ApplyDefaults].
func (f *File) Validate() error {
	var errs ErrorList

	if f.Version != 0 && f.Version != Version {
		errs.addf("version", "unsupported config version %d; this build understands %d", f.Version, Version)
	}
	switch f.Defaults.Mode {
	case "", "any", "all":
	default:
		errs.addf("defaults.mode", "want \"any\" or \"all\", got %q", f.Defaults.Mode)
	}
	for _, d := range []struct {
		name string
		val  Duration
	}{
		{"defaults.timeout", f.Defaults.Timeout},
		{"defaults.interval", f.Defaults.Interval},
		{"defaults.debounce", f.Defaults.Debounce},
		{"defaults.keepalive", f.Defaults.Keepalive},
		{"defaults.window", f.Defaults.Window},
	} {
		if d.val < 0 {
			errs.addf(d.name, "must not be negative, got %s", d.val)
		}
	}
	if f.Defaults.MaxPayload < 0 {
		errs.addf("defaults.max_payload", "must not be negative, got %d", f.Defaults.MaxPayload)
	}
	if f.Defaults.Payload != "" {
		checkOneOf("defaults.payload", f.Defaults.Payload, PayloadModes, &errs)
	}
	f.Defaults.validateVigilance(&errs)
	if len(f.Conditions) == 0 {
		errs.addf("conditions", "a config must declare at least one condition")
	}

	for _, name := range sortedNames(f.Conditions) {
		f.Conditions[name].validate(join("conditions", name), name, &errs)
	}

	errs.sortByPath()
	return errs.err()
}

// validateVigilance checks the two window modes against each other, in the
// same words the engine uses: a document that cannot be run must fail `check`
// rather than fail three minutes into a wait.
func (d Defaults) validateVigilance(errs *ErrorList) {
	if d.MinCount < 0 {
		errs.addf("defaults.min_count", "must not be negative, got %d", d.MinCount)
	}
	switch {
	case d.Absent && d.MinCount > 0:
		errs.addf("defaults", "absent and min_count are opposite readings of the same window; "+
			"use absent to wait for silence or min_count to wait for a rate, not both")
	case d.Absent && d.Window <= 0:
		errs.addf("defaults.window", "absent needs a window to be absent for")
	case d.MinCount > 0 && d.Window <= 0:
		errs.addf("defaults.window", "min_count needs a window to count within")
	case d.Window > 0 && !d.Absent && d.MinCount == 0:
		errs.addf("defaults.window", "a window describes either an absence or a minimum count; "+
			"set absent or min_count alongside it")
	}
}

// set reports which of a condition's optional fields are filled in.
func (c Condition) set() map[string]bool {
	return map[string]bool{
		"url":     c.URL != "",
		"path":    c.Path != "",
		"cmd":     len(c.Cmd) > 0,
		"addr":    c.Addr != "",
		"method":  c.Method != "",
		"repo":    c.Repo != "",
		"headers": len(c.Headers) > 0,
		"send":    c.Send != "",
		"proto":   c.Proto != "",

		"reflection":    c.Reflection,
		"mode":          c.Mode != "",
		"request":       c.Request != "",
		"event":         c.Event != "",
		"pr":            c.PR != 0,
		"workflow":      c.Workflow != "",
		"transport":     c.Transport != "",
		"ping_interval": c.PingInterval != 0,
		"server_cmd":    c.ServerCmd != "",
		"config_ref":    c.ConfigRef != "",
		"tool":          c.Tool != "",
		"args":          c.Args != "",
		"env":           len(c.Env) > 0,

		"items":           c.Items != "",
		"key":             c.Key != "",
		"cursor":          c.Cursor != "",
		"emit":            c.Emit != "",
		"fingerprint":     c.Fingerprint != "",
		"fingerprint_cap": c.FingerprintCap != 0,

		"dsn":         c.DSN != "",
		"channels":    len(c.Channels) > 0,
		"query":       c.Query != "",
		"listen":      c.Listen != "",
		"hmac_secret": c.HMACSecret != "",
		"hmac_header": c.HMACHeader != "",

		"token":    c.Token != "",
		"regex":    c.Regex != "",
		"jq":       c.JQ != "",
		"css":      c.CSS != "",
		"jsonpath": c.JSONPath != "",
		"glob":     c.Glob != "",
		"status":   c.Status != "",
	}
}

// streamField returns one item-streaming field by its document key.
func (c Condition) streamField(name string) string {
	switch name {
	case "items":
		return c.Items
	case "key":
		return c.Key
	case "cursor":
		return c.Cursor
	case "emit":
		return c.Emit
	case "fingerprint":
		return c.Fingerprint
	default:
		return ""
	}
}

func (c Condition) matcher(name string) string {
	switch name {
	case "regex":
		return c.Regex
	case "jq":
		return c.JQ
	case "css":
		return c.CSS
	case "jsonpath":
		return c.JSONPath
	case "glob":
		return c.Glob
	default:
		return ""
	}
}

// nameOK is the condition-name rule: a name appears in event output and in
// shell-visible reporting, so it keeps an identifier-ish shape.
func nameOK(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case (r == '-' || r == '_' || r == '.') && i > 0:
		default:
			return false
		}
	}
	return true
}

func (c Condition) validate(path, name string, errs *ErrorList) {
	if !nameOK(name) {
		errs.addf(path, "invalid condition name %q: use letters, digits, '-', '_' and '.', starting with a letter or digit", name)
	}

	if c.Source == "" {
		errs.addf(join(path, "source"), "every condition needs a source; one of %s", strings.Join(Sources, ", "))
		return
	}
	sp, ok := specs[c.Source]
	if !ok {
		errs.addf(join(path, "source"), "unknown source %q; want one of %s", c.Source, strings.Join(Sources, ", "))
		return
	}

	set := c.set()

	// Exactly one source per condition: the declared kind, and no field
	// belonging to a different kind.
	allowed := map[string]bool{}
	for _, k := range sp.require {
		allowed[k] = true
	}
	for _, k := range sp.accept {
		allowed[k] = true
	}
	for _, k := range sp.matchers {
		allowed[k] = true
	}
	if statusSources[c.Source] {
		allowed["status"] = true
	}
	if !sp.discrete || sp.streams {
		for _, k := range streamFields {
			allowed[k] = true
		}
	}
	for _, k := range sp.require {
		if !set[k] {
			errs.addf(join(path, k), "source %q requires %s", c.Source, k)
		}
	}
	for _, k := range conditionFields {
		if set[k] && !allowed[k] {
			errs.addf(join(path, k), "%s is not a field of source %q; %s accepts %s",
				k, c.Source, c.Source, strings.Join(sourceFields(c.Source), ", "))
		}
	}

	// Matcher combinations.
	var chosen []string
	for _, m := range Matchers {
		if set[m] && allowed[m] {
			chosen = append(chosen, m)
		}
	}
	if len(chosen) > 1 {
		errs.addf(path, "a condition may use only one of %s, got %s",
			strings.Join(Matchers, ", "), strings.Join(chosen, " and "))
	}
	// A matcher is how a polling source's snapshot becomes an event. So is
	// emit: new — the item being new is itself the event — which is why it
	// excuses the requirement exactly as a discrete source does.
	if len(chosen) == 0 && !set["status"] && !sp.discrete && c.Emit != "new" {
		errs.addf(path, "source %q needs a matcher (one of %s) or emit: new, which reports every item it has not seen before",
			c.Source, strings.Join(sp.matchers, ", "))
	}
	if c.Negate && len(chosen) == 0 && !set["status"] {
		errs.addf(join(path, "negate"), "negate inverts a matcher, but this condition has none")
	}
	if len(c.Extract) > 0 && len(chosen) == 0 && !sp.discrete && c.Emit != "new" {
		errs.addf(join(path, "extract"), "extract reads from a matcher, but this condition has none")
	}
	for _, k := range sortedNames(c.Extract) {
		if k == "" {
			errs.addf(join(path, "extract"), "extract names must not be empty")
			continue
		}
		if strings.TrimSpace(c.Extract[k]) == "" {
			errs.addf(join(join(path, "extract"), k), "extract expression must not be empty")
		}
	}
	for _, m := range chosen {
		if strings.TrimSpace(c.matcher(m)) == "" {
			errs.addf(join(path, m), "matcher must not be blank")
		}
	}
	if set["status"] {
		if err := checkStatus(c.Status); err != nil {
			errs.addf(join(path, "status"), "%v", err)
		}
	}

	// Enumerated source fields. A misspelled "relase" would otherwise only
	// be caught by the source constructor, which cannot name the path.
	if set["mode"] && allowed["mode"] {
		checkOneOf(join(path, "mode"), c.Mode, GRPCModes, errs)
	}
	if set["event"] && allowed["event"] {
		checkOneOf(join(path, "event"), c.Event, GitHubEvents, errs)
	}
	if set["transport"] && allowed["transport"] {
		checkOneOf(join(path, "transport"), c.Transport, GitHubTransports, errs)
	}
	if set["emit"] && allowed["emit"] {
		checkOneOf(join(path, "emit"), c.Emit, EmitModes, errs)
	}
	if set["fingerprint"] && allowed["fingerprint"] && strings.TrimSpace(c.Fingerprint) == "" {
		errs.addf(join(path, "fingerprint"), "must not be blank; it is a jq expression, or %q to count by the item's key", FingerprintAuto)
	}
	if c.FingerprintCap < 0 {
		errs.addf(join(path, "fingerprint_cap"), "must not be negative, got %d", c.FingerprintCap)
	}
	if set["fingerprint_cap"] && !set["fingerprint"] {
		errs.addf(join(path, "fingerprint_cap"), "fingerprint_cap bounds recurrence counting, which this condition does not turn on; add fingerprint")
	}
	for _, k := range streamFields {
		if k == "emit" || k == "fingerprint" || k == "fingerprint_cap" || !set[k] || !allowed[k] {
			continue
		}
		if strings.TrimSpace(c.streamField(k)) == "" {
			errs.addf(join(path, k), "%s must not be blank; it is a jq expression", k)
		}
	}
	if c.PR < 0 {
		errs.addf(join(path, "pr"), "must be a positive pull request number, got %d", c.PR)
	}

	switch c.Source {
	case "mcp":
		c.validateMCP(path, set, errs)
	case "pg":
		c.validatePG(path, set, errs)
	case "webhook":
		c.validateWebhook(path, set, errs)
	}

	if c.Interval < 0 {
		errs.addf(join(path, "interval"), "must not be negative, got %s", c.Interval)
	}
	if c.Timeout < 0 {
		errs.addf(join(path, "timeout"), "must not be negative, got %s", c.Timeout)
	}

	// Credentials.
	if set["token"] {
		checkCredential(join(path, "token"), c.Token, errs)
	}
	for _, h := range sortedNames(c.Headers) {
		hp := join(join(path, "headers"), h)
		v := c.Headers[h]
		if credentialHeader(h) {
			checkCredential(hp, v, errs)
			continue
		}
		if hit, ok := looksLikeSecret(v); ok {
			errs.addf(hp, "%s", secretError(hit))
		}
	}
	if set["send"] {
		if hit, ok := looksLikeSecret(c.Send); ok {
			errs.addf(join(path, "send"), "%s", secretError(hit))
		}
	}
	for i, arg := range c.Cmd {
		if hit, ok := looksLikeSecret(arg); ok {
			errs.addf(fmt.Sprintf("%s.cmd[%d]", path, i), "%s", secretError(hit))
		}
	}
	// An --env value is a credential position as surely as a token is: an
	// MCP server is nearly always authenticated by one, and the whole
	// point of the reference schemes is that the value never lives in a
	// file or a process listing.
	for _, name := range sortedNames(c.Env) {
		ep := join(join(path, "env"), name)
		v := c.Env[name]
		if credentialEnvName(name) {
			checkCredential(ep, v, errs)
			continue
		}
		if hit, ok := looksLikeSecret(v); ok {
			errs.addf(ep, "%s", secretError(hit))
		}
	}
}

// validateMCP checks the rules only the mcp source has: exactly one way to
// reach a server, and arguments that are a JSON object.
func (c Condition) validateMCP(path string, set map[string]bool, errs *ErrorList) {
	var named []string
	for _, k := range []string{"server_cmd", "url", "config_ref"} {
		if set[k] {
			named = append(named, k)
		}
	}
	switch len(named) {
	case 0:
		errs.addf(path, "source \"mcp\" needs a server: one of server_cmd, url or config_ref")
	case 1:
	default:
		errs.addf(path, "a condition may name only one of server_cmd, url and config_ref, got %s",
			strings.Join(named, " and "))
	}

	if set["config_ref"] && !strings.Contains(c.ConfigRef, "#") {
		errs.addf(join(path, "config_ref"), "want \"<file>#<server>\", such as \"~/.claude.json#linear\", got %q", c.ConfigRef)
	}
	if set["args"] {
		var obj map[string]any
		if err := json.Unmarshal([]byte(c.Args), &obj); err != nil {
			errs.addf(join(path, "args"), "want a JSON object of tool arguments, such as '{\"team\":\"ENG\"}': %v", err)
		}
	}
	if set["env"] && set["url"] {
		errs.addf(join(path, "env"), "env configures a local server's process, which a url has none of")
	}
	for _, name := range sortedNames(c.Env) {
		if name == "" {
			errs.addf(join(path, "env"), "environment variable names must not be empty")
		}
	}
}

// validatePG checks the rules only the pg source has: a connection string
// that is a reference rather than a password in a file, and exactly one of the
// two ways to observe a database.
func (c Condition) validatePG(path string, set map[string]bool, errs *ErrorList) {
	if set["dsn"] && !IsCredentialRef(c.DSN) {
		// A DSN is a credential, not a field that merely might hold
		// one: "postgres://user:pw@host/db" *is* a password. So it is
		// held to a stricter rule than a token, which may also be a
		// template — only a reference will do, because a reference is
		// the one form that never reaches a config file, a shell
		// history or a process listing.
		errs.addf(join(path, "dsn"), "source \"pg\" takes its connection string by reference only (%s), "+
			"such as env:DATABASE_URL: a DSN carries a password", strings.Join(credentialSchemes, " "))
	}
	switch {
	case set["channels"] && set["query"]:
		errs.addf(path, "source \"pg\" either listens or polls: use channels for LISTEN/NOTIFY "+
			"or query for a polled statement, not both")
	case !set["channels"] && !set["query"]:
		errs.addf(path, "source \"pg\" needs something to observe: channels to LISTEN on, or a query to poll")
	}
	for i, ch := range c.Channels {
		if strings.TrimSpace(ch) == "" {
			errs.addf(fmt.Sprintf("%s.channels[%d]", path, i), "a channel name must not be blank")
		}
	}
	if set["query"] && strings.TrimSpace(c.Query) == "" {
		errs.addf(join(path, "query"), "must not be blank; it is the SQL polled on each interval")
	}
}

// validateWebhook checks the rules only the webhook source has: a signature
// header means nothing without a secret, and a secret is a reference.
func (c Condition) validateWebhook(path string, set map[string]bool, errs *ErrorList) {
	if set["hmac_secret"] {
		checkCredential(join(path, "hmac_secret"), c.HMACSecret, errs)
	}
	if set["hmac_header"] && !set["hmac_secret"] {
		errs.addf(join(path, "hmac_header"), "hmac_header names the header a signature arrives in, "+
			"which is only checked when hmac_secret says what to check it against")
	}
	if set["path"] && !strings.HasPrefix(c.Path, "/") {
		errs.addf(join(path, "path"), "must begin with \"/\", got %q", c.Path)
	}
}

// credentialEnvName reports whether an environment variable name carries a
// credential, and so must not hold a literal. It is the same judgement
// [credentialHeader] makes, over the names MCP servers actually use.
func credentialEnvName(name string) bool {
	n := strings.ToLower(name)
	for _, hint := range []string{"token", "secret", "password", "passwd", "apikey", "api_key", "api-key", "_key", "key_", "auth", "credential", "signature", "pat"} {
		if strings.Contains(n, hint) {
			return true
		}
	}
	return false
}

// sourceFields lists every field a source kind accepts, for an error message
// that tells the author what they could have written instead.
func sourceFields(source string) []string {
	sp := specs[source]
	seen := map[string]bool{}
	add := func(keys ...string) {
		for _, k := range keys {
			seen[k] = true
		}
	}
	add(sp.require...)
	add(sp.accept...)
	add(sp.matchers...)
	if statusSources[source] {
		add("status")
	}
	if !sp.discrete || sp.streams {
		add(streamFields...)
	}
	add("negate", "extract", "interval", "timeout")
	return sortedNames(seen)
}

// checkStatus accepts "200", "2xx" and "200-204", the three shapes an author
// reaches for.
func checkStatus(s string) error {
	want := fmt.Errorf("want an HTTP status like \"200\", \"2xx\" or \"200-204\", got %q", s)
	code := func(t string) error {
		n, err := strconv.Atoi(t)
		if err != nil || n < 100 || n > 599 {
			return want
		}
		return nil
	}
	switch {
	case strings.HasSuffix(strings.ToLower(s), "xx"):
		if len(s) != 3 || s[0] < '1' || s[0] > '5' {
			return want
		}
		return nil
	case strings.Contains(s, "-"):
		lo, hi, _ := strings.Cut(s, "-")
		if err := code(lo); err != nil {
			return err
		}
		if err := code(hi); err != nil {
			return err
		}
		if lo >= hi {
			return fmt.Errorf("status range %q must ascend", s)
		}
		return nil
	default:
		return code(s)
	}
}

// --- credential references -------------------------------------------------
//
// This package deliberately does not import internal/secret: resolution is a
// leaf concern that must stay independent of the config surface, and all that
// is needed here is the shape of a reference, not its value. The scheme list
// below mirrors the resolver's.

// credentialSchemes are the prefixes that mark a value as a reference to a
// credential rather than the credential itself.
var credentialSchemes = []string{"env:", "file:", "cmd:", "keychain:", "keyring:", "stdin:", "literal:"}

// IsCredentialRef reports whether s is a credential reference, such as
// "env:GITHUB_TOKEN" or "file:/run/secrets/token".
func IsCredentialRef(s string) bool {
	s = strings.TrimSpace(s)
	for _, scheme := range credentialSchemes {
		if strings.HasPrefix(s, scheme) && len(s) > len(scheme) {
			return true
		}
	}
	return s == "stdin:"
}

// IsTemplate reports whether s interpolates something at run time, as in
// "Bearer {{env:GITHUB_TOKEN}}".
func IsTemplate(s string) bool {
	i := strings.Index(s, "{{")
	return i >= 0 && strings.Contains(s[i+2:], "}}")
}

// credentialHeader reports whether a header name carries a credential, and so
// must not hold a literal.
func credentialHeader(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "authorization", "proxy-authorization", "cookie", "set-cookie":
		return true
	}
	for _, hint := range []string{"token", "secret", "password", "apikey", "api-key", "auth", "-key", "key-", "signature"} {
		if strings.Contains(n, hint) {
			return true
		}
	}
	return false
}

// secretAdvice is the one message every literal-credential error carries, so
// the fix is spelled out wherever the problem is found.
const secretAdvice = "this looks like a literal secret; use a credential reference such as " +
	"\"env:NAME\", \"file:/path\", \"cmd:...\", \"keychain:NAME\" or \"stdin:\" " +
	"(or a template like \"Bearer {{env:NAME}}\") so the value never lives in the config file"

// checkCredential requires a credential-position value to be a reference or a
// template. A literal is an error, not a warning: a config file gets
// committed, and a committed credential is already leaked.
func checkCredential(path, value string, errs *ErrorList) {
	v := strings.TrimSpace(value)
	if v == "" || IsTemplate(v) {
		return
	}
	// "Bearer env:TOKEN" and plain "env:TOKEN" are both references.
	fields := strings.Fields(v)
	if IsCredentialRef(fields[len(fields)-1]) {
		return
	}
	if hit, ok := looksLikeSecret(v); ok {
		errs.addf(path, "%s", secretError(hit))
		return
	}
	errs.addf(path, "must be a credential reference (%s) or a template like \"{{env:NAME}}\", not a literal value",
		strings.Join(credentialSchemes, " "))
}

// secretPrefixes are provider token prefixes that are never anything else.
var secretPrefixes = []string{
	"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
	"xoxb-", "xoxp-", "xoxa-", "xoxr-", "xoxs-", "xapp-",
	"sk-", "sk_live_", "sk_test_", "rk_live_", "glpat-", "npm_",
	"dop_v1_", "shpat_", "AKIA", "ASIA", "AIza", "ya29.",
}

// credentialSchemeWords are the words that introduce a credential in a header
// value: "Bearer ghp_...", "Token abc...". They are the only reason the
// heuristic looks past the first field of a value, and limiting the reduction
// to them is what keeps an exec command line — "/tmp/checks.sh <sha>", which
// is also two fields — from being read as a scheme followed by a token.
var credentialSchemeWords = []string{"bearer", "token", "basic", "apikey", "api-key", "key", "secret"}

// isCredentialSchemeWord reports whether word introduces a credential rather
// than being a command name or an ordinary word. The trailing colon is
// tolerated because authors write both "Bearer x" and "Token: x".
func isCredentialSchemeWord(word string) bool {
	w := strings.ToLower(strings.TrimSuffix(word, ":"))
	for _, s := range credentialSchemeWords {
		if w == s {
			return true
		}
	}
	return false
}

// secretHit records what the heuristic matched and on which part of the value,
// so an error can say why a value was refused. Naming the pattern and the
// offending substring is the difference between an author fixing the right
// argument and an author blaming the wrong one.
type secretHit struct {
	// pattern describes the rule that matched, in prose an author can act
	// on, such as `provider token prefix "ghp_"`.
	pattern string
	// substring is the exact text that matched, untruncated. Callers must
	// render it through [redact] rather than printing it.
	substring string
}

// redact shortens a suspected credential to its first 8 characters and its
// length. The tradeoff is deliberate: enough of the value survives for an
// author to recognise which argument offended, while a live credential never
// reaches a terminal, a log or a CI transcript in usable form.
func redact(s string) string {
	const keep = 8
	runes := []rune(s)
	if len(runes) <= keep {
		return fmt.Sprintf("%q (%d chars)", s, len(runes))
	}
	return fmt.Sprintf("%s… (%d chars)", string(runes[:keep]), len(runes))
}

// String renders a hit as the head of an error message: the pattern that
// matched and the redacted text that matched it.
func (h secretHit) String() string {
	return fmt.Sprintf("%s matched %s", h.pattern, redact(h.substring))
}

// secretError is the message every literal-secret rejection carries: what
// matched, on what, and then the unchanged remediation advice. The advice
// alone named nothing, which is how a user came to blame a token that was
// never the problem.
func secretError(h secretHit) string {
	return h.String() + "; " + secretAdvice
}

// looksLikeSecret is a deliberately small heuristic: a value is treated as a
// literal credential if it carries a known provider prefix, or if it is long,
// unbroken and high-entropy in the way a generated token is and prose is not.
// It returns the matching rule alongside the verdict so the caller can say
// what tripped.
//
// Being a heuristic, it is used only where a false positive is cheap to work
// around — the author writes "literal:VALUE" and thereby says so on purpose.
func looksLikeSecret(s string) (secretHit, bool) {
	v := strings.TrimSpace(s)
	if v == "" || IsCredentialRef(v) || IsTemplate(v) {
		return secretHit{}, false
	}
	// "Bearer ghp_..." hides the token behind a scheme word, so look past
	// that one word — but only when it really is a scheme word. Any other
	// two-field value is a command line or prose and is judged whole,
	// which the space alone is enough to clear.
	if fields := strings.Fields(v); len(fields) == 2 && isCredentialSchemeWord(fields[0]) {
		v = fields[1]
	}
	for _, p := range secretPrefixes {
		if strings.HasPrefix(v, p) && len(v) > len(p)+8 {
			return secretHit{pattern: fmt.Sprintf("provider token prefix %q", p), substring: v}, true
		}
	}
	if pattern, ok := highEntropyToken(v); ok {
		return secretHit{pattern: pattern, substring: v}, true
	}
	return secretHit{}, false
}

// highEntropyToken reports whether v has the shape of a generated secret: at
// least 24 characters from a token alphabet, either long hex or mixed-case
// with digits, carrying more than 3.2 bits of entropy per character. On a
// match it also describes the shape it saw, including the measurement, so the
// error can be argued with instead of merely obeyed.
func highEntropyToken(v string) (string, bool) {
	const minLen = 24
	if len(v) < minLen {
		return "", false
	}
	var digits, upper, lower int
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'A' && r <= 'Z':
			upper++
		case r >= 'a' && r <= 'z':
			lower++
		case r == '-' || r == '_' || r == '+' || r == '=' || r == '.' || r == '~':
			// Separators and base64 padding: allowed, but they say
			// nothing either way.
		default:
			// Spaces, colons, slashes, punctuation, non-ASCII: a
			// URL or a sentence, not a token.
			return "", false
		}
	}
	if digits == 0 {
		return "", false
	}
	const minEntropy = 3.2
	h := entropy(v)
	if isHex(v) {
		if h > minEntropy {
			return fmt.Sprintf("high-entropy hex literal (%d chars, %.2f bits/char)", len([]rune(v)), h), true
		}
		return "", false
	}
	if upper == 0 || lower == 0 {
		// Generated tokens mix cases; "build-2024-01-02-final" does
		// not.
		return "", false
	}
	if h > minEntropy {
		return fmt.Sprintf("high-entropy mixed-case token (%d chars, %.2f bits/char)", len([]rune(v)), h), true
	}
	return "", false
}

func isHex(v string) bool {
	for _, r := range v {
		if !strings.ContainsRune("0123456789abcdef", unicode.ToLower(r)) {
			return false
		}
	}
	return true
}

// entropy is the Shannon entropy of s in bits per character.
func entropy(s string) float64 {
	counts := map[rune]int{}
	runes := []rune(s)
	for _, r := range runes {
		counts[r]++
	}
	n := float64(len(runes))
	var h float64
	for _, c := range counts {
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// --- defaults --------------------------------------------------------------

// ApplyDefaults fills each condition's zero interval and timeout from
// [File.Defaults] and settles the default mode, so that a consumer reads one
// effective value per condition instead of re-deriving the precedence. A
// condition's own value always wins; a deliberate zero is indistinguishable
// from an absent one in this model, and so means "take the default".
func (f *File) ApplyDefaults() {
	if f.Defaults.Mode == "" {
		f.Defaults.Mode = "all"
	}
	for name, c := range f.Conditions {
		if c.Interval == 0 {
			c.Interval = f.Defaults.Interval
		}
		if c.Timeout == 0 {
			c.Timeout = f.Defaults.Timeout
		}
		f.Conditions[name] = c
	}
}

// --- flags -----------------------------------------------------------------

// FlagInput is one condition described the way the command line describes it:
// flat, all strings, nothing parsed yet. [FlagConfig] turns it into the same
// [File] a config document would produce, so that the flag path and the file
// path share one validator.
type FlagInput struct {
	// Name labels the condition in events and errors. Empty means
	// "default".
	Name string
	// Source is the source kind, one of [Sources].
	Source string
	// Target is the source's principal argument, routed to the field that
	// source uses: its url, path, cmd, addr, channel or repo.
	Target string

	// Method, Headers, Send, Proto and Token are the optional
	// source-specific flags.
	Method  string
	Headers map[string]string
	Send    string
	Proto   string
	Token   string

	// SourceMode, Request and Reflection are the grpc source's own flags.
	// SourceMode is spelled apart from [FlagInput.Mode], which is the
	// run's any/all mode.
	SourceMode string
	Request    string
	Reflection bool
	// Event, PR, Workflow and Transport are the github source's own flags.
	Event     string
	PR        int
	Workflow  string
	Transport string
	// ServerCmd, ConfigRef, Tool, Args and Env are the mcp source's own
	// flags.
	ServerCmd string
	ConfigRef string
	Tool      string
	Args      string
	Env       map[string]string
	// ServerURL is the mcp source's endpoint. It is spelled apart from the
	// target because the mcp source's target is its tool: for http, sse
	// and ws the url *is* the target, and routing both through one field
	// would make `--tool` and `--url` fight over it.
	ServerURL string
	// DSN, Channels and Query are the pg source's own flags.
	DSN      string
	Channels []string
	Query    string
	// Listen, Path, HMACSecret and HMACHeader are the webhook source's own
	// flags. Path is spelled apart from the target because the webhook
	// source's target is the address it binds.
	Listen     string
	Path       string
	HMACSecret string
	HMACHeader string
	// PingInterval is the ws source's liveness cadence, as the user typed
	// it. A negative value disables pinging, so unlike the other durations
	// it is not required to be positive.
	PingInterval string

	// Regex, JQ, CSS, JSONPath, Glob and Status are the matcher flags; at
	// most one of the first five may be set.
	Regex    string
	JQ       string
	CSS      string
	JSONPath string
	Glob     string
	Status   string
	// Negate inverts the matcher.
	Negate bool
	// Extract names capture expressions to attach to the event.
	Extract map[string]string

	// Items, Key and Cursor are the item-streaming jq expressions, and
	// Emit is "all" or "new". They apply to a source that polls.
	Items  string
	Key    string
	Cursor string
	Emit   string
	// Fingerprint and FingerprintCap configure recurrence counting.
	Fingerprint    string
	FingerprintCap int

	// Interval, Timeout, Debounce and Keepalive are durations as the user
	// typed them; they are parsed here so a bad value is reported against
	// the flag that carried it.
	Interval  string
	Timeout   string
	Debounce  string
	Keepalive string
	// Mode is "any" or "all". Empty means "all".
	Mode string
	// MaxPayload caps the bytes read from one observation.
	MaxPayload int64

	// Absent, MinCount and Window are the vigilance flags: wait for a
	// silence, or for a rate, over a window.
	Absent   bool
	MinCount int
	Window   string
	// Payload is how much of an observation a match event carries:
	// "full", "extracted" or "none".
	Payload string
}

// FlagConfig builds a validated single-condition [File] from flag-shaped
// input. The returned file has defaults applied, exactly as if it had been
// read from disk. Errors name the flag at fault.
func FlagConfig(in FlagInput) (*File, error) {
	var errs ErrorList

	name := in.Name
	if name == "" {
		name = "default"
	}

	dur := func(flag, raw string) Duration {
		d, err := parseDuration(raw)
		if err != nil {
			errs.addf("--"+flag, "%v", err)
			return 0
		}
		if d < 0 {
			errs.addf("--"+flag, "must not be negative, got %s", d)
			return 0
		}
		return d
	}

	f := &File{
		Version: Version,
		Defaults: Defaults{
			Mode:       in.Mode,
			Timeout:    dur("timeout", in.Timeout),
			Interval:   dur("interval", in.Interval),
			Debounce:   dur("debounce", in.Debounce),
			Keepalive:  dur("keepalive", in.Keepalive),
			MaxPayload: in.MaxPayload,
			Absent:     in.Absent,
			MinCount:   in.MinCount,
			Window:     dur("window", in.Window),
			Payload:    in.Payload,
		},
	}

	pingInterval, err := parseDuration(in.PingInterval)
	if err != nil {
		errs.addf("--ping-interval", "%v", err)
	}

	c := Condition{
		Source:  in.Source,
		Method:  in.Method,
		Headers: in.Headers,
		Send:    in.Send,
		Proto:   in.Proto,
		Token:   in.Token,

		Mode:         in.SourceMode,
		Request:      in.Request,
		Reflection:   in.Reflection,
		Event:        in.Event,
		PR:           in.PR,
		Workflow:     in.Workflow,
		Transport:    in.Transport,
		PingInterval: pingInterval,
		ServerCmd:    in.ServerCmd,
		ConfigRef:    in.ConfigRef,
		URL:          in.ServerURL,
		Args:         in.Args,
		Env:          in.Env,

		DSN:        in.DSN,
		Channels:   Strings(in.Channels),
		Query:      in.Query,
		Listen:     in.Listen,
		HMACSecret: in.HMACSecret,
		HMACHeader: in.HMACHeader,

		Regex:    in.Regex,
		JQ:       in.JQ,
		CSS:      in.CSS,
		JSONPath: in.JSONPath,
		Glob:     in.Glob,
		Status:   in.Status,
		Negate:   in.Negate,
		Extract:  in.Extract,

		Items:          in.Items,
		Key:            in.Key,
		Cursor:         in.Cursor,
		Emit:           in.Emit,
		Fingerprint:    in.Fingerprint,
		FingerprintCap: in.FingerprintCap,
	}

	target := strings.TrimSpace(in.Target)
	switch sp, known := specs[in.Source]; {
	case in.Source == "":
		errs.addf("--source", "a source is required; one of %s", strings.Join(Sources, ", "))
	case !known:
		errs.addf("--source", "unknown source %q; want one of %s", in.Source, strings.Join(Sources, ", "))
	case target == "":
		errs.addf("target", "source %q needs %s", in.Source, strings.Join(sp.require, " and "))
	default:
		switch in.Source {
		case "http", "sse", "ws":
			c.URL = target
		case "file":
			c.Path = target
		case "exec":
			c.Cmd = Strings{target}
		case "grpc":
			c.Addr = target
		case "mcp":
			c.Tool = target
		case "github":
			c.Repo = target
		case "pg":
			c.DSN = target
		case "webhook":
			c.Listen = target
		}
	}
	// The webhook source's path is a flag of its own rather than its
	// target, so it is routed here; for the file source the path *is* the
	// target and this field stays empty.
	if in.Path != "" {
		c.Path = in.Path
	}

	if err := errs.err(); err != nil {
		return nil, err
	}

	f.Conditions = map[string]Condition{name: c}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	f.ApplyDefaults()
	return f, nil
}
