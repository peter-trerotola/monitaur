// Package arch holds no code. It exists to host the architecture test that
// enforces montitaur's import graph.
//
// The layering is a design constraint, not a convention:
//
//	cmd -> config -> engine -> {source, match, event, secret}
//
// Sources stay dumb: they may not import match or engine, which is what keeps
// "observe the world" and "decide what it means" separable and separately
// testable. Nothing imports cmd, so the whole program stays usable as a
// library. The test in this package parses the real import graph and fails if
// an edge appears that the layering forbids.
package arch
