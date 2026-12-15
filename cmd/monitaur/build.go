package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/peter-trerotola/monitaur/internal/config"
	"github.com/peter-trerotola/monitaur/internal/engine"
	"github.com/peter-trerotola/monitaur/internal/event"
	"github.com/peter-trerotola/monitaur/internal/event/state"
	"github.com/peter-trerotola/monitaur/internal/match"
	"github.com/peter-trerotola/monitaur/internal/secret"
	"github.com/peter-trerotola/monitaur/internal/source/httpsrc"
	"github.com/peter-trerotola/monitaur/internal/source/mcpsrc"
)

// buildCtx is everything the source builders need beyond the condition
// itself: where to get credentials from, and the source-specific flags of
// this invocation.
type buildCtx struct {
	secrets *secret.Store
	opts    *sourceOpts
	// announce carries a source's own progress — the address a webhook
	// listener bound, a request whose signature did not verify — onto the
	// diagnostic stream. A source may not emit events, so the one place
	// that owns an encoder hands it a plain function instead. Nil
	// discards, which is what every test constructing a buildCtx by hand
	// gets.
	announce func(string)
	// oauth is where a login made with `monitaur auth login` is found. Nil
	// means a run never looks for one, which is what every test
	// constructing a buildCtx by hand gets: no test should reach the
	// developer's real keychain.
	oauth *secret.OAuthVault
	// redact teaches the event redactor a value learned after the run
	// started, such as a token the server rotated on refresh. Nil
	// discards.
	redact func(name, value string)
}

// resolvedToken is a credential together with the means to fetch it again
// after a server rejects it, which is how a rotated token takes effect
// without restarting the process.
type resolvedToken struct {
	value     string
	reresolve func() (string, error)
}

// resolveAuth resolves a condition's credential reference and any
// credential-carrying headers.
//
// A header value may name a credential, in which case it is replaced by the
// value; a header value may instead contain [httpsrc.TokenPlaceholder], in
// which case it is left alone for the source to substitute at request time.
// When --token is given and no header mentions the placeholder, a bearer
// Authorization header is synthesised, since that is what a bare token means
// nine times in ten. Every source that substitutes a token spells the
// placeholder the same way, so one synthesised header serves them all.
func (bc *buildCtx) resolveAuth(c config.Condition) (map[string]string, resolvedToken, error) {
	headers := make(map[string]string, len(c.Headers)+1)
	refs := map[string]string{}
	for k, v := range c.Headers {
		if config.IsCredentialRef(v) {
			refs[k] = v
			continue
		}
		headers[k] = v
	}

	resolved, err := bc.secrets.ResolveAll(refs)
	if err != nil {
		return nil, resolvedToken{}, err
	}
	for k, r := range resolved {
		headers[k] = r.Value
	}

	var tok resolvedToken
	if c.Token != "" {
		r, err := bc.secrets.Resolve(c.Token)
		if err != nil {
			return nil, resolvedToken{}, fmt.Errorf("token %s: %w", c.Token, err)
		}
		tok.value = r.Value
		tok.reresolve = func() (string, error) {
			again, err := r.Reresolve()
			if err != nil {
				return "", err
			}
			return again.Value, nil
		}
		if !mentionsToken(headers) {
			headers["Authorization"] = "Bearer " + httpsrc.TokenPlaceholder
		}
	}
	if len(headers) == 0 {
		headers = nil
	}
	return headers, tok, nil
}

// resolveEnv resolves the environment a source starts a child process with.
// A value that is a credential reference becomes the credential; anything else
// is passed through as written. Validation has already refused a literal
// credential, so what arrives here is either a reference or a plain value.
func (bc *buildCtx) resolveEnv(env map[string]string) (map[string]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	refs := map[string]string{}
	for k, v := range env {
		if config.IsCredentialRef(v) {
			refs[k] = v
			continue
		}
		out[k] = v
	}
	resolved, err := bc.secrets.ResolveAll(refs)
	if err != nil {
		return nil, err
	}
	for k, r := range resolved {
		out[k] = r.Value
	}
	return out, nil
}

