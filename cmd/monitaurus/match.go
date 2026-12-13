package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaurus/internal/config"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// matchSourceKind is the source name the synthetic observation carries. A
// sample read off stdin did not come from any compiled-in source, and saying
// so is more honest than borrowing another source's name.
const matchSourceKind = "sample"

// matchOpts carries the flags that describe the sample rather than the
// matchers: where the body comes from, and the parts of an observation that
// are not the body.
type matchOpts struct {
	input  string
	target string
	meta   []string
	// cursorFrom is the stored high-water mark --cursor-from asks the
	// stateless matcher to pretend it resumed from. It lives here rather
	// than on [runFlags] because no run takes it: a run's mark comes from
	// its own state store, and inventing one would be a way to skip items
	// that were never delivered.
	cursorFrom string
}

// verdictLine is the one NDJSON object `match` writes. It is deliberately not
// an event from internal/event: this is a verdict about a sample, not
// something that happened in the world, and giving it the event envelope
// would invite a consumer to treat it as one.
// The item fields are all omitempty and all absent from an invocation that
// names no stream flag, so the one-line verdict every earlier release wrote is
// still written byte for byte.
type verdictLine struct {
	// Item is the item's position in the sample, present only when the
	// sample was split. It is a pointer so that item 0 is reported as 0
	// rather than omitted as a zero value.
	Item *int `json:"item,omitempty"`
	// Key, Cursor and Dups report what --key and --cursor made of this
	// item. Dups mirrors the engine's dups_collapsed: how many same-key
	// siblings in this sample this one item stands in for.
	Key    string `json:"key,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Dups   int    `json:"dups_collapsed,omitempty"`
	// State is "new" or "already-delivered" under --emit new, and absent
	// otherwise, so a consumer can tell "this filter reports nothing about
	// delivery" from "this item is history".
	State string `json:"state,omitempty"`
	// Note carries a per-item caveat that is not an error — a --cursor that
	// found no value in this item, for instance.
	Note      string            `json:"note,omitempty"`
	Matched   bool              `json:"matched"`
	Extracted map[string]string `json:"extracted,omitempty"`
	Error     string            `json:"error,omitempty"`
}

func newMatchCmd() *cobra.Command {
	rf := &runFlags{}
	mo := &matchOpts{}
	cmd := &cobra.Command{
		Use:   "match [flags]",
		Short: "Test a matcher set, item by item, against a captured sample and exit",
		Long: "match is MATCHER TRUTH about a sample you already hold: it answers the\n" +
			"question `wait` would answer, immediately and offline. `wait --prove` is\n" +
			"the other half of the pair — the PRE-ARM GATE that refuses to start a real\n" +
			"run whose filter cannot match. Both understand items. Use this one to\n" +
			"debug a filter, that one to stop a broken filter from sitting silent for a\n" +
			"whole --timeout.\n\n" +
			"The matcher flags are the ones `wait` takes, so a filter proved here can\n" +
			"be pasted into a wait unchanged.\n\n" +
			"The sample's body is read from stdin, or from --input FILE. --meta k=v\n" +
			"supplies the observation metadata a source would have attached (status,\n" +
			"exit_code) and --target the thing observed, which is what --glob tests.\n\n" +
			"ITEMS. --items EXPR splits the sample the way a run splits a poll, and the\n" +
			"matchers are then evaluated once per item, one verdict line each, so it is\n" +
			"visible which item matched and why. --key EXPR gives an item its identity;\n" +
			"within one sample that collapses duplicate items into one verdict carrying\n" +
			"dups_collapsed, which is all a key can do here — suppressing an item seen\n" +
			"on an earlier poll needs delivery state, and a sample has none.\n\n" +
			"--emit new is accepted and is honest about being stateless: with no stored\n" +
			"cursor every item is \"new\", while a live first poll would instead baseline\n" +
			"this sample and emit nothing. match says so, loudly, on stderr.\n" +
			"--cursor-from VALUE closes that gap: with --cursor and --emit new it\n" +
			"simulates a run resumed at VALUE, reporting items at or behind the mark as\n" +
			"already-delivered and items beyond it as new, in the same order and with\n" +
			"the same tie-breaking the live filter uses.\n\n" +
			"Alternatively, -c <file> --name <condition> tests one condition a\n" +
			"configuration file declares, items and cursor included. The condition's\n" +
			"source is ignored; nothing is observed either way.\n\n" +
			"One NDJSON verdict goes to stdout, or one per item when the sample is\n" +
			"split. The exit code is the answer: 0 matched, 1 did not match, 2 the\n" +
			"invocation or a pattern was wrong. Under --items, 0 means at least one\n" +
			"item a run would deliver matched; an already-delivered item is reported\n" +
			"but never carries the verdict.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMatch(cmd, rf, mo)
		},
	}
	cmd.Flags().StringVarP(&rf.configPath, "config", "c", "", "read the matcher set from a YAML or JSON configuration file")
	cmd.Flags().StringVar(&rf.name, "name", "", "with -c, the condition whose matcher set to test")
	registerMatcherFlags(cmd.Flags(), rf)
	registerStreamFlags(cmd.Flags(), rf)
	cmd.Flags().StringVar(&mo.cursorFrom, "cursor-from", "", "with --cursor --emit new, simulate a run resumed at this high-water mark")
	cmd.Flags().StringVar(&mo.input, "input", "", "read the sample body from this file instead of stdin")
	cmd.Flags().StringVar(&mo.target, "target", "", "the observation target --glob is tested against")
	cmd.Flags().StringArrayVar(&mo.meta, "meta", nil, "observation metadata, as key=value (repeatable)")
	return cmd
}

func runMatch(cmd *cobra.Command, rf *runFlags, mo *matchOpts) error {
	cond, err := matchConditionFor(cmd, rf)
	if err != nil {
		return usageErr(err)
	}
	specs, err := matcherSpecs(cond)
	if err != nil {
		return usageErr(err)
	}
	stream, err := compileStream(cond, mo)
	if err != nil {
		return usageErr(err)
	}
	matchers, err := match.CompileAll(specs)
	if err != nil {
		// The compiler's own message names the offending pattern and
		// says what is wrong with it, so it is passed through rather
		// than paraphrased.
		return usageErr(err)
	}

	body, err := matchBody(cmd, mo)
	if err != nil {
		return usageErr(err)
	}
	meta, err := parseMeta(mo.meta)
	if err != nil {
		return usageErr(err)
	}

	obs := source.Observation{
		Source: matchSourceKind,
		Target: mo.target,
		At:     nowUTC(),
		Body:   body,
		Meta:   meta,
	}

	lines, matched, err := matchVerdicts(cmd, matchers, stream, obs)
	if err != nil {
		return usageErr(err)
	}
	for _, line := range lines {
		if line.Error != "" {
			// stdout stays machine-readable, so the human-facing half
			// of a matcher failure goes to stderr, as it does during a
			// run.
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "monitaurus: matcher:", line.Error)
		}
		if err := writeVerdict(cmd.OutOrStdout(), line); err != nil {
			return err
		}
	}
	if matched {
		return nil
	}
	// Not matching is an answer, not a failure: it is reported as an exit
	// code with nothing more to say.
	return &exitError{code: exitRuntime, silent: true}
}

// matchVerdicts produces the lines this invocation writes: one, for an
// invocation that names no stream flag, or one per item for a sample that is
// split.
//
// The two paths are kept apart deliberately. `match` is a contract other tools
// parse, and this is a patch release: an invocation that asks for nothing new
// must take the single-verdict path it always took and produce the same bytes,
// so the item machinery is not allowed anywhere near it.
func matchVerdicts(cmd *cobra.Command, matchers []match.Matcher, s matchStream, obs source.Observation) ([]verdictLine, bool, error) {
	if !s.active() {
		line, matched := evaluateSample(matchers, obs)
		return []verdictLine{line}, matched, nil
	}
	if s.newOnly && !s.fromSet {
		// Said before the verdicts, so that a caller reading a terminal
		// top to bottom learns what "new" means here before reading it
		// on every line.
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), statelessEmitNewNote)
	}

	items, err := splitSample(s, obs)
	if err != nil {
		return nil, false, err
	}
	if len(items) == 0 {
		// An expression that yields nothing is the most common way a
		// stream filter is wrong, and the least visible: with no items
		// there is nothing to report a verdict about, so the verdict is
		// about the split itself.
		msg := fmt.Sprintf("items %q produced no items from this sample, so there was nothing to match", s.items.Expr())
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "monitaurus: match:", msg)
		return []verdictLine{{Error: msg}}, false, nil
	}

	lines, matched := itemVerdicts(matchers, s, s.arrange(items))
	return lines, matched, nil
}

// evaluateSample runs every matcher against obs, ANDing the verdicts and
// merging the extracted fields exactly as the engine does, so a verdict here
// and a match event during a run cannot disagree.
func evaluateSample(matchers []match.Matcher, obs source.Observation) (verdictLine, bool) {
	extracted := map[string]string{}
	for _, m := range matchers {
		v, err := m.Match(obs)
		if err != nil {
			return verdictLine{Error: err.Error()}, false
		}
		if !v.Matched {
			return verdictLine{}, false
		}
		for k, val := range v.Extracted {
			extracted[k] = val
		}
	}
	if len(extracted) == 0 {
		extracted = nil
	}
	return verdictLine{Matched: true, Extracted: extracted}, true
}

func writeVerdict(w io.Writer, line verdictLine) error {
	raw, err := json.Marshal(line)
	if err != nil {
		return fmt.Errorf("encode verdict: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n", raw); err != nil {
		return fmt.Errorf("write verdict: %w", err)
	}
	return nil
}

// matchConditionFor assembles the condition this invocation tests: the one a
// configuration file declares, or the one the flags describe.
//
// It returns a whole [config.Condition] rather than just the matcher specs
// because the matchers are no longer the only thing being rehearsed — --items,
// --key, --cursor and --emit belong to the same description, and a condition is
// the shape that already carries all of them. Both paths then go through
// [matcherSpecs] and [compileStream], the same functions a run goes through, so
// neither command can build a filter the other would build differently.
func matchConditionFor(cmd *cobra.Command, rf *runFlags) (config.Condition, error) {
	if rf.configPath == "" {
		if rf.name != "" {
			return config.Condition{}, fmt.Errorf("--name selects a condition from -c <file>; without -c there is no document to select from")
		}
		return config.Condition{
			Regex:    rf.regex,
			JQ:       rf.jq,
			CSS:      rf.css,
			JSONPath: rf.jsonpath,
			Glob:     rf.glob,
			Status:   rf.status,
			Negate:   rf.negate,
			Extract:  extractMap(rf.extract),
			Items:    rf.items,
			Key:      rf.key,
			Cursor:   rf.cursor,
			Emit:     rf.emit,
		}, nil
	}

	for _, name := range matcherFlagNames {
		if cmd.Flags().Changed(name) {
			return config.Condition{}, fmt.Errorf("-c and --%s describe two different matcher sets; use one or the other", name)
		}
	}
	// The stream flags are refused alongside -c for the same reason: the
	// condition already says how its payload splits, and a flag that
	// disagreed would prove a filter the run does not have. --cursor-from is
	// the exception, because it describes the simulated run rather than the
	// condition.
	for _, name := range streamFlagNames {
		if cmd.Flags().Changed(name) {
			return config.Condition{}, fmt.Errorf("-c and --%s describe the item stream twice; the condition in %s already says how its payload splits", name, rf.configPath)
		}
	}
	if rf.name == "" {
		return config.Condition{}, fmt.Errorf("match -c <file> needs --name <condition> to say which matcher set to test")
	}
	f, err := config.Load(rf.configPath)
	if err != nil {
		return config.Condition{}, err
	}
	c, ok := f.Conditions[rf.name]
	if !ok {
		return config.Condition{}, fmt.Errorf("%s has no condition %q; it declares %s", rf.configPath, rf.name, strings.Join(conditionNames(f), ", "))
	}
	return c, nil
}

// conditionNames lists a document's conditions in sorted order, for the error
// raised when --name does not name one of them.
func conditionNames(f *config.File) []string {
	names := make([]string, 0, len(f.Conditions))
	for name := range f.Conditions {
		names = append(names, name)
	}
	// A document has a handful of conditions, so an insertion sort keeps
	// this free of a sort import for one call site.
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return names
}

// extractMap turns the repeatable --extract flag into the map a condition
// carries. Malformed entries are left for [matcherSpecs] to reject through
// match.ParseExtractors, so the flag and the config file report the same
// complaint about the same input.
func extractMap(args []string) map[string]string {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]string, len(args))
	for _, a := range args {
		name, expr, _ := strings.Cut(a, "=")
		out[strings.TrimSpace(name)] = expr
	}
	return out
}

// matchBody reads the sample. An empty sample is allowed: "this source emits
// nothing but the fact that it fired" is a real condition, and --status and
// --glob both decide without a body.
func matchBody(cmd *cobra.Command, mo *matchOpts) ([]byte, error) {
	if mo.input == "" {
		b, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return nil, fmt.Errorf("read the sample from stdin: %w", err)
		}
		return b, nil
	}
	b, err := os.ReadFile(mo.input)
	if err != nil {
		return nil, fmt.Errorf("read the sample: %w", err)
	}
	return b, nil
}

// parseMeta splits the repeatable --meta flag. The separator is "=" rather
// than the ":" --header uses, because metadata keys are field names such as
// status and exit_code, not header names, and a value may itself contain a
// colon.
func parseMeta(args []string) (map[string]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(args))
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("--meta %q: want \"key=value\"", a)
		}
		out[k] = v
	}
	return out, nil
}
