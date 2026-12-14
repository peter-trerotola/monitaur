package match

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
	"github.com/peter-trerotola/montitaur/internal/source"
)

// CSSSpec describes a [CSSMatcher].
type CSSSpec struct {
	// Selector is a CSS selector applied to the HTML body. The observation
	// matches when it selects at least one node.
	Selector string
	// Extractors name extra fields, each Expr being a CSS selector,
	// optionally suffixed with "@attr" to read an attribute instead of the
	// node's text.
	Extractors []NamedExtractor
}

// CSSMatcher matches a CSS selector against an HTML body. When it matches, the
// first selected node's trimmed text is stored in [Verdict].Extracted under
// [ScalarExtractField].
type CSSMatcher struct {
	sel     cascadia.Selector
	raw     string
	extract []cssExtract
}

type cssExtract struct {
	name string
	sel  cascadia.Selector
	attr string
}

func compileSelector(what, expr string) (cascadia.Selector, error) {
	sel, err := cascadia.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("css matcher: %s %q: %w", what, expr, err)
	}
	return sel, nil
}

// CompileCSS compiles spec into a ready matcher, reporting invalid selectors.
func CompileCSS(spec CSSSpec) (*CSSMatcher, error) {
	if strings.TrimSpace(spec.Selector) == "" {
		return nil, fmt.Errorf("css matcher: empty selector")
	}
	sel, err := compileSelector("selector", spec.Selector)
	if err != nil {
		return nil, err
	}
	if err := validateExtractorNames(KindCSS, spec.Extractors); err != nil {
		return nil, err
	}
	m := &CSSMatcher{sel: sel, raw: spec.Selector}
	for _, ne := range spec.Extractors {
		selExpr, attr := ne.Expr, ""
		if i := strings.LastIndex(ne.Expr, "@"); i >= 0 {
			selExpr, attr = strings.TrimSpace(ne.Expr[:i]), strings.TrimSpace(ne.Expr[i+1:])
			if selExpr == "" || attr == "" {
				return nil, fmt.Errorf("css matcher: extractor %q: want selector@attr", ne.Name)
			}
		}
		s, cErr := compileSelector("extractor "+ne.Name, selExpr)
		if cErr != nil {
			return nil, cErr
		}
		m.extract = append(m.extract, cssExtract{name: ne.Name, sel: s, attr: attr})
	}
	return m, nil
}

// Match implements [Matcher]. An empty body never matches; an unparseable one
// is an error.
func (m *CSSMatcher) Match(obs source.Observation) (Verdict, error) {
	if len(obs.Body) == 0 {
		return Verdict{}, nil
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(obs.Body))
	if err != nil {
		return Verdict{}, fmt.Errorf("css matcher: parsing HTML: %w", err)
	}
	nodes := doc.FindMatcher(m.sel)
	if nodes.Length() == 0 {
		return Verdict{}, nil
	}
	extracted := setExtracted(nil, ScalarExtractField, strings.TrimSpace(nodes.First().Text()))
	for _, x := range m.extract {
		sel := doc.FindMatcher(x.sel)
		if sel.Length() == 0 {
			continue
		}
		first := sel.First()
		if x.attr != "" {
			if v, ok := first.Attr(x.attr); ok {
				extracted = setExtracted(extracted, x.name, v)
			}
			continue
		}
		extracted = setExtracted(extracted, x.name, strings.TrimSpace(first.Text()))
	}
	return Verdict{Matched: true, Extracted: extracted}, nil
}