// registerLiterals takes values that came from another tool's configuration
// file — an agent's MCP server entry, which may well hold a raw API key — and
// passes them through the secret store as literals.
//
// Nothing about the value changes; what changes is that the store now knows
// it, so [secret.Store.RegisterWithRedactor] will keep it out of every line
// the encoder writes. Resolving them here rather than trusting them is the
// difference between a config file's key staying private and it being echoed
// into an agent's transcript by a diagnostic.
func (bc *buildCtx) registerLiterals(values map[string]string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		if v == "" {
			out[k] = v
			continue
		}
		ref := v
		if !config.IsCredentialRef(v) {
			// Another tool's file may itself use a reference, which
			// is resolved as one; a plain value is registered as a
			// literal so the redactor learns it.
			ref = "literal:" + v
		}
		r, err := bc.secrets.Resolve(ref)
		if err != nil {
			return nil, fmt.Errorf("mcp server entry %s: %w", k, err)
		}
		out[k] = r.Value
	}
	return out, nil
}

func mentionsToken(headers map[string]string) bool {
	for _, v := range headers {
		if strings.Contains(v, httpsrc.TokenPlaceholder) {
			return true
		}
	}
	return false
}

// extractorKinds are the matchers whose expressions can produce named
// extracted fields. The glob and status matchers cannot, so extractors are
// never handed to them.
var extractorKinds = map[match.Kind]bool{
	match.KindRegex:    true,
	match.KindJQ:       true,
	match.KindCSS:      true,
	match.KindJSONPath: true,
}

// matcherSpecs turns a condition's matcher fields into compilable specs.
//
// A condition with no matcher at all matches every observation, which is how
// "wait until this source says anything" is expressed. Named extractors are
// attached to the first matcher whose language can evaluate them; when there
// is no such matcher, a match-everything regex carries them, so `--extract`
// is useful on its own.
func matcherSpecs(c config.Condition) ([]match.Spec, error) {
	extractors, err := namedExtractors(c.Extract)
	if err != nil {
		return nil, err
	}

	var specs []match.Spec
	for _, body := range []struct {
		kind    match.Kind
		pattern string
	}{
		{match.KindRegex, c.Regex},
		{match.KindJQ, c.JQ},
		{match.KindCSS, c.CSS},
		{match.KindJSONPath, c.JSONPath},
		{match.KindGlob, c.Glob},
	} {
		if body.pattern == "" {
			continue
		}
		specs = append(specs, match.Spec{Kind: body.kind, Pattern: body.pattern})
	}
	if c.Status != "" {
		specs = append(specs, match.Spec{Kind: match.KindStatus, Pattern: c.Status})
	}

	if len(extractors) > 0 {
		placed := false
		for i := range specs {
			if extractorKinds[specs[i].Kind] {
				specs[i].Extractors = extractors
				placed = true
				break
			}
		}
		if !placed {
			specs = append(specs, match.Spec{
				Kind:       match.KindRegex,
				Pattern:    "",
				Extractors: extractors,
			})
		}
	}

	if len(specs) == 0 {
		return nil, nil
	}
	if c.Negate {
		// Negating the conjunction, not each term: "not (a and b)" is
		// what someone writing --negate with two matchers means.
		return []match.Spec{{Kind: match.KindAll, Sub: specs, Negate: true}}, nil
	}
	return specs, nil
}

// namedExtractors converts the condition's extract map into the ordered list
// matchers take. Names are sorted so a run is reproducible.
func namedExtractors(m map[string]string) ([]match.NamedExtractor, error) {
	if len(m) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)

	args := make([]string, 0, len(names))
	for _, name := range names {
		args = append(args, name+"="+m[name])
	}
	return match.ParseExtractors(args)
}

// buildConditions turns a validated configuration document into the engine's
// conditions, resolving credentials, compiling matchers and constructing
// sources along the way. Conditions are built in sorted name order so that
// the open event and any error message are reproducible.
func buildConditions(f *config.File, bc *buildCtx) ([]engine.Condition, error) {
	names := make([]string, 0, len(f.Conditions))
	for name := range f.Conditions {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]engine.Condition, 0, len(names))
	for _, name := range names {
		c := f.Conditions[name]

		def, ok := lookupSource(c.Source)
		if !ok {
			return nil, fmt.Errorf("condition %q: source %q is not available in this build", name, c.Source)
		}

		specs, err := matcherSpecs(c)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", name, err)
		}
		matchers, err := match.CompileAll(specs)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", name, err)
		}

		src, err := def.build(bc, c)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", name, err)
		}

		stream, err := conditionStream(c)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", name, err)
		}

		out = append(out, engine.Condition{
			Name:     name,
			Source:   src,
			Matchers: matchers,
			Stream:   stream,
		})
	}
	return out, nil
}

