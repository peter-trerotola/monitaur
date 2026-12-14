# MCP registry submissions

Everything here describes `montitaur serve`, which speaks MCP over
newline-delimited JSON-RPC 2.0 on stdin/stdout. There is **no network
listener** and no remote/HTTP transport, so every listing is a local stdio
server. Verified protocol version advertised on `initialize`: `2025-06-18`.

## The tool surface (one source of truth — reuse this everywhere)

| Tool | One-line description |
| --- | --- |
| `watch_start` | Start waiting for something to happen and return immediately with a watch id. |
| `watch_result` | Report a watch's status; a finished watch reports its exit code, its reason and the match events it produced. With `wait=true` the call blocks until the watch finishes. |
| `watch_cancel` | Cancel a running watch and report how it ended. |
| `watch_list` | List every watch this session started, with its status. |

Arguments:

- `watch_start` — `config` (required; an inline condition object, a full
  configuration document with a top-level `conditions` map, or the document
  body as a JSON or YAML string), `timeout` (optional Go duration such as
  `"30s"` or `"2m30s"`; overrides the document's own timeout, omit to wait
  forever).
- `watch_result` — `watch_id` (required), `wait` (boolean, default `false`).
- `watch_cancel` — `watch_id` (required).
- `watch_list` — no arguments.

All input schemas set `additionalProperties: false`, so a misspelled argument
is reported rather than ignored. Results carry both a human-readable text
content block and `structuredContent`. A client disconnect cancels every watch
the session started and exits 0.

Conditions are expressed over the eight compiled-in sources — `http` (poll an
endpoint), `file` (a path, directory or doublestar glob via filesystem
notifications), `exec` (run a command on an interval), `sse` (hold a
server-sent-events stream open), `ws` (hold a websocket open), `grpc` (follow a
server stream or poll a unary method), `mcp` (call a tool on any Model Context Protocol
server) and `github` (checks, reviews, comments, workflow runs or
releases) — with `regex`, `jq`, `jsonpath`, `css` and `glob` body matchers
plus `status` for HTTP, each source accepting only the matchers its
observations can answer.

---

## 1. Official registry (modelcontextprotocol/registry) — `server.json` draft

Submit per the registry's current publishing flow (`mcp-publisher` CLI with
GitHub-based namespace authentication for the `io.github.peter-trerotola/*`
namespace). Re-check the live schema URL before publishing; the `$schema`
pinned below is the shape this draft was written against.

```json
{
  "$schema": "https://static.modelcontextprotocol.io/schemas/2025-09-29/server.schema.json",
  "name": "io.github.peter-trerotola/montitaur",
  "description": "Wait for external events instead of polling them: start a watch on an HTTP endpoint, file, command, SSE stream or any MCP server's tools and collect its result as a tool call.",
  "version": "1.0.0",
  "repository": {
    "url": "https://github.com/peter-trerotola/montitaur",
    "source": "github"
  },
  "websiteUrl": "https://montitaur.dev",
  "packages": [
    {
      "registryType": "oci",
      "registryBaseUrl": "https://ghcr.io",
      "identifier": "ghcr.io/peter-trerotola/montitaur",
      "version": "1.0.0",
      "transport": {
        "type": "stdio"
      },
      "runtimeArguments": [
        {
          "type": "positional",
          "value": "serve",
          "isRequired": true,
          "description": "Run as an MCP server on stdio."
        }
      ]
    }
  ]
}
```

Notes on this draft, to settle before publishing:

- The registry wants an installable artifact. Go source installs
  (`go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest`) are
  not one of its package registry types, so the OCI image published to ghcr is
  the right anchor — **this makes "enable ghcr and push the image" a hard
  prerequisite** (see domain-and-remote.md).
- `websiteUrl` assumes `montitaur.dev` resolves. Drop the field rather than
  point it at a domain that 404s.
- `version` must match the released tag exactly. Bump both together on every
  release.

Publish, once `server.json` is at the repo root and the release is live:

```sh
mcp-publisher login github
mcp-publisher publish
```

---

## 2. Glama-style listing (glama.ai/mcp/servers)

Glama indexes MCP servers from GitHub automatically and ranks on repo quality;
the practical work is making the repo legible rather than filling a form. If
there is a submit/claim flow, use this text.

**Name:** `montitaur`

