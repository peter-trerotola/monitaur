package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/peter-trerotola/monitaurus/internal/config"
	"github.com/peter-trerotola/monitaurus/internal/match"
	"github.com/peter-trerotola/monitaurus/internal/source"
)

// prove is the mechanical half of "prove your filter first".
//
// The documentation has said to rehearse a matcher with `monitaurus match`
// since v1, and the single most expensive real-world failure is still a wait
// armed with a filter that cannot match: nothing errors, nothing is reported,
// and the mistake surfaces only when the timeout expires. Words were not
// enough. --prove FILE makes the check part of starting the run: the matcher
// set is evaluated against a sample before a single source is constructed, and
// a set that does not match the sample refuses to arm.
//
// It is the same evaluation `monitaurus match` performs, through the same
// [evaluateSample], so a filter that proves here behaves identically at run
// time.
func proveFilter(rf *runFlags, f *config.File) error {
	if rf.prove == "" {
		return nil
	}

	name, c, err := proveCondition(rf, f)
	if err != nil {
		return err
	}
	specs, err := matcherSpecs(c)
	if err != nil {
		return err
	}
	if len(specs) == 0 {
		return fmt.Errorf("--prove %s: condition %q has no matcher, so there is nothing to prove; "+
			"drop --prove, or add the filter it is meant to check", rf.prove, name)
	}
	matchers, err := match.CompileAll(specs)
	if err != nil {
		return err
	}

	body, err := os.ReadFile(rf.prove)
	if err != nil {
		return fmt.Errorf("--prove: read the sample: %w", err)
	}

	bodies, err := proveItems(c, body)
	if err != nil {
		return fmt.Errorf("--prove %s: %w", rf.prove, err)
	}

	target := conditionTarget(c)
	var firstErr string
	for _, b := range bodies {
		line, matched := evaluateSample(matchers, source.Observation{
			Source: matchSourceKind,
			Target: target,
			At:     nowUTC(),
			Body:   b,
		})
		if matched {
			return nil
		}
		if line.Error != "" && firstErr == "" {
			firstErr = line.Error
		}
	}

	return proveFailure(rf, name, c, len(bodies), firstErr)
}

// proveFailure builds the refusal. It names the filter that declined the
// sample and the command that debugs it, because an agent reading this message
// needs the next action more than it needs the diagnosis.
func proveFailure(rf *runFlags, name string, c config.Condition, items int, matcherErr string) error {
	what := "the sample"
	if items > 1 {
		what = fmt.Sprintf("the sample, nor any of the %d items it splits into", items-1)
	}
	detail := ""
	if matcherErr != "" {
		detail = fmt.Sprintf(" The matcher could not decide: %s.", matcherErr)
	}
	return fmt.Errorf("--prove %s: condition %q did not match %s, so the run was not started.%s\n"+
		"       A wait armed with a filter that cannot match does not fail — it sits silent for the "+
		"whole --timeout. Debug it against the sample with:\n"+
		"         monitaurus match %s --input %s\n"+
		"       then pass the filter that printed \"matched\":true back to %s",
		rf.prove, name, what, detail, proveMatcherFlags(c), rf.prove, "wait/watch")
}

// proveMatcherFlags re-renders a condition's matchers as the `match` flags
// that would test them, so the suggested command line is copy-pasteable.
func proveMatcherFlags(c config.Condition) string {
	var out []string
	for _, m := range []struct {
		flag  string
		value string
	}{
		{"regex", c.Regex},
		{"jq", c.JQ},
		{"css", c.CSS},
		{"jsonpath", c.JSONPath},
		{"glob", c.Glob},
		{"status", c.Status},
	} {
		if m.value != "" {
			out = append(out, "--"+m.flag+" "+shellQuote(m.value))
		}
	}
	if c.Negate {
		out = append(out, "--negate")
	}
	return strings.Join(out, " ")
}

// shellQuote wraps a value so the suggested command survives a paste into a
// shell. jq expressions are full of characters a shell would eat.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// proveItems lists the bodies the matchers are offered: the sample itself,
// and — for a condition that splits its payload — each item the sample splits
// into.
//
// Both shapes are tried because both are things people save. A sample captured
// from the tool is a whole page, and the matcher will run against its items; a
// sample hand-written to describe what is being waited for is usually a single
// item. Proving against either is enough, and demanding the right one would
// make the mechanism annoying enough to skip, which is the only way it fails.
func proveItems(c config.Condition, body []byte) ([][]byte, error) {
	out := [][]byte{body}
	if c.Items == "" {
		return out, nil
	}
	prog, err := match.CompileProgram("items", c.Items)
	if err != nil {
		return nil, err
	}
	decoded, err := match.Decode(body)
	if err != nil {
		// Not JSON, so it cannot be split — but it can still be matched
		// as it stands, which --regex would do.
		return out, nil //nolint:nilerr // the unsplit sample is still worth proving
	}
	values, err := prog.Outputs(decoded)
	if err != nil {
		// The sample is an item rather than a page, so the splitter has
		// nothing to iterate. The unsplit candidate above covers it;
		// the expression itself was already checked when it compiled.
		return out, nil //nolint:nilerr // a sample that is one item is a valid sample
	}
	for _, v := range values {
		out = append(out, match.Encode(v))
	}
	return out, nil
}

// proveCondition picks the condition whose filter is being proved: the one
// --name selects, or the only one there is. It mirrors how `match -c` selects
// a condition, so the two commands agree.
func proveCondition(rf *runFlags, f *config.File) (string, config.Condition, error) {
	if rf.name != "" {
		c, ok := f.Conditions[rf.name]
		if !ok {
			return "", config.Condition{}, fmt.Errorf("--prove: no condition named %q; this run declares %s",
				rf.name, strings.Join(conditionNames(f), ", "))
		}
		return rf.name, c, nil
	}
	names := conditionNames(f)
	if len(names) != 1 {
		return "", config.Condition{}, fmt.Errorf("--prove: one sample cannot prove %d conditions; "+
			"add --name <condition> to say which filter the sample is for (this run declares %s)",
			len(names), strings.Join(names, ", "))
	}
	return names[0], f.Conditions[names[0]], nil
}

// conditionTarget is the thing a condition observes, which is what --glob
// tests against. It is derived here rather than stored because each source
// keeps it in its own field.
func conditionTarget(c config.Condition) string {
	switch {
	case c.URL != "":
		return c.URL
	case c.Path != "":
		return c.Path
	case len(c.Cmd) > 0:
		return strings.Join(c.Cmd, " ")
	case c.Addr != "":
		return c.Addr
	case c.Tool != "":
		return c.Tool
	case c.Repo != "":
		return c.Repo
	default:
		return ""
	}
}
