// Package mcp exposes montitaur as a Model Context Protocol server, so an
// agent can call `wait` as a tool instead of shelling out to the binary.
//
// The server speaks JSON-RPC 2.0 over stdio with newline-delimited messages,
// which is what the MCP stdio transport prescribes: one JSON object per line,
// no framing headers. It implements the lifecycle (initialize, the
// initialized notification, ping) and the tools surface (tools/list,
// tools/call). Unknown notifications are ignored, as the specification
// requires; an unknown method is answered with -32601.
//
// Four tools wrap one engine run each:
//
//	watch_start   start a run from an inline condition or a config document
//	watch_result  report a run's status and the match events it produced
//	watch_cancel  cancel a run and report how it ended
//	watch_list    list every run this session started
//
// The package deliberately knows nothing about how a run is assembled from a
// document: the command layer injects a [RunFunc] that walks the same
// config -> secrets -> matchers -> sources path the CLI does, which is both
// what keeps secret resolution and redaction identical to `montitaur wait`
// and what keeps the import graph pointing one way (see internal/arch).
//
// # A note on the two "mcp" packages
//
// montitaur sits on both ends of this protocol, and the two packages are
// named for what they do rather than for the protocol they share:
//
//   - internal/mcp, this package, is the *server* role: montitaur exposed as
//     an MCP server, so an agent can call `wait` as a tool.
//   - internal/source/mcpsrc is the *client* role: somebody else's MCP server
//     called as an event source, which is `montitaur wait mcp`.
//
// The asymmetry in the names — `mcp` here, `mcpsrc` there — is the suffix
// every source package carries (httpsrc, ghsrc, filesrc), not a statement
// about which role is primary. The two share no code and, by the rule in
// internal/arch, may not import each other: one speaks the protocol to serve
// it and the other to consume it, and the JSON-RPC plumbing each needs is
// different enough that a shared layer would fit neither.
package mcp