**Tagline (<= 100 chars):**

```
Let agents wait for external events instead of polling them.
```

**Description:**

```
montitaur is a single static Go binary that blocks until something happens in
the outside world and then reports exactly what happened. As an MCP server over
stdio it exposes four tools: start a watch and get an id back immediately, poll
or block for its result, cancel it, or list what is outstanding.

An agent that polls pays for every iteration twice — once as a tool call and
again as context it re-reads on each later turn. A watch costs one call to start
and one to collect, with nothing in between.

Conditions are expressed over eight sources: an HTTP endpoint polled until its
status or body matches, a file, directory or glob watched via filesystem
notifications, a command run on an interval, a server-sent-events stream or a
websocket held open, a gRPC server stream followed or a unary method polled, a
any MCP server's tool called on an interval, or GitHub polled for checks,
reviews, comments, workflow runs or releases. Matchers are
regular expressions, jq, JSONPath, CSS selectors, globs and HTTP status ranges,
and named fields can be extracted onto the result.

Credentials are passed as references (env:, file:, cmd:, keychain:, stdin:)
rather than values, and resolved secrets are redacted out of every event and log
line. There is no network listener: stdio only, and a client disconnect cancels
every watch the session started.
```

**Categories/tags:** `developer-tools`, `monitoring`, `ci-cd`, `automation`, `cli`

**Language:** Go &nbsp;·&nbsp; **License:** MIT &nbsp;·&nbsp; **Transport:** stdio (local)

**Install / run:**

```sh
go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest
montitaur serve
```

---

## 3. PulseMCP-style listing

**Server name:** `montitaur`

**Short description (one sentence):**

```
Waits for an HTTP endpoint, file, command, SSE stream or any MCP server's tool to satisfy a condition, so an agent spends no tokens while blocked.
```

**Long description:**

```
montitaur turns waiting into a tool call. watch_start begins waiting for a
condition and returns a watch id immediately; watch_result reports the outcome —
exit code, reason and the matching events — either as a status check or blocking
until the watch finishes. watch_cancel stops one, and watch_list shows what this
session has running.

Conditions cover eight sources: HTTP endpoints polled until the status or body
matches, files, directories or globs watched through filesystem notifications,
commands run on an interval, server-sent-events streams and websockets held
open, gRPC server streams followed or unary methods polled, MCP tools called or
threads over socket mode, and GitHub checks, reviews, comments, workflow runs
or releases. Matching is by regular expression, jq,
JSONPath, CSS selector, glob or HTTP status range, and extracted fields can be
attached to the result.

It runs as a single static binary over stdio with no network listener, passes
credentials as references instead of values, and redacts resolved secrets out of
everything it emits.
```

**Use cases:**

- Wait for a CI run or PR check to finish instead of re-checking it every turn
- Wait for a deploy's health endpoint to return the right JSON
- Wait for a log file to show a line, or a build artifact to appear
- Wait for a human to reply in Slack before proceeding, via a Slack MCP server
- Turn an ntfy topic into an agent trigger via its SSE endpoint

**Config snippet for client docs (Claude Desktop / generic MCP client):**

```json
{
  "mcpServers": {
    "montitaur": {
      "command": "montitaur",
      "args": ["serve"]
    }
  }
}
```

If the binary is not on `PATH`, use its absolute path as `command`.

---

## 4. Other directories worth a listing

- [ ] **mcp.so** — same text as the PulseMCP block.
- [ ] **Smithery** — expects a hosted/containerised server; use the ghcr image
      if it accepts stdio-over-container, otherwise skip. Do not claim a remote
      transport that doesn't exist.
- [ ] **Cline / Continue / Zed MCP directories** — the config snippet above is
      all these need.
- [ ] **awesome-mcp-servers** — this is an awesome-list PR, not a registry;
      see awesome-lists.md.

## Pre-submission checklist

- [ ] `v1.0.0` tagged and released
- [ ] ghcr image published (required by the official registry draft above)
- [ ] `server.json` committed at the repo root, `version` matching the tag
- [ ] `montitaur serve` verified against a real client, not only by hand
- [ ] README documents `serve` and the four tools
- [ ] `montitaur.dev` resolves, or `websiteUrl` removed from `server.json`
- [ ] Every description here re-read against `montitaur serve --help` and
      `tools/list` output — no tool renamed, none added
