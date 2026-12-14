// Package livetest holds the functional suite that runs the real binary
// against the real internet.
//
// Everything in it is behind the `live` build tag, so the normal build, `go
// vet ./...` and `go test ./...` never compile it and never reach the network.
// Run it deliberately:
//
//	go test -tags live ./livetest/ -v
//
// What it is for: the unit and contract suites prove montitaur is
// self-consistent against fakes montitaur itself wrote. They cannot notice
// that GitHub changed a field name, that an SSE endpoint started sending
// comments montitaur does not skip, or that a dependency's TLS defaults
// stopped working. Only a real call notices that, and the nightly workflow in
// .github/workflows/live.yml is where it happens. That job is allowed to be
// red: a failure there means the world changed, which needs a human, not a
// blocked merge.
//
// Every test skips with a reason rather than failing when what it needs is
// absent — no network, no credential, a service that is down — because a suite
// that cannot distinguish "montitaur is broken" from "the café wifi is
// broken" reports nothing useful.
//
// This file carries no build tag, so the directory is still a package the
// toolchain can load. Without it, `go vet ./...` would report that build
// constraints exclude every Go file here.
package livetest
