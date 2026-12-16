---
layout: default
title: Home
---

# monitaur

**🦖 The dinosaur that eats everything and spits out only what you want.**
monitaur devours every event stream it can reach — **any MCP server's
tools**, http, files, commands, sse, websockets, grpc, github, Postgres
`LISTEN` and inbound webhooks — and emits only the events that match, as
NDJSON.

It is a single static Go binary that blocks until something happens in the
outside world — someone comments on a Linear issue, a PR goes green, an HTTP
endpoint answers, a file grows a line — and then reports what happened as one
line. An agent pays for the answer instead of paying for a polling loop.

Anything with an **MCP server** — Linear, GitHub, Jira, Sentry, Grafana,
Postgres, your own — is waitable without writing a source, which makes
`mcp` the widest of the ten and usually the one you want. One honest exception:
Slack has no workable headless MCP path today — its common server is a
claude.ai remote connector behind interactive OAuth — so don't plan on it.

## The 10-second demo

Wait for the next comment on a Linear issue, through the MCP server your
agent already has configured. The first poll baselines the backlog, so nothing
is replayed:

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

No webhook to host, no custom integration, no dedupe wrapper to write — and
the same four flags work against any tool that returns a list.
[The recipe]({{ "/cookbook.html#watch-a-chat-for-new-messages-only" | relative_url }}).

Or wait for a line to appear in a log file:

```console
$ monitaur wait file --path /tmp/app.log --regex 'ERROR' --timeout 10m
{"event":"open","ts":"2026-12-11T03:49:24.858496Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:49:26.194549Z","seq":1,"condition":"default","source":"file","target":"/tmp/app.log","matched":{"default":"true"},"payload":"ERROR boom"}
{"event":"done","ts":"2026-12-11T03:49:26.194597Z","exit_code":0,"reason":"matched"}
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

`--absent` fires when nothing matched for a whole window, and any match resets
it — a dead man's switch, where `wait` exits 0 because the silence *is* the
awaited event. `--min-count` fires on the Nth match inside a sliding window.
Both are engine primitives, so they work on every source, push ones included.

> **Measured, not promised:** in a head-to-head benchmark, a Claude agent that
> polled for a 45-second deploy spent **5.1× the input tokens and 2.4× the
> dollars** of an identical agent using one `monitaur wait` — and the gap
> grows linearly with wait time (≈30× at a 30-minute wait). The numbers,
> methodology, and caveats: [Why monitaur]({{ "/why.html" | relative_url }}).

## Install

```sh
go install github.com/peter-trerotola/monitaur/cmd/monitaur@latest
monitaur version
```

```sh
# Docker, multi-arch, built from scratch
docker run --rm ghcr.io/peter-trerotola/monitaur:latest version
```

Release archives for linux, macOS (universal) and Windows on amd64 and arm64,
plus `.deb` and `.rpm` packages, are attached to
[every release](https://github.com/peter-trerotola/monitaur/releases/latest).

```sh
# Homebrew (macOS)
brew install peter-trerotola/monitaur/monitaur
```

## Use with Claude Code

The binary carries its own agent guide. Install it as a Claude Code skill
with one command:

```sh
monitaur skill install
```

That writes the guide to `~/.claude/skills/monitaur/`, where Claude Code
finds it in every project; `monitaur skill` prints it to read first, and
`--force` refreshes it after an upgrade. The full plugin — the skill plus a
Stop hook that keeps the agent's turn alive during a wait and a PreToolUse
hook that refuses hand-rolled polling loops — lives in
[contrib/claude-code](https://github.com/peter-trerotola/monitaur/tree/main/contrib/claude-code).

## Read next

- **[Cookbook](cookbook.md)** — a copy-paste recipe per source/matcher pairing,
  with the output each one produces. Every recipe here is executed by the test
  suite, so none of them can quietly stop working.
- **[Wire format](schema.md)** — the full event envelope field reference, the
  exit-code contract, `--ack` replay semantics, debounce, dedup, and the
  new-only delivery rules.
- **[Security](security.md)** — the untrusted-payload threat model (monitaur
  as a prompt-injection conduit, and the `--payload extracted` / `untrusted`
  controls that narrow it), why no credential is ever an argv element, the
  reference schemes, and what redaction covers.

## The ten sources

| Source | Target |
| --- | --- |
| **`mcp`** | **`tool@server`, called each `--interval` — any MCP server** |
| `webhook` | a bound `host:port` plus a path — **each POST is an event** |
| `pg` | a DSN reference plus `--listen CHANNEL` — **each NOTIFY is an event** |
| `file` | path, directory or `**` glob |
| `exec` | command line, re-run each `--interval` |
| `http` | URL, polled each `--interval` |
| `sse` | event-stream URL |
| `ws` | `ws`/`wss` URL |
| `grpc` | `addr` plus `pkg.Service/Method` |
| `github` | `owner/name` plus an event |

`monitaur sources` prints the same list as JSON, generated from the flag
definitions themselves, and is the authority if any documentation and the
binary ever disagree.

---

Source, issues and releases: **[github.com/peter-trerotola/monitaur](https://github.com/peter-trerotola/monitaur)**.
MIT licensed. Contributions welcome — see
[CONTRIBUTING.md](https://github.com/peter-trerotola/monitaur/blob/main/CONTRIBUTING.md).
