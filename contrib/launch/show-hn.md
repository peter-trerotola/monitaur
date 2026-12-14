# Show HN

## Title (72 chars)

```
Show HN: Montitaur – let AI agents wait for events without burning tokens
```

Alternates, all <= 80 chars:

- `Show HN: Montitaur – a CLI so AI agents can wait for events, not poll for them` (79)
- `Show HN: Montitaur – block until something happens, then exit with a code` (74)

## URL

`https://github.com/peter-trerotola/montitaur`

## Body

The thing that annoyed me into writing this: an agent that needs to wait for CI
has no way to wait. It polls. And a poll is not free the way a poll in a shell
script is free — every iteration is a tool call, and every tool call's result
goes into the context window and gets re-read on the next turn.

Rough arithmetic for a 30-second poll loop with a ~2k-token round trip (the
command, its JSON output, the model's one-line "still running, I'll check
again"): 120 iterations an hour, ~240k tokens an hour, to learn one bit of
information. A 40-minute deploy spends most of a context window finding out
that the deploy took 40 minutes. Montitaur spends zero tokens while blocked,
because the agent is not in the loop — one process is, and the agent is woken
by its exit.

So: `montitaur wait` blocks until a condition actually holds, then exits with
a code that says what happened and prints one NDJSON line describing it.

```
$ montitaur wait http --url http://127.0.0.1:9477/health --status 2xx --timeout 10m
{"event":"open","ts":"2026-12-11T03:50:40.725352Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:40.731497Z","seq":1,"condition":"default",
 "source":"http","target":"http://127.0.0.1:9477/health","matched":{"default":"true"},
 "extracted":{"status":"200"},"payload":{"status":"ok"}}
{"event":"done","ts":"2026-12-11T03:50:40.731565Z","exit_code":0,"reason":"matched"}
$ echo $?
0
```

Ten-second demo you can run without a server:

```sh
go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest

# in one shell
montitaur wait file --path /tmp/log.txt --regex 'deploy complete' --timeout 5m

# in another
echo 'deploy complete' >> /tmp/log.txt
```

The first shell returns immediately with exit 0 and the matching line as an
event. Nothing polled anything; the file watch is fsnotify.

### What actually exists

Eight sources, which are the compiled-in set (`montitaur sources` prints them
and their flags as JSON, generated from the flag definitions themselves, and is
the authority if the README and the binary ever disagree):

- `file` — a file, directory or doublestar glob, via filesystem notifications,
  reporting new lines or whole-file content; `--poll` falls back to stat
- `exec` — run a command on an interval, match its output
- `http` — poll an endpoint, match status and/or body
- `sse` — hold a server-sent-events stream open and match frames
- `ws` — hold a websocket open, with liveness pings and `--send` re-sent after
  every reconnect so the subscription survives one
- `grpc` — follow a server stream or poll a unary method, with the method
  described at run time from server reflection or a `protoc` descriptor file
  and no generated code anywhere
- `mcp` — call a tool on any Model Context Protocol server every interval and
  match its result, so Slack, Linear, Jira, Sentry, Grafana and anything else
  with a server are waitable without a source per service. Start it locally
  (`--server-cmd`), reach an endpoint (`--url`), or reuse a server your agent
  already has configured (`--config-ref ~/.claude.json#linear`)
- `github` — checks, reviews, comments, workflow runs or releases, over the
  `gh` CLI's existing credentials or the REST API, one API call per tick

Each source accepts only the matchers its observations can answer, and for the
*discrete* ones (`file`, `sse`, `ws`, `github`) a matcher is optional — "wait
until this file changes at all" is already a complete condition.

Matchers: `--regex`, `--jq` (gojq), `--jsonpath`, `--css` (goquery), `--glob`,
plus `--status` for HTTP (`2xx`, `200-204`). One body matcher per condition, by
design — the config validator rejects two. `--negate` inverts. `--extract
name=expr` pulls fields onto the event. `--debounce`, `--count`, `--any`/`--all`
across several conditions from a YAML/JSON config, `--keepalive`,
`--max-payload`.

The contract is the point, more than any individual source. Exit codes:

| 0 | matched, or clean shutdown |
| 1 | runtime error |
| 2 | usage or configuration error |
| 3 | a source gave up (unrecoverable) |
| 75 | timed out in `--resumable` mode, run state kept |
| 124 | timed out |

Events are NDJSON, one per line, six types: `open`, `match`, `done`, `error`,
`log`, `keepalive`. `log` and `error` go to stderr, so stdout stays a clean
NDJSON stream you can pipe straight into a parser. They're golden-file tested,
so the shape is something you can parse against rather than scrape, and the
schema is additive-only — a release may add a field, never remove or repurpose
one.

`--run-id` plus `--resumable` gives at-least-once delivery. A run that times
out keeps its unacknowledged events; resuming the same run id re-emits them
with `"replay":true` and a monotonic `seq`, and `--ack N` moves the cursor so
they stop coming. That makes the consumer's job idempotent-by-sequence instead
of hoping the process never dies.

Credentials are references, never values in argv: `--token env:GITHUB_TOKEN`,
or `file:`, `cmd:`, `keychain:`, `stdin:`. Resolved values are registered with
a redactor that rewrites them out of events, stderr and the on-disk state file,
so a token echoed back in a response body comes out as
`"Bearer [redacted:GITHUB_TOKEN]"`. The config linter refuses a credential
pasted in literally and tells you which scheme to move it to. A world-readable
credential file gets a warning.

There is a Claude Code plugin in `contrib/claude-code` with two hooks. A `Stop`
hook won't let the agent end its turn while a wait it registered is still
outstanding and unacknowledged, which is the actual failure mode — the agent
starts a background wait and then cheerfully says "I've started the deploy
check!" and stops. A `PreToolUse` hook on Bash denies hand-rolled polling loops
(`while true; do sleep 5; curl ...; done`) and replies with the equivalent
`montitaur wait` invocation. Both fail open: anything they can't parse exits 0
and prints nothing, because a broken hook is worse than no hook.

`montitaur serve` is an MCP server over stdio (no network listener) exposing
`watch_start`, `watch_result`, `watch_cancel`, `watch_list`, for agents that
would rather have a tool call than a subprocess.

Single static binary, CGO off, Go 1.25. CI runs tests on Linux, macOS and
Windows. Longer docs in the repo: `docs/cookbook.md` is a recipe per
source/matcher pairing with the output each produces, `docs/schema.md` is the
envelope and exit-code reference plus the replay semantics, and
`docs/security.md` covers the credential schemes and what redaction reaches.

### Limitations, honestly

- **Half the sources still poll.** `http`, `exec`, `github` and `grpc` in
  `--mode poll` do not make polling disappear; they move the loop out of the
  agent's context window and into one process. The token saving is real and the
  network traffic is unchanged. `file`, `sse`, `ws`
  and `grpc` in `--mode stream` are genuinely event-driven.
- **Eight sources.** If you need one that isn't there, `exec` plus `--jq`
  covers a lot of it.
- One body matcher per condition. Compose with several conditions and `--all`.
- The Bash guard is a heuristic over shell shape and deliberately conservative,
  since a wrong deny costs a tool call the agent meant to make. It allows bare
  `sleep`, `kubectl wait`, and `while read`.
- The hook registry: `register`/`ack`/`list` run in the agent's shell, where
  the runtime's session id isn't available, so they share one registry named
  `default` unless you set `MONTITAUR_HOOK_SESSION`. Concurrent agents on one
  machine need that set.
- No adoption to report. This is the first tagged release.

### Prior art

[wait4x](https://github.com/wait4x/wait4x) (~1.4k stars as of Dec 2026) is the
closest thing and is good at what it does: readiness checks for a known set of
services, mostly "is Postgres up yet". Montitaur is aimed one step past
readiness — arbitrary conditions over a stream, a structured event describing
*what* matched, and a delivery contract. If you want "block until my database
accepts connections", use wait4x; it's smaller and more direct.

[watchexec](https://github.com/watchexec/watchexec) is the file-watching
ancestor, but it exists to *run* something on change. Montitaur exits on
change and tells you what it saw, which is the shape a calling agent needs.

[ntfy](https://github.com/binwiederhier/ntfy) (~36k as of Dec 2026) and
[changedetection.io](https://github.com/dgtlmoon/changedetection.io) are
solving different problems — notifying humans, and watching web pages for
humans. ntfy in particular **composes** rather than competes: point
`montitaur wait sse --url https://ntfy.sh/mytopic/sse --jq ...` at a topic and
ntfy becomes a source, so anything that can already POST to ntfy can wake an
agent. I'd rather be a good consumer of ntfy than a bad reimplementation of it.

There are a handful of agent-wait helpers on GitHub, all sitting at 0-2 stars
with no packaging. I don't think the idea is novel; I think it hasn't been
built as a contract yet.

Code is MIT. Interested in what sources people actually want, and in holes in
the exit-code/event contract while it's still cheap to change.

---

## Posting notes (not part of the post)

- Post Tue-Thu, 08:00-10:00 ET. Submit the GitHub URL, body as a text comment
  immediately after.
- Do not editorialize the title further; HN moderators rewrite hype.
- README's old "under construction / subcommands are stubs" banner is gone as
  of the docs rewrite — verified. Re-read README.md once more before posting
  anyway, since the post and the README must agree on the source list.
- Source count is load-bearing in this post. Re-run `montitaur sources` right
  before posting and fix the number if a source landed or left.
