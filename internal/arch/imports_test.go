package arch_test

import (
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const module = "github.com/peter-trerotola/monitaurus"

// moduleRoot walks up from the test's directory to the directory holding
// go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find go.mod above the test directory")
		}
		dir = parent
	}
}

// graph is the module's direct import graph: package path -> imported package
// paths within the module.
type graph map[string][]string

// load parses every package in the module and records the in-module packages
// each one imports.
//
// Only non-test imports count. A test file may import anything — testkit
// exists precisely so that tests can reach across layers — but production code
// must respect the layering.
func load(t *testing.T) graph {
	t.Helper()
	root := moduleRoot(t)
	g := graph{}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if path != root && (strings.HasPrefix(name, ".") || name == "testdata") {
			return fs.SkipDir
		}

		// A directory that is not a single Go package — it has no Go
		// files, or holds several packages — contributes no edges to
		// the graph, so its error is expected and ignored.
		pkg, importErr := build.ImportDir(path, 0)
		if importErr != nil {
			return nil //nolint:nilerr // not a package: nothing to add
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		pkgPath := module
		if rel != "." {
			pkgPath = module + "/" + filepath.ToSlash(rel)
		}

		var internal []string
		for _, imp := range pkg.Imports {
			if strings.HasPrefix(imp, module) {
				internal = append(internal, imp)
			}
		}
		sort.Strings(internal)
		g[pkgPath] = internal
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
	if len(g) < 8 {
		t.Fatalf("loaded only %d packages, expected the whole module: %v", len(g), keys(g))
	}
	return g
}

func keys(g graph) []string {
	out := make([]string, 0, len(g))
	for k := range g {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// closure returns every in-module package reachable from pkg, including
// indirectly. Layering has to hold transitively: a source that imports engine
// through two hops has still broken the rule.
func (g graph) closure(pkg string) map[string]bool {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(p string) {
		for _, dep := range g[p] {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			walk(dep)
		}
	}
	walk(pkg)
	return seen
}

// path reconstructs an import chain from pkg to target, for an error message
// that names the offending edge rather than just the endpoints.
func (g graph) path(pkg, target string) []string {
	seen := map[string]bool{pkg: true}
	var walk func(string, []string) []string
	walk = func(p string, trail []string) []string {
		for _, dep := range g[p] {
			if dep == target {
				return append(trail, dep)
			}
			if seen[dep] {
				continue
			}
			seen[dep] = true
			if found := walk(dep, append(trail, dep)); found != nil {
				return found
			}
		}
		return nil
	}
	return walk(pkg, []string{pkg})
}

// TestImportLayering enforces the documented import graph.
func TestImportLayering(t *testing.T) {
	g := load(t)

	p := func(suffix string) string { return module + "/" + suffix }

	forbidden := []struct {
		pkg  string
		deny []string
		why  string
	}{
		{
			pkg:  p("internal/source"),
			deny: []string{p("internal/match"), p("internal/engine"), p("internal/config"), p("cmd/monitaurus")},
			why:  "sources observe; they must not decide or orchestrate",
		},
		{
			pkg:  p("internal/match"),
			deny: []string{p("internal/engine"), p("internal/config"), p("cmd/monitaurus")},
			why:  "matchers decide about one observation; they know nothing of the run",
		},
		{
			pkg:  p("internal/event"),
			deny: []string{p("internal/engine"), p("internal/match"), p("internal/source"), p("internal/config"), p("cmd/monitaurus")},
			why:  "the wire format must not depend on what produced it",
		},
		{
			pkg:  p("internal/secret"),
			deny: []string{p("internal/engine"), p("internal/match"), p("internal/source"), p("internal/config"), p("cmd/monitaurus")},
			why:  "secret resolution is a leaf concern",
		},
		{
			pkg:  p("internal/clock"),
			deny: []string{p("internal/engine"), p("internal/match"), p("internal/source"), p("internal/event"), p("internal/config"), p("cmd/monitaurus")},
			why:  "the clock abstraction is a leaf concern",
		},
		{
			pkg:  p("internal/engine"),
			deny: []string{p("internal/config"), p("cmd/monitaurus")},
			why:  "the engine is configured from above; it must not reach up",
		},
		{
			pkg:  p("internal/testkit"),
			deny: []string{p("internal/engine"), p("internal/config"), p("cmd/monitaurus")},
			why:  "testkit must stay importable by engine tests without a cycle",
		},
	}

	for _, rule := range forbidden {
		if _, ok := g[rule.pkg]; !ok {
			t.Errorf("package %s not found in the module", rule.pkg)
			continue
		}
		reachable := g.closure(rule.pkg)
		for _, bad := range rule.deny {
			if reachable[bad] {
				t.Errorf("%s must not import %s (%s)\n  chain: %s",
					rule.pkg, bad, rule.why, strings.Join(g.path(rule.pkg, bad), " -> "))
			}
		}
	}
}

// TestEverySourceIsALeaf applies the source rule to every source package
// rather than to internal/source alone.
//
// The rule that matters is not "the contract package does not decide" but "no
// *source* decides": a source observes the outside world and emits raw
// observations, and the moment one can reach the matchers or the engine it can
// start deciding what counts, which is the one thing sources must never do.
// Writing it as a sweep means a source added in a later wave is covered on the
// day it lands, instead of on the day somebody remembers to extend a list.
func TestEverySourceIsALeaf(t *testing.T) {
	g := load(t)
	prefix := module + "/internal/source/"

	deny := []string{
		module + "/internal/match",
		module + "/internal/engine",
		module + "/internal/config",
		module + "/cmd/monitaurus",
	}

	var found int
	for pkg := range g {
		if !strings.HasPrefix(pkg, prefix) {
			continue
		}
		found++
		reachable := g.closure(pkg)
		for _, bad := range deny {
			if reachable[bad] {
				t.Errorf("source %s must not import %s (sources observe; they must not decide or orchestrate)\n  chain: %s",
					pkg, bad, strings.Join(g.path(pkg, bad), " -> "))
			}
		}
	}
	if found < 10 {
		t.Errorf("swept only %d source packages; the walk is probably not finding them", found)
	}
}

// TestPushSourceDependenciesAreDeclared pins the dependency sets of the two
// push sources, the way the mcp source's are pinned: both reach outside the
// process in ways the other sources do not — one holds a database connection,
// the other binds a port — so what they are allowed to depend on is worth
// stating rather than inferring.
func TestPushSourceDependenciesAreDeclared(t *testing.T) {
	g := load(t)

	// Neither push source resolves its own credentials: the DSN and the
	// HMAC secret arrive already resolved from the one layer that owns
	// secret resolution, which is why internal/secret is absent here.
	allowed := map[string]bool{
		module + "/internal/source": true,
		module + "/internal/clock":  true,
	}
	for _, name := range []string{"pgsrc", "webhooksrc"} {
		pkg := module + "/internal/source/" + name
		if _, ok := g[pkg]; !ok {
			t.Errorf("package %s not found in the module", pkg)
			continue
		}
		for dep := range g.closure(pkg) {
			if !allowed[dep] {
				t.Errorf("%s reaches %s, which is not in its declared dependency set", pkg, dep)
			}
		}
	}
}

// TestNothingImportsCmd keeps the command package a leaf, so the whole program
// stays usable as a library.
func TestNothingImportsCmd(t *testing.T) {
	g := load(t)
	cmdPrefix := module + "/cmd"

	for pkg, imports := range g {
		if strings.HasPrefix(pkg, cmdPrefix) {
			continue
		}
		for _, imp := range imports {
			if strings.HasPrefix(imp, cmdPrefix) {
				t.Errorf("%s imports %s: nothing may import a command package", pkg, imp)
			}
		}
	}
}

// TestEngineDependenciesAreDeclared pins the engine's allowed dependency set,
// so broadening it is a deliberate edit to this list rather than an accident.
func TestEngineDependenciesAreDeclared(t *testing.T) {
	g := load(t)

	allowed := map[string]bool{
		module + "/internal/clock":       true,
		module + "/internal/event":       true,
		module + "/internal/event/state": true,
		module + "/internal/match":       true,
		module + "/internal/source":      true,
	}
	for dep := range g.closure(module + "/internal/engine") {
		if !allowed[dep] {
			t.Errorf("engine reaches %s, which is not in its declared dependency set", dep)
		}
	}
}

// TestMCPSourceDependenciesAreDeclared pins the mcp source's dependency set.
//
// It is called out separately from the generic source rule because this is the
// one source that shares a protocol with a package of monitaurus's own:
// internal/mcp is the server role, mcpsrc is the client role, and nothing may
// make them depend on each other. Keeping the set explicit means broadening it
// is an edit to this list rather than an accident.
func TestMCPSourceDependenciesAreDeclared(t *testing.T) {
	g := load(t)
	pkg := module + "/internal/source/mcpsrc"
	if _, ok := g[pkg]; !ok {
		t.Fatalf("package %s not found in the module", pkg)
	}

	allowed := map[string]bool{
		module + "/internal/source": true,
		module + "/internal/clock":  true,
		module + "/internal/secret": true,
	}
	for dep := range g.closure(pkg) {
		if !allowed[dep] {
			t.Errorf("%s reaches %s, which is not in its declared dependency set", pkg, dep)
		}
	}
}

// TestTheTwoMCPPackagesDoNotDependOnEachOther keeps the client and server
// roles independent in both directions, so neither can be made to import the
// other by a convenience that looked harmless.
func TestTheTwoMCPPackagesDoNotDependOnEachOther(t *testing.T) {
	g := load(t)
	server := module + "/internal/mcp"
	client := module + "/internal/source/mcpsrc"

	for _, pair := range [][2]string{{server, client}, {client, server}} {
		if g.closure(pair[0])[pair[1]] {
			t.Errorf("%s must not import %s\n  chain: %s",
				pair[0], pair[1], strings.Join(g.path(pair[0], pair[1]), " -> "))
		}
	}
}

// TestNoPackageImportsItsOwnTree catches the import cycle that would otherwise
// show up only as a confusing build failure in a later wave.
func TestNoSelfImport(t *testing.T) {
	g := load(t)
	for pkg, imports := range g {
		for _, imp := range imports {
			if imp == pkg {
				t.Errorf("%s imports itself", pkg)
			}
		}
	}
}
