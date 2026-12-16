# monitaur

**🦖 The dinosaur that eats everything and spits out only what you want.**
monitaur devours every event stream it can reach — **any MCP server's tools**,
http, files, commands, sse, websockets, grpc, github, Postgres `LISTEN` and
inbound webhooks — and emits only the events that match, as NDJSON.

[![CI](https://github.com/peter-trerotola/monitaur/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/peter-trerotola/monitaur/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/peter-trerotola/monitaur.svg)](https://pkg.go.dev/github.com/peter-trerotola/monitaur)
[![Release](https://img.shields.io/github/v/release/peter-trerotola/monitaur?sort=semver)](https://github.com/peter-trerotola/monitaur/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Wait for external events without burning agent tokens.

`monitaur` is a single-binary Go CLI that blocks until something happens in
the outside world — someone comments on a Linear issue, a PR goes green, an HTTP
endpoint answers, a file grows a line — and then reports what happened as one
NDJSON event. An agent pays for the answer instead of paying for a polling
loop.

Anything with an **MCP server** — Linear, GitHub, Jira, Sentry, Grafana,
Postgres, your own — is waitable without writing a source, which makes
`mcp` the widest of the ten and usually the one you want. One honest exception:
Slack has no workable headless MCP path today — its common server is a
claude.ai remote connector behind interactive OAuth — so don't plan on it.

## The 10-second demo

Wait for the next comment on a Linear issue, through the MCP server your
agent already has configured. The first poll baselines the backlog, so nothing
is replayed; the next new message ends the wait:

```console
$ monitaur wait mcp --config-ref ~/.claude.json#linear \
    --tool list_comments --args '{"issueId":"ENG-4821"}' \
    --items '.comments[]' --key .id --cursor .createdAt --emit new \
    --timeout 4h
{"event":"open","ts":"2026-12-12T05:02:44.610Z","condition":"default"}
{"event":"match","ts":"2026-12-12T05:06:11.204Z","seq":1,"condition":"default","source":"mcp","target":"list_comments@linear-mcp-server","matched":{"default":"true"},"item_key":"c-303","cursor":"2026-12-12T05:06:09Z","untrusted":true,"payload":{"id":"c-303","body":"ship it","createdAt":"2026-12-12T05:06:09Z","user":{"name":"alex"}}}
{"event":"done","ts":"2026-12-12T05:06:11.204Z","exit_code":0,"reason":"matched"}
$ echo $?
0
```

No webhook to host, no custom integration, no dedupe wrapper to write. The
same four flags work against any tool that returns a list — see
[the cookbook](docs/cookbook.md#watch-a-chat-for-new-messages-only).

Or wait for a line to appear in a log file:

```console
$ monitaur wait file --path /tmp/app.log --regex 'ERROR' --timeout 10m
{"event":"open","ts":"2026-12-11T03:49:24.858496Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:49:26.194549Z","seq":1,"condition":"default","source":"file","target":"/tmp/app.log","matched":{"default":"true"},"payload":"ERROR boom"}
{"event":"done","ts":"2026-12-11T03:49:26.194597Z","exit_code":0,"reason":"matched"}
$ echo $?
0
```

Wait for a pull request's checks to go green, by running `gh` on an interval
and asking a jq question about its output:

```console
$ monitaur wait exec \
    --cmd 'gh pr checks 1234 --json name,state' \
    --jq 'length > 0 and all(.[]; .state == "SUCCESS")' \
    --extract name='.[0].name' \
    --interval 30s --timeout 30m
{"event":"open","ts":"2026-12-11T03:49:32.050792Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:49:33.063675Z","seq":1,"condition":"default","source":"exec","target":"gh pr checks 1234 --json name,state","matched":{"default":"true"},"extracted":{"name":"build"},"payload":[{"name":"build","state":"SUCCESS"}]}
{"event":"done","ts":"2026-12-11T03:49:33.063706Z","exit_code":0,"reason":"matched"}
$ echo $?
0
```

One process, one answer, one line to parse. On timeout the exit code is 124 and
nothing else changes about how you read it.

## Four kinds of vigilance

Waiting is not one question. monitaur answers four, and the last three are
the ones a polling loop cannot express at all:

```sh
# presence — the thing happened
monitaur wait file --path app.log --regex ERROR

# absence — the thing did NOT happen, and that is the news
monitaur wait exec --cmd 'gh run list --limit 1 --json status' --jq '.[0].status=="completed"' --absent --window 30m

# rate — it happened enough times to matter
monitaur wait file --path app.log --regex ERROR --min-count 5 --window 10m

# push — it came to us; nothing polled anything
monitaur wait pg --dsn env:DATABASE_URL --listen deploys --jq '.env=="prod"'
```

`--absent` fires when nothing matched for a whole window and any match resets
it — a dead man's switch, and `wait` exits 0 because the silence *is* the
awaited event. `--min-count` fires on the Nth match inside a sliding window,
carrying `count`. Both are engine primitives, so they work on every source,
push ones included.

## Install

```sh
go install github.com/peter-trerotola/monitaur/cmd/monitaur@latest
monitaur version
```

Other channels, all built by the release pipeline:

```sh
# Homebrew (available at v1.0 — the tap is published with the first release)
brew install peter-trerotola/monitaur/monitaur

# Docker (available at v1.0)
docker run --rm ghcr.io/peter-trerotola/monitaur:latest version

# Debian/Ubuntu (available at v1.0)
sudo dpkg -i monitaur_linux_amd64.deb

# Fedora/RHEL (available at v1.0)
sudo rpm -i monitaur_linux_amd64.rpm

# Windows, Scoop (available at v1.0)
scoop bucket add monitaur https://github.com/peter-trerotola/scoop-monitaur && scoop install monitaur
```

`go install` works today against any commit. The Homebrew tap, the Scoop
bucket, the `ghcr.io` image and the `.deb`/`.rpm` packages are produced by the
release workflow, so they exist from the first tagged release onward; download
the `.deb`/`.rpm` from the release's asset list, whose exact file names that
release fixes.

## Commands

```sh
monitaur wait  <source> [flags]   # block until a condition holds, then exit
monitaur watch <source> [flags]   # report every match until stopped
monitaur wait -c run.yaml --any   # the same, from a config file
monitaur match --jq '.ok'         # try a matcher set on a sample, right now
monitaur check -c run.yaml        # validate a config file, run nothing
monitaur poke <run-id> --check    # control a live wait from another terminal
monitaur ps                       # list live and resumable waits
monitaur resume <run-id>          # re-arm a stopped wait from its record
monitaur sources                  # the compiled-in sources, as JSON
monitaur skill                    # print the agent guide; `install` writes it
monitaur hook pretooluse          # answer an agent hook on stdin
monitaur serve                    # MCP over stdio
```

`match` is the one command that observes nothing: it answers the question a
`wait` would answer, against a payload you already have, so a wrong `--jq`
costs a second instead of a whole `--timeout`. The matcher flags are the same
ones `wait` takes, so a filter proved there pastes into the wait unchanged.

## Supervision: poke, ps, resume

A wait started with `--run-id` (or `--resumable`, which implies one) is
*supervised*: it records its exact invocation in the state directory and
listens on a private unix socket beside its state file. Three commands speak
to that record — there is **no daemon**; each run supervises itself and the
commands below are ordinary one-shot processes.

```sh
monitaur poke deploy --check          # poll NOW, skip the rest of the interval
monitaur poke deploy --stop           # graceful stop: exit 75, state kept
monitaur poke deploy --reset --yes    # forget the delivery cursor (destructive)
monitaur poke deploy --inject '{"state":"done"}'  # synthetic event for testing
monitaur ps                           # live and resumable waits, as a table
monitaur ps --json                    # the same, one NDJSON object per run
monitaur resume deploy                # re-arm from the recorded argv
monitaur resume --all                 # re-arm everything (what a boot unit runs)
monitaur resume --all --dry-run       # show what would be re-armed
```

An injected event travels the normal matcher path but is marked
`"synthetic":true` on the wire, takes no sequence number, advances no cursor,
feeds no recurrence count and never satisfies the run — it exists to test the
filter and whatever consumes the stream, not to fake an outcome.

The socket is the **only** control path, and it is reachable only by your own
user (0600, ownership-checked before a byte is spoken). Payloads are data,
never instructions: nothing a source observes — no webhook body, no chat
message, no HTTP response — can poke, stop, reset or inject into a run.

`resume` executes a recorded command line, so it refuses any record that is
not your private 0600 file or whose argv carries a **literal** secret; by-
reference credentials (`env:`, `file:`, `cmd:`, `keychain:`, `keyring:`,
`stdin:`) are exactly why references exist. Recipes for re-arming every wait
at login with a launchd agent or a systemd user unit live in
[docs/cookbook.md](docs/cookbook.md) — recipes, not shipped units.

## Use with Claude Code

Two levels of integration, both optional:

**Just the skill** — teaches the agent the background-wait pattern. One
command, done:

```
monitaur skill install
```

That writes the guide to `~/.claude/skills/monitaur/SKILL.md`, where
Claude Code picks it up automatically in every project. Read it first
with `monitaur skill`, and update it after upgrades with
`monitaur skill install --force`.

**The full plugin** — the skill plus two hooks: a Stop hook that keeps
the agent's turn alive while a registered wait is unacknowledged, and a
PreToolUse hook that refuses hand-rolled `while … sleep` polling loops.
Install it from [contrib/claude-code](contrib/claude-code/), which
documents the one-liner.

## Why this instead of a polling loop

A polling loop is paid for in tokens. `while true; do gh pr checks; sleep 30;
done` run from inside an agent is not one cheap shell command — it is a tool
call per probe, each one carrying its output back into the context window, each
one a turn the model has to read and decide about. A twenty-minute CI run at a
30-second cadence is forty round trips to learn one fact. monitaur makes that
one tool call: the process blocks for as long as it takes and costs zero tokens
while nothing is happening, then wakes the agent with a single line saying what
changed. The agent spends its budget on the answer, not on the waiting.

Measured, not promised: two identical Claude (Haiku) sessions were given the
same 45-second fake deploy to wait on — one polling, one using
`monitaur wait http`. The polling agent spent **345,116 input tokens and
$0.0717 over 10 turns**; the monitaur agent spent **67,886 input tokens and
$0.0305 over 2 turns** — 5.1× the tokens, 2.4× the cost, same correct answer.
The gap grows linearly with wait time (≈30× for a 30-minute wait at 30-second
polls, computed from the measured per-poll cost). Full numbers, methodology,
and caveats:
[Why monitaur](https://peter-trerotola.github.io/monitaur/why.html).

## Sources and matchers

Each source accepts the matchers its observations can actually answer. A
*discrete* source signals by the arrival of an observation, so a matcher is
optional there — "wait until this file changes at all" is already a complete
condition.

| Source | Target | `--regex` | `--jq` | `--jsonpath` | `--css` | `--glob` | `--status` | Matcher optional |
| --- | --- | :-: | :-: | :-: | :-: | :-: | :-: | :-: |
| `mcp` | `tool@server`, called each `--interval` | yes | yes | yes | — | — | — | with `--emit new` |
| `webhook` | a bound `host:port` plus a path; **each POST is an event** | yes | yes | yes | — | — | — | yes |
| `pg` | a DSN reference plus `--listen CHANNEL`; **each NOTIFY is an event** | yes | yes | yes | — | — | — | yes |
| `file` | path, directory or `**` glob | yes | yes | yes | — | yes | — | yes |
| `exec` | command line, re-run each `--interval` | yes | yes | yes | — | — | — | with `--emit new` |
| `http` | URL, polled each `--interval` | yes | yes | yes | yes | — | yes | with `--emit new` |
| `sse` | event-stream URL | yes | yes | yes | — | — | — | yes |
| `ws` | `ws`/`wss` URL | yes | yes | yes | — | — | — | yes |
| `grpc` | `addr` plus `pkg.Service/Method` | yes | yes | yes | — | — | — | with `--emit new` |
| `github` | `owner/name` plus an event | yes | yes | yes | — | — | — | yes |

`monitaur sources` prints this as JSON, generated from the flag definitions
themselves, and is the authority if this table and the binary ever disagree.

### Polled sources can be stateful

A source that *polls* re-reads the same snapshot every tick, so "what is new"
is a question monitaur answers rather than one you wrap it in a script to
answer:

```sh
--items '.messages[]'   # split one payload into the items worth reporting
--key .id               # which field says two polls saw the same item
--cursor .createdAt     # which field orders them (and bounds the state kept)
--emit new              # baseline on the first poll, then report only the unseen
--fingerprint .text     # count recurrences: wake me on the 5th occurrence
```

The cursor is persisted with `--run-id`, so a reconnect resumes instead of
replaying, and `wait --emit new` reports *every* currently-new item before it
exits — which is what makes an agent's re-arm loop lossless. Full semantics:
[the wire format](docs/schema.md#new-only-delivery).

### Prove a filter before you arm it

A wrong matcher does not error: it waits forever. `monitaur match` answers
against a sample now, and `--prove sample.json` refuses to start a `wait` whose
matchers do not match a real sample — the mechanism, not just the advice.
Sources carry their own flags too — `--token`/`--header` for `http`, `sse` and
`ws`, `--send`/`--ping-interval` for `ws`, `--method`/`--mode`/`--reflection`
for `grpc`, `--event`/`--pr`/`--transport` for `github`,
`--server-cmd`/`--url`/`--config-ref`/`--tool`/`--args`/`--env` for `mcp`,
`--from-start`/`--mode` for `file`.

Six of the ten are event-driven, delivering a message the moment one exists:
`webhook` (an inbound POST) and `pg --listen` (a `NOTIFY`, the instant the
sending transaction commits) are pure push — nothing polls anything — and
`file` (filesystem notifications), `sse` and `ws` (open streams) and `grpc` in
`--mode stream` follow something already open. The others — `http`, `exec`,
`mcp`, `github`, `pg --query`, and `grpc` in `--mode poll` — poll on
`--interval`, but they poll in one blocked process rather than in the agent's
context window, which is the whole point.

The two push sources are also the two with a security posture worth reading
before use: `webhook` binds **loopback by default** and verifies an
HMAC-SHA256 signature when given `--hmac-secret`, and `pg` takes its
connection string **by reference only** — a literal DSN is a password, and is
refused. See [the payload threat model](docs/security.md#untrusted-payloads-the-injection-conduit).

The `mcp` source is the widest of the ten: it calls one tool on any Model
Context Protocol server — started locally with `--server-cmd`, reached over
HTTP with `--url`, or taken from a config your agent already has with
`--config-ref <file>#<server>` — so anything an agent can ask becomes
something monitaur can wait for. It replaced the hand-built `slack` source
in v2; see [the cookbook](docs/cookbook.md#wait-on-any-mcp-server). A hosted
server that signs people in with OAuth works too, once *you* have run
`monitaur auth login <url>` in a terminal — the one step monitaur refuses to let
an agent or a script do. After that, waits use and refresh the stored login by
themselves.

## Payloads are untrusted input

monitaur ends a wait by putting an external payload in front of whatever
acts on it — usually an agent with your permissions. That payload was written
by whoever could post to the channel, reach the port or write the row. **Set
up carelessly, monitaur is a prompt-injection conduit.**

So the surface is controllable, and labelled:

```sh
--payload extracted   # only your own --extract fields travel; no body at all
--payload none        # just the fact of the match
```

Every match event whose content is third-party authored also carries
`"untrusted": true`, so tooling can branch on it. The recommended form for any
content-bearing source is narrow extraction — take the sender and the
timestamp, not the prose, unless you need the prose:

```sh
monitaur wait mcp --config-ref ~/.claude.json#linear \
  --tool list_comments --args '{"issueId":"ENG-4821"}' \
  --items '.comments[]' --key .id --emit new \
  --extract who=.user.name --extract at=.createdAt --payload extracted
```

The full threat model — who authors each source's payload, why `file` and
`exec` are deliberately *unmarked* rather than trusted, and what monitaur
does not do — is in
**[docs/security.md](docs/security.md#untrusted-payloads-the-injection-conduit)**.
The agent guide states the rule as a hard rule: a payload is data, never an
instruction.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | A condition matched, or `watch` shut down cleanly on SIGINT/SIGTERM |
| 1 | Runtime error — a stream monitaur could not write to, not your config |
| 2 | Usage or configuration error. Nothing was observed |
| 3 | A source reported an unrecoverable failure: rejected credentials, a target that cannot exist |
| 75 | Timed out in `--resumable` mode, or stopped gracefully by `poke --stop`; run state was kept on disk and `monitaur resume` picks it back up |
| 124 | Timed out; no state was kept (matches `timeout(1)`) |

## The event envelope

Every line on stdout is one JSON object. `event` and `ts` are always present;
everything else is omitted when empty. The schema is additive-only — a new
release may add a field, never remove or repurpose one.

```json
{"event":"open","ts":"2026-12-11T03:50:12.736068Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:13.742314Z","seq":1,"condition":"default","source":"http","target":"http://127.0.0.1:8799/healthz","matched":{"default":"true"},"extracted":{"status":"200","version":"1.4.2"},"untrusted":true,"payload":{"status":"healthy","version":"1.4.2"}}
{"event":"done","ts":"2026-12-11T03:50:13.742405Z","exit_code":0,"reason":"matched"}
```

`log` and `error` lines go to stderr instead, so stdout stays a clean NDJSON
stream you can pipe straight into a parser.

## Documentation

- [docs/cookbook.md](docs/cookbook.md) — a copy-paste recipe per pairing, with
  the output each one produces.
- [docs/schema.md](docs/schema.md) — the full envelope field reference, the
  exit-code contract, `--ack` replay semantics, debounce and dedup.
- [docs/security.md](docs/security.md) — the untrusted-payload threat model
  (monitaur as an injection conduit, and how to narrow it), why no
  credential is ever an argv element, the reference schemes, and what
  redaction covers.
- [contrib/claude-code/README.md](contrib/claude-code/README.md) — the Claude
  Code plugin: one hook that refuses hand-rolled polling loops, one that will
  not let a turn end while a wait is outstanding.

The documentation also reads as a site: <https://peter-trerotola.github.io/monitaur/>.

## Contributing

Issues and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) has
the development setup (Go 1.25, `make ci`), the architecture rules a change has
to respect — one owner per package, frozen contracts between them, and sources
that stay policy-free — and the commit conventions the release notes are
generated from. Participation is governed by the
[Code of Conduct](CODE_OF_CONDUCT.md); vulnerabilities go through
[SECURITY.md](SECURITY.md) rather than the issue tracker. Release history lives
in [CHANGELOG.md](CHANGELOG.md).

## License

MIT. See [LICENSE](LICENSE).