// conditionStream compiles a condition's item-streaming expressions. Like the
// matchers, every expression is compiled before anything is observed, so a
// malformed one is a usage error rather than a surprise on the first poll.
func conditionStream(c config.Condition) (engine.Stream, error) {
	s := engine.Stream{
		Emit:           engine.EmitMode(c.Emit),
		Annotate:       c.Fingerprint != "",
		FingerprintCap: c.FingerprintCap,
	}
	// "auto" is not an expression: it asks for the default basis, which is
	// the item's key, so no program is compiled for it.
	fingerprint := c.Fingerprint
	if fingerprint == config.FingerprintAuto {
		fingerprint = ""
	}
	for _, p := range []struct {
		what string
		expr string
		into **match.Program
	}{
		{"items", c.Items, &s.Items},
		{"key", c.Key, &s.Key},
		{"cursor", c.Cursor, &s.Cursor},
		{"fingerprint", fingerprint, &s.Fingerprint},
	} {
		if p.expr == "" {
			continue
		}
		prog, err := match.CompileProgram(p.what, p.expr)
		if err != nil {
			return engine.Stream{}, err
		}
		*p.into = prog
	}
	return s, nil
}

// openState opens the run's state store, which is needed only when the run
// persists progress: a resumable run, a resumed run, or an acknowledgement.
// It returns nil when the run keeps no state.
func openState(rf *runFlags) (*state.Store, string, error) {
	runID := rf.runID
	if runID == "" {
		if !rf.resumable && rf.ack == 0 {
			return nil, "", nil
		}
		id, err := newRunID()
		if err != nil {
			return nil, "", err
		}
		runID = id
	}
	st, err := state.Open("", runID)
	if err != nil {
		return nil, "", err
	}
	return st, runID, nil
}

// engineOptions assembles the run from a validated document and the shared
// flags. watchForever selects `watch` semantics: no match count can satisfy
// the run, so it ends only on a signal or a timeout.
func engineOptions(f *config.File, rf *runFlags, bc *buildCtx, enc *event.Encoder, watchForever bool) (engine.Options, *state.Store, string, error) {
	conds, err := buildConditions(f, bc)
	if err != nil {
		return engine.Options{}, nil, "", err
	}

	st, runID, err := openState(rf)
	if err != nil {
		return engine.Options{}, nil, "", err
	}

	count := rf.count
	switch {
	case count > 0:
	case watchForever:
		// An unreachable target: watch ends on a signal or a timeout,
		// never because it has seen enough.
		count = maxCount
	default:
		count = 1
	}

	mode := f.Defaults.Mode
	if m, err := rf.mode(); err != nil {
		return engine.Options{}, nil, "", err
	} else if m != "" {
		mode = m
	}

	return engine.Options{
		Conditions:        conds,
		Mode:              engine.Mode(mode),
		Timeout:           time.Duration(f.Defaults.Timeout),
		Count:             count,
		Resumable:         rf.resumable,
		Ack:               rf.ack,
		KeepaliveInterval: time.Duration(f.Defaults.Keepalive),
		Debounce:          time.Duration(f.Defaults.Debounce),
		Absent:            f.Defaults.Absent,
		MinCount:          f.Defaults.MinCount,
		Window:            time.Duration(f.Defaults.Window),
		Payload:           engine.PayloadMode(f.Defaults.Payload),
		Encoder:           enc,
		State:             st,
		// The default is the whole body, which is what every earlier
		// release carried; --payload narrows it.
		IncludePayload: true,
	}, st, runID, nil
}

// maxCount is a match count no run can reach, used to express "stream
// forever" in terms of the engine's count.
const maxCount = int(^uint(0) >> 1)

// attachStoredLogin points an HTTP mcp source at the login a person made with
// `monitaur auth login`, when there is one and nothing else was offered.
//
// An explicit credential always wins: a --token, or an Authorization header
// from --header or the config entry, means the person chose how this run
// authenticates. The stored login is the fallback for a server that wants a
// sign-in and was given nothing. It is only ever used and refreshed here; a
// login is never started from a run.
func (bc *buildCtx) attachStoredLogin(cfg *mcpsrc.Config) {
	if bc.oauth == nil || cfg.URL == "" || cfg.TokenValue != "" {
		return
	}
	for k := range cfg.Headers {
		if strings.EqualFold(k, "Authorization") {
			return
		}
	}
	g, err := bc.oauth.Load(cfg.URL)
	if err != nil {
		return // no login for this server, or none reachable: not this function's business
	}
	cfg.OAuth = mcpsrc.NewStoredOAuth(g, bc.oauth, mcpsrc.StoredOAuthHooks{
		OnToken: func(v string) {
			if bc.redact != nil {
				bc.redact("oauth token", v)
			}
		},
		Warn: func(msg string) {
			if bc.announce != nil {
				bc.announce(msg)
			}
		},
	})
}
