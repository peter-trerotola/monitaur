// Package mcpsrc observes the outside world by calling a tool on a Model
// Context Protocol server on a fixed interval and reporting what it returned.
//
// Every tick calls one tool once and emits exactly one [source.Observation]:
// the tool's result as the body, with the server name, the negotiated protocol
// version, the call's wall-clock duration and the result's isError flag in
// Meta. A tool that reports failure is not an error — it is an observation,
// and matchers decide what it means, exactly as a non-zero exit is an
// observation in execsrc. Only a server that cannot be reached as configured
// is a [source.FatalError]: a tool that does not exist, a credential the
// server refuses twice, a transport that will never connect.
//
// Two transports are supported. [Config.ServerCmd] (or [Config.ServerArgv])
// starts a local server and speaks newline-delimited JSON-RPC over its stdin
// and stdout, which is the stdio transport nearly every MCP server ships.
// [Config.URL] speaks the streamable-HTTP transport with a static credential,
// sent as a bearer token or in whatever header [Config.Headers] names.
//
// Not in this version: resource subscriptions (notifications/resources/updated
// as a push source instead of a poll) and the OAuth 2.1 authorization flow
// that remote connectors use. Both are additive — a new flag and a new
// transport — and neither changes the observation shape. A server needing
// interactive OAuth is refused with that said out loud rather than attempted
// and failed; see [LoadConfigRef].
//
// # A note on the two "mcp" packages
//
// montitaur is on both ends of this protocol, and the two packages are named
// for what they do rather than for the protocol they share:
//
//   - internal/mcp is the *server* role: it exposes montitaur itself as an
//     MCP server, so an agent can call `wait` as a tool.
//   - internal/source/mcpsrc, this package, is the *client* role: it calls
//     somebody else's MCP server as an event source.
//
// The asymmetry in the names — `mcp` for the server, `mcpsrc` for the client —
// is the source-package suffix every other source carries (httpsrc, ghsrc,
// filesrc), not a statement about which role is primary.
//
// The package contains no retry or backoff policy; the engine owns that.
package mcpsrc
