// Package docs holds montitaur's prose documentation and the contract test
// that keeps it honest.
//
// There is no code here. The package exists so that cookbook_test.go is a
// normal Go test package: the test parses docs/cookbook.md, extracts every
// command fence marked with an HTML comment of the form
//
//	<!-- test: name [mode] -->
//
// and runs it against local fakes, so a recipe that stops working — a flag
// that is renamed, a source that is removed, an exit code that changes — fails
// the build rather than quietly misleading a reader.
package docs
