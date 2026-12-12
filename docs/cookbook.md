---
layout: default
title: Cookbook
---

# Cookbook

One recipe per pairing, each with the output it produces. Everything here is
copy-paste runnable; the recipes that need a credential say so, and always pass
it as a reference (`env:NAME`) rather than a value — see
[security.md](security.md) for why that is not optional.

The recipes marked **executed by tests** are run verbatim against local fakes
by `docs/cookbook_test.go`, which parses the fences out of this file. If a flag
in this document stops existing, that test fails.

Jump to: [Filter dry-run](#prove-a-filter-before-you-wait) ·
[**MCP tools**](#wait-on-any-mcp-server) ·
[New messages only](#watch-a-chat-for-new-messages-only) ·
[Recurrence](#wake-me-when-it-has-happened-five-times) ·
[GitHub Actions](#wait-for-a-github-actions-run) ·
[PR review](#wait-for-a-pull-request-review) ·
[Deploy health](#wait-for-a-deploy-endpoint-to-go-green) ·
[Log errors](#watch-a-log-for-errors) ·
[SSE](#wait-for-an-sse-deploy-event) ·
[WebSocket](#subscribe-to-a-websocket) ·
[gRPC](#follow-a-grpc-server-stream) ·
[GitHub API](#watch-github-without-shelling-out-to-gh) ·
[ntfy](#wait-for-an-ntfy-notification) ·
[CI](#wait-inside-a-ci-job) ·
[Claude Code](#the-claude-code-background-bash-pattern) ·
[monitaurus as MCP](#register-monitaurus-as-an-mcp-server) ·
[Config files](#describe-a-run-in-a-config-file)

## Prove a filter before you wait

**Needs credentials:** no.

Every other recipe here has a matcher in it, and a matcher that is subtly
wrong is the expensive kind of mistake: the wait runs to its full `--timeout`
and then reports that nothing happened, which looks exactly like the event
never happening. `monitaurus match` takes the same matcher flags as `wait` and
answers against a sample you already have, now.

Pipe a payload in and ask the same jq question the wait will ask:

<!-- test: match-jq -->
```sh
echo '{"state":"done","version":"1.4.2"}' |
  monitaurus match --jq '.state == "done"' --extract version=.version
```

```console
{"matched":true,"extracted":{"version":"1.4.2"}}
```

**Executed by tests.** The exit code is the answer — 0 matched, 1 did not
match, 2 the pattern would not compile — so a script can branch on it, and so
can you:

<!-- test: match-regex -->
```sh
printf 'boot ok\nERROR connection pool exhausted\n' | monitaurus match --regex 'ERROR|panic'
echo "exit $?"
```

```console
{"matched":true}
exit 0
```

**Executed by tests.** The body is read from stdin, or from `--input FILE`.
Two flags stand in for what a real source would have attached: `--meta
status=503` supplies the metadata `--status` reads (`exit_code` likewise, for
the `exec` source), and `--target` supplies the thing `--glob` tests.

```console
$ monitaurus match --status 2xx --meta status=503 </dev/null
{"matched":false}
$ echo $?
1
$ monitaurus match --glob '**/*.log' --target /var/log/app/app.log </dev/null
{"matched":true,"extracted":{"target":"/var/log/app/app.log"}}
$ echo '{"state":"running"}' | monitaurus match --jq '.state == "don'
monitaurus: matcher 0: jq matcher: expression ".state == \"don": unterminated string literal
$ echo $?
2
```

A matcher set already written down in a config file can be tried the same way,
without the source it belongs to being touched:

```sh
gh pr checks 42 --json state | monitaurus match -c ci.yaml --name checks-green
```

When the verdict says `"matched":true`, paste the matcher flags into the
`wait` unchanged. That is the point of sharing the flag surface: nothing is
re-typed, so nothing is re-broken.

### Make it impossible to skip: `--prove`

Reading the advice above and skipping it is the single most common way a wait
fails in the field, so the check is also available as a *mechanism*. `--prove
FILE` evaluates the matcher set against a sample before the run is armed, and
a filter that does not match the sample refuses to start:

```console
$ echo '{"state":"running"}' > sample.json
$ monitaurus wait http --url https://api.example.com/status --jq '.state == "complete"' --prove sample.json
monitaurus: --prove sample.json: condition "default" did not match the sample, so the run was not started.
       A wait armed with a filter that cannot match does not fail — it sits silent for the whole --timeout. Debug it against the sample with:
         monitaurus match --jq '.state == "complete"' --input sample.json
       then pass the filter that printed "matched":true back to wait/watch
$ echo $?
2
```

Save one sample, pass `--prove sample.json`, and the wait *physically cannot*
start with a filter that never matched a real payload. Nothing is observed and
no credential is resolved when it refuses — exit 2 means the invocation was
wrong, as it always does.

A sample may be a whole payload or a single item: with `--items` set, the
matchers are tried against the sample *and* against each item it splits into,
and matching either is enough.

## Wait on any MCP server

**Needs credentials:** whatever the server needs, always as a reference.
`--env NAME=env:NAME` for a stdio server, `--token env:NAME` for an endpoint.
A literal is a validation error: `--env SLACK_TOKEN=xoxb-…` is refused before
anything starts.

This is the widest recipe in the book, and it replaced the hand-built Slack
source in v2. An MCP server is a uniform front door onto a service's API, and
hundreds of them exist — Slack, Linear, Jira, Sentry, Grafana, GitHub,
Postgres, your own. The `mcp` source calls one tool on one of them on an
interval and treats the result as an observation, so anything an agent can
*ask* becomes something monitaurus can *wait for*, with no new source to write.

Three ways to say which server:

| Flag | Means | When |
| --- | --- | --- |
| `--server-cmd '<command>'` | start a local server and speak stdio to it | the common case: `npx`, `uvx`, a binary |
| `--url https://…/mcp` | call a streamable-HTTP endpoint | a self-hosted or vendor endpoint with a static token |
| `--config-ref <file>#<server>` | reuse a server your agent already has | zero re-description: read it from `~/.claude.json`, `.mcp.json` or `~/.cursor/mcp.json` |

Waiting for a Slack approval, which is what the old `slack` source did — only
now it needs no custom Slack app, just a Slack MCP server:

<!-- test: mcp-slack-approval -->
```sh
monitaurus wait mcp \
  --server-cmd 'npx -y slack-mcp-server' \
  --env SLACK_MCP_XOXP_TOKEN=env:SLACK_MCP_XOXP_TOKEN \
  --tool get_channel_history \
  --args '{"channel_id":"C0123ABCD","limit":20}' \
  --jq 'any(.messages[]?.text; test("(?i)\\b(approved|lgtm|ship it)\\b"))' \
  --interval 30s \
  --timeout 4h
```

```json
{"event":"match","ts":"2026-12-12T05:02:44.119Z","seq":1,"condition":"default","source":"mcp","target":"get_channel_history@slack-mcp-server","matched":{"default":"true"},"payload":{"messages":[{"user":"U024BE7LH","text":"ship it","ts":"1797003764.000200"}]}}
```

**Executed by tests** against a local fake MCP server, the recipe run verbatim.

The same shape, pointed at something else — the only things that change are
the server, the tool and the matcher:

<!-- test: mcp-linear syntax -->
```sh
monitaurus wait mcp --server-cmd 'npx -y linear-mcp-server' --env LINEAR_API_KEY=env:LINEAR_API_KEY --tool list_issues --args '{"query":"ENG-4821"}' --jq 'any(.issues[]?; .state.name == "Done")' --timeout 2h
```

**Syntax-checked by tests** (it needs a real Linear workspace).

### Watch a chat for new messages only

This is the recipe the `mcp` source exists for, and the one that used to need a
wrapper script around monitaurus. A chat tool returns *the last N messages* on
every call, so polling it naively either replays the backlog on startup or
reports the same message every tick. Four flags make the poll stateful:

| Flag | Says |
| --- | --- |
| `--items '.messages[]'` | one message, not one page, is the thing to report |
| `--key .ts` | this field identifies a message |
| `--cursor .ts` | this field orders them, and bounds what has to be remembered |
| `--emit new` | report only what has not been reported before |

The first poll establishes a baseline and reports **nothing** — starting a
watch never replays history. Every later poll reports one `match` per message
it has not seen, oldest first.

<!-- test: mcp-chat-new -->
```sh
cat > sample.json <<'JSON'
{"user":"U024BE7LH","text":"ship it","ts":"1797003764.000200"}
JSON

monitaurus wait mcp \
  --server-cmd 'npx -y slack-mcp-server' \
  --env SLACK_MCP_XOXP_TOKEN=env:SLACK_MCP_XOXP_TOKEN \
  --tool get_channel_history \
  --args '{"channel_id":"C0123ABCD","limit":50}' \
  --items '.messages[]' --key .ts --cursor .ts --emit new \
  --jq 'has("text")' --prove sample.json \
  --run-id chat-C0123ABCD --resumable \
  --interval 1s --timeout 20s
```

```json
{"event":"match","ts":"2026-12-12T05:02:46.119Z","seq":1,"condition":"default","source":"mcp","target":"get_channel_history@slack-mcp-server","matched":{"default":"true"},"item_key":"1797003766.000400","cursor":"1797003766.000400","payload":{"text":"disk full","ts":"1797003766.000400","user":"U024BE7LH"}}
```

**Executed by tests** against a local fake MCP server whose message array grows
between calls, the recipe run verbatim — including the `--prove` step, which is
why the `cat > sample.json` is part of it.

Note the two new fields: `item_key` is the identity the dedupe used, and
`cursor` is the high-water mark this message set. Everything else is an
ordinary `match`. The baseline announces itself on stderr, so "nothing
happened" and "I deliberately skipped the backlog" are never confused:

```json
{"event":"log","ts":"2026-12-12T05:02:44.661Z","condition":"default","extracted":{"baseline_items":"2"},"cursor":"1797003765.000300","message":"condition \"default\": baseline: 2 item(s) already present, not reported; only items newer than this are"}
```

#### The two ways to consume it

Both are first-class, and they are not the same shape:

**`watch` — for a streaming consumer.** The process stays open and every new
message arrives as a line on stdout as it happens. Reconnects keep the cursor,
so a restart does not replay:

<!-- test: mcp-chat-watch syntax -->
```sh
monitaurus watch mcp --config-ref ~/.claude.json#slack --tool get_channel_history --args '{"channel_id":"C0123ABCD"}' --items '.messages[]' --key .ts --cursor .ts --emit new --run-id chat-C0123ABCD --interval 30s
```

**`wait` + re-arm — for an agent harness.** `wait --emit new` exits on the
first genuinely new message, which is a wake-up for the agent that started it.
Re-arm it with the same `--run-id` and it picks up exactly where it stopped.

The guarantee that makes this safe: **one wake reports every message that is
currently new, not just the first.** If three arrived while you were away, the
re-armed wait emits all three — in cursor order — and *then* exits 0. The
cursor is advanced behind each line as it is written, never ahead of one, so
nothing can be lost between an exit and the next re-arm.

**Syntax-checked by tests** (it reads your own agent config).

### Three ways to key a stream, and what each one means

`--key` is not a formality — it is the definition of "the same thing", and the
three useful choices give three different behaviours:

| `--key` | Means | Use when |
| --- | --- | --- |
| `.id`, `.ts` — a unique field | every real message is reported once | you want each message: the usual case |
| `.text`, `.title` — content | identical content is reported **once per distinct content** | the source repeats itself and you want the event, not the noise |
| omitted | the whole item's content is the identity | you have no obvious field and the item is small |

The content-key case is deliberate squashing: ten identical "disk full"
messages in one poll are one thing that happened, so one `match` is emitted
carrying `dups_collapsed: 9`. With a unique key that collapsing never
triggers, because no two items share a key.

Keying by cursor alone is the one shape to avoid: with no `--key`, two
messages that share a timestamp are told apart only by their content, so a
source that re-sends an edited message will report it again. Name a real
identifier when the tool offers one.

### Wake me when it has happened five times

Recurrence is annotated, never suppressed — which makes *repetition itself*
something to wait for. `--fingerprint` turns on counting, and every reported
item gains three fields: `fingerprint` (what recurred), `seen_count` (how many
times, counting this one) and `first_seen` (the cursor of the first
occurrence). They go into the item, so the matcher you already use can select
on them:

<!-- test: mcp-escalate -->
```sh
cat > sample.json <<'JSON'
{"text":"disk full","seen_count":5}
JSON

monitaurus wait mcp \
  --server-cmd 'npx -y slack-mcp-server' \
  --env SLACK_MCP_XOXP_TOKEN=env:SLACK_MCP_XOXP_TOKEN \
  --tool get_channel_history \
  --args '{"channel_id":"C0123ABCD"}' \
  --items '.messages[]' --fingerprint .text \
  --jq '.seen_count >= 3' --prove sample.json \
  --interval 1s --timeout 20s
```

```json
{"event":"match","ts":"2026-12-12T05:03:12.882Z","seq":1,"condition":"default","source":"mcp","target":"get_channel_history@slack-mcp-server","matched":{"default":"true"},"extracted":{"fingerprint":"8c96d76f620269be","seen_count":"3"},"item_key":"sha256:f18e536f47acdd...","payload":{"fingerprint":"8c96d76f620269be","seen_count":3,"text":"disk full","ts":"1797003764.000200","user":"U024BE7LH"}}
```

**Executed by tests.** The same machinery gives the two neighbouring patterns:

```
--jq '.seen_count == 1'    # once ever: report a thing the first time only
--jq '.seen_count >= 5'    # escalation: report it once it has happened five times
```

Counting is bounded — 10,000 distinct fingerprints by default, `--fingerprint-cap`
to change it — and eviction is honest: an evicted fingerprint that comes back
restarts at `seen_count` 1, so a count is a lower bound and never an
overstatement. It never affects whether something is emitted, only what the
emitted line says. Occurrences your matcher *rejects* are still counted, which
is what makes a `>= 5` threshold arrive on the fifth occurrence rather than
never.

### Reuse a server your agent already has

`--config-ref` reads the entry out of the file that already describes it, so
the command, its arguments and its environment are not written twice:

<!-- test: mcp-config-ref syntax -->
```sh
monitaurus wait mcp --config-ref ~/.claude.json#linear --tool list_issues --args '{"query":"ENG-4821"}' --jq 'any(.issues[]?; .state.name == "Done")' --timeout 2h
```

**Syntax-checked by tests** (it reads your own config). Both file shapes are
understood: the `mcpServers` map that `~/.claude.json`, a project's `.mcp.json`
and `~/.cursor/mcp.json` all write, and the per-project
`projects.<path>.mcpServers` map that `~/.claude.json` additionally keeps. A
name in both scopes is taken from the global map; a name defined in several
projects and nowhere global is an error that lists the projects rather than a
guess. Any credential the file carries is registered with the redactor on the
way through, so somebody else's API key cannot be echoed into the event stream
by a diagnostic.

One thing `--config-ref` will *not* do, and says so:

```console
$ monitaurus wait mcp --config-ref ~/.claude.json#linear-connector --tool list_issues --jq .ok
monitaurus: mcpsrc: ~/.claude.json: server "linear-connector" is a claude.ai remote connector
(https://mcp.claude.ai/connectors/linear). monitaurus cannot wait on it: those endpoints
authenticate with the interactive OAuth 2.1 flow, which this version does not implement, and the
credential your agent holds for it is not a static token monitaurus could be handed. Wait on the
underlying service instead — the same tools are usually available from a local server
(--server-cmd) or from a self-hosted endpoint with a token (--url --token env:NAME)
$ echo $?
2
```

### What the matcher sees

By default one tool call is one observation, and monitaurus remembers nothing
between ticks: the matcher is asked a question about the whole page, every
time. That is the right model for "is it done yet", and the wrong one for "what
is new" — which is what `--emit new` above is for, and what it replaces the
hand-rolled dedupe wrapper with. Server-side filtering is still better than
either when the tool supports it: a tool that takes an `oldest` or `since`
argument should be given one, and `--emit new` then guards the overlap.

One tool call is one observation. The body is the tool's `structuredContent`
when it sent any; otherwise its text content, passed through byte for byte when
that text is itself JSON — which is what most servers return. So a `--jq`
expression written against the tool's documented output matches.

A tool that *reports failure* — MCP's `isError` — is an observation, not an
error, exactly as a non-zero exit is for the `exec` source. It arrives with
`is_error` set, and the matcher decides whether it counts; waiting for a
failure is a legitimate thing to wait for. Alongside it every match carries
`server_name`, `protocol_version` and `duration_ms`.

What *is* fatal, because waiting cannot fix it: a tool the server does not
have — the error lists the names it does offer — arguments its schema rejects,
and a credential refused twice (once, and the reference is re-resolved first,
so a rotated token takes effect without a restart). A dropped session is none
of those: the engine reconnects after a backoff, because a server that
restarted is exactly what retrying is for.

**Not in v1:** resource *subscriptions* (`notifications/resources/updated` as a
push source rather than a poll) and the OAuth 2.1 flow remote connectors use.
Both are additive, and neither changes the shape above.

The config-file form carries everything but the matcher-side flags:

<!-- test: mcp-config -->
```yaml
# mcp.yaml
version: 1
defaults:
  mode: any
  timeout: 4h
  interval: 30s
conditions:
  approved:
    source: mcp
    tool: get_channel_history
    server_cmd: npx -y slack-mcp-server
    env:
      SLACK_MCP_XOXP_TOKEN: env:SLACK_MCP_XOXP_TOKEN
    args: '{"channel_id":"C0123ABCD","limit":20}'
    jq: 'any(.messages[]?.text; test("(?i)ship it"))'
  issue-done:
    source: mcp
    tool: list_issues
    config_ref: ~/.claude.json#linear
    args: '{"query":"ENG-4821"}'
    jq: 'any(.issues[]?; .state.name == "Done")'
```

<!-- test: mcp-check -->
```sh
monitaurus check -c mcp.yaml
```

```console
mcp.yaml: ok, 2 condition(s)
```

**Executed by tests.** `check` resolves no credentials and starts no server, so
it is safe to run on a machine that has neither.

## Wait for a GitHub Actions run

**Needs credentials:** yes — whatever `gh auth login` already stored. Nothing
is passed on the command line.

`gh` is the path of least resistance: the `exec` source re-runs it on an
interval and `--jq` asks the question about its JSON output. One API call per
tick, one event at the end.

<!-- test: gh-actions-exec -->
```sh
monitaurus wait exec \
  --cmd 'gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion' \
  --jq 'length > 0 and .[0].status == "completed"' \
  --extract conclusion='.[0].conclusion' \
  --interval 20s --timeout 30m
```

```json
{"event":"open","ts":"2026-12-11T04:12:03.114Z","condition":"default"}
{"event":"match","ts":"2026-12-11T04:12:03.126Z","seq":1,"condition":"default","source":"exec","target":"gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion","matched":{"default":"true"},"extracted":{"conclusion":"success"},"payload":[{"status":"completed","conclusion":"success"}]}
{"event":"done","ts":"2026-12-11T04:12:03.126Z","exit_code":0,"reason":"matched"}
```

**Executed by tests.** Exit 0 on a completed run. Note that a *failed* run also
matches here — `status == "completed"` is the question asked — and the
`conclusion` field in `extracted` tells you which it was. To wait only for
green, ask for it:

<!-- test: gh-actions-exec-green -->
```sh
monitaurus wait exec \
  --cmd 'gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion' \
  --jq '.[0].status == "completed" and .[0].conclusion == "success"' \
  --interval 20s --timeout 30m
```

**Executed by tests.**

### The exec fallback, without `gh`

When `gh` is not installed, poll the REST API directly. The token stays a
reference, and `--status 2xx` keeps a 500 from being read as "not done yet".

**Needs credentials:** yes — `export GITHUB_TOKEN=...` in your shell, then:

<!-- test: gh-actions-http syntax -->
```sh
monitaurus wait http \
  --url https://api.github.com/repos/octocat/hello-world/actions/runs?per_page=1 \
  --token env:GITHUB_TOKEN \
  --header 'Accept: application/vnd.github+json' \
  --status 2xx \
  --jq '.workflow_runs[0].status == "completed"' \
  --extract conclusion='.workflow_runs[0].conclusion' \
  --interval 20s --timeout 30m
```

**Syntax-checked by tests** (it needs a real token and a real repository).

## Wait for a pull request review

**Needs credentials:** yes — `gh`'s own.

A review is a list that grows, so the question is "has anyone submitted one
yet", and `--extract` lifts the verdict out for you.

<!-- test: pr-review syntax -->
```sh
monitaurus wait exec \
  --cmd 'gh pr view 1234 --repo octocat/hello-world --json reviews' \
  --jq '[.reviews[] | select(.state == "APPROVED" or .state == "CHANGES_REQUESTED")] | length > 0' \
  --extract state='.reviews[-1].state' \
  --extract author='.reviews[-1].author.login' \
  --interval 1m --timeout 8h
```

```json
{"event":"match","ts":"2026-12-11T04:31:50.882Z","seq":1,"condition":"default","source":"exec","target":"gh pr view 1234 --repo octocat/hello-world --json reviews","matched":{"default":"true"},"extracted":{"author":"octocat","state":"APPROVED"},"payload":{"reviews":[{"state":"APPROVED","author":{"login":"octocat"}}]}}
```

**Syntax-checked by tests.** Eight hours of waiting costs zero tokens; run it
as a background task and collect the exit code.

## Wait for a deploy endpoint to go green

**Needs credentials:** no, for a public health endpoint.

`--status` checks the response metadata and `--jq` checks the body. Both may be
set at once — unlike the body matchers, which are mutually exclusive — so this
is the one recipe that asserts a transport fact and a payload fact together.

<!-- test: deploy-green -->
```sh
monitaurus wait http \
  --url https://app.example.com/healthz \
  --status 200 \
  --jq '.status == "healthy"' \
  --extract version=.version \
  --interval 5s --timeout 10m
```

```json
{"event":"open","ts":"2026-12-11T03:50:12.736068Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:13.742314Z","seq":1,"condition":"default","source":"http","target":"https://app.example.com/healthz","matched":{"default":"true"},"extracted":{"status":"200","version":"1.4.2"},"payload":{"status":"healthy","version":"1.4.2"}}
{"event":"done","ts":"2026-12-11T03:50:13.742405Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a local server that answers 503 twice and then
200. The 503s are observations, not errors: they are polled, they do not match,
and nothing is printed for them. A *refused connection* is different — it is a
retryable failure, and it shows up as an `error` line on stderr with its
backoff in `extracted`.

Note the extra `status` key in `extracted`: the `--status` matcher reports what
it saw.

## Watch a log for errors

**Needs credentials:** no.

The `file` source watches the target's parent directory, not the target's
inode, so a log rotated out from under it keeps working.

<!-- test: log-errors -->
```sh
monitaurus wait file \
  --path /var/log/app/app.log \
  --regex '(?i)\b(error|fatal|panic)\b' \
  --timeout 30m
```

```json
{"event":"open","ts":"2026-12-11T03:49:24.858496Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:49:26.194549Z","seq":1,"condition":"default","source":"file","target":"/var/log/app/app.log","matched":{"default":"true"},"payload":"ERROR connection pool exhausted"}
{"event":"done","ts":"2026-12-11T03:49:26.194597Z","exit_code":0,"reason":"matched"}
```

**Executed by tests.** Only lines appended after the wait starts are reported;
pass `--from-start` to read an existing file from byte zero instead. A
directory or a `**` glob works as the target too, and `--glob` then filters
which paths count:

<!-- test: log-errors-glob syntax -->
```sh
monitaurus wait file \
  --path '/var/log/app/**/*.log' \
  --glob '**/worker-*.log' \
  --timeout 30m
```

**Syntax-checked by tests.**

To keep reporting every error instead of exiting on the first, use `watch`.
It streams until interrupted, and SIGINT is a clean exit 0:

<!-- test: log-errors-watch syntax -->
```sh
monitaurus watch file --path /var/log/app/app.log --regex 'ERROR' --debounce 200ms
```

**Syntax-checked by tests.** `--debounce` collapses a burst — a stack trace
written line by line — into one batch; each event in it carries `batch_size`,
`batch_index` and `batch_id`. See [schema.md](schema.md#debounce).

## Wait for an SSE deploy event

**Needs credentials:** sometimes. Pass `--token env:NAME` if the stream wants
one; it becomes an `Authorization: Bearer` header.

The `sse` source is a streaming source: no interval, no polling, and a matcher
is optional because the arrival of an event is itself the signal. It tracks
`Last-Event-ID` across reconnects, so a dropped stream resumes rather than
replaying from the top.

<!-- test: sse-deploy -->
```sh
monitaurus wait sse \
  --url https://deploy.example.com/events \
  --jq '.phase == "succeeded"' \
  --extract url=.url \
  --timeout 20m
```

```json
{"event":"open","ts":"2026-12-11T03:50:23.550875Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:24.772235Z","seq":1,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"extracted":{"url":"https://app.example.com"},"payload":{"phase":"succeeded","url":"https://app.example.com"}}
{"event":"done","ts":"2026-12-11T03:50:24.772523Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a local event-stream server that sends
`building`, `deploying`, then `succeeded`. The first two are delivered to the
matcher, do not satisfy it, and print nothing.

To capture the whole deploy rather than its end, drop the matcher and count:

<!-- test: sse-count -->
```sh
monitaurus wait sse --url https://deploy.example.com/events --count 2 --timeout 20m
```

```json
{"event":"match","ts":"2026-12-11T03:50:30.393601Z","seq":1,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"payload":{"phase":"building"}}
{"event":"match","ts":"2026-12-11T03:50:31.003471Z","seq":2,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"payload":{"phase":"deploying"}}
{"event":"done","ts":"2026-12-11T03:50:31.003555Z","exit_code":0,"reason":"matched"}
```

**Executed by tests.**

## Subscribe to a websocket

**Needs credentials:** usually — `--token env:API_TOKEN`, which becomes an
`Authorization: Bearer` handshake header.

The `ws` source connects once, re-sends `--send` after every handshake, and
turns each received message into one observation. It pings for liveness on
`--ping-interval`, because a websocket that has gone quiet looks exactly like
a healthy one with nothing to say; a ping that goes unanswered is treated as
the stream dropping, and the connection is remade with the subscription
re-sent.

<!-- test: ws-subscribe -->
```sh
monitaurus wait ws \
  --url wss://api.example.com/v1/jobs/stream \
  --send '{"type":"subscribe","topic":"jobs/4821"}' \
  --ping-interval 30s \
  --jq '.type == "job.finished" and .job.id == "4821"' \
  --extract result='.job.result' \
  --timeout 20m
```

```json
{"event":"match","ts":"2026-12-11T05:21:08.114Z","seq":1,"condition":"default","source":"ws","target":"wss://api.example.com/v1/jobs/stream","matched":{"default":"true"},"extracted":{"result":"passed"},"payload":{"type":"job.finished","job":{"id":"4821","result":"passed"}}}
{"event":"done","ts":"2026-12-11T05:21:08.114Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a local websocket server that pushes the
subscription's messages back.

The same wait as a document, with the credential this time:

<!-- test: ws-config -->
```yaml
# ws.yaml
version: 1
defaults:
  timeout: 20m
  keepalive: 30s
conditions:
  job-finished:
    source: ws
    url: wss://api.example.com/v1/jobs/stream
    send: '{"type":"subscribe","topic":"jobs/4821"}'
    ping_interval: 30s
    token: env:API_TOKEN
    jq: '.type == "job.finished" and .job.id == "4821"'
```

<!-- test: ws-check -->
```sh
monitaurus check -c ws.yaml
```

```console
ws.yaml: ok, 1 condition(s)
```

**Checked by tests.**

## Follow a gRPC server stream

**Needs credentials:** usually — `--token env:API_TOKEN`, sent as an
`authorization: Bearer` metadata header and never written to an observation.

No generated code is needed: the method is described at run time, either from
the server's reflection service (`--reflection`) or from a descriptor file
(`--proto api.pb`, as produced by `protoc --descriptor_set_out=api.pb`).
`--mode stream` follows a server-streaming method and makes every pushed
message an observation; `--mode poll` calls a unary method once per
`--interval`. The default, `auto`, decides from the method's own shape.

<!-- test: grpc-stream syntax -->
```sh
monitaurus wait grpc \
  --addr api.example.com:443 \
  --method example.deploy.v1.Deployments/WatchRollout \
  --request '{"rollout_id":"r-4821"}' \
  --reflection --tls --mode stream \
  --token env:API_TOKEN \
  --jq '.state == "ROLLOUT_STATE_SUCCEEDED"' \
  --timeout 30m
```

**Syntax-checked by tests**, since it wants a real gRPC server. The end of a
server stream is a *retryable* error rather than a clean stop, because a
monitor's stream is not meant to finish — the engine backs off and reopens it.

The polling form, against a unary method described by a descriptor file:

<!-- test: grpc-poll syntax -->
```sh
monitaurus wait grpc api.example.com:443 \
  --method example.deploy.v1.Deployments/GetRollout \
  --request '{"rollout_id":"r-4821"}' \
  --proto api.pb --mode poll \
  --token env:API_TOKEN \
  --jq '.state == "ROLLOUT_STATE_SUCCEEDED"' \
  --interval 10s --timeout 30m
```

**Syntax-checked by tests.** As a document:

<!-- test: grpc-config -->
```yaml
# grpc.yaml
version: 1
defaults:
  timeout: 30m
conditions:
  rollout-done:
    source: grpc
    addr: api.example.com:443
    method: example.deploy.v1.Deployments/WatchRollout
    mode: stream
    request: '{"rollout_id":"r-4821"}'
    reflection: true
    token: env:API_TOKEN
    jq: '.state == "ROLLOUT_STATE_SUCCEEDED"'
```

<!-- test: grpc-check -->
```sh
monitaurus check -c grpc.yaml
```

```console
grpc.yaml: ok, 1 condition(s)
```

**Checked by tests.**

## Watch GitHub without shelling out to `gh`

**Needs credentials:** yes — but by default none of your own. With
`--transport gh` (and under the default `auto`, whenever `gh` is on `PATH`)
the source shells out to `gh api` and inherits whatever `gh auth login`
already stored. `--transport rest` calls the REST API directly and wants
`--token env:GITHUB_TOKEN`.

This is the first-class version of the `exec` + `gh` recipe at the top of this
file: one API call per tick, a baseline established on the first poll so that
starting a watch never replays history, and an observation per newly seen item.
`--event checks` is the exception that answers immediately when the rollup has
already settled, which is what an agent asking "are the checks green" wants.

<!-- test: gh-checks syntax -->
```sh
monitaurus wait github \
  --repo acme/web --event checks --pr 4821 \
  --jq '.state == "success"' \
  --interval 30s --timeout 30m
```

**Syntax-checked by tests**, since it wants a real repository.

A review arriving on a pull request. The `github` source is *discrete* — a
newly seen review is itself the event — so a matcher is optional, and here one
narrows it to an approval:

<!-- test: gh-review syntax -->
```sh
monitaurus wait github acme/web \
  --event review --pr 4821 \
  --jq '.state == "APPROVED"' \
  --extract reviewer='.user.login' \
  --interval 30s --timeout 2h
```

**Syntax-checked by tests.**

A release being published, over the REST transport with an explicit token, and
with no matcher at all — "wake me when there is a new release":

<!-- test: gh-release syntax -->
```sh
monitaurus wait github \
  --repo acme/web --event release \
  --transport rest --token env:GITHUB_TOKEN \
  --interval 1m --timeout 24h
```

**Syntax-checked by tests.** The remaining events are `comment` (on a pull
request or issue, with `--pr`) and `workflow-run`, which takes an optional
`--workflow ci.yml` to watch one workflow rather than all of them:

<!-- test: gh-config -->
```yaml
# github.yaml
version: 1
defaults:
  timeout: 30m
  interval: 30s
conditions:
  ci-finished:
    source: github
    repo: acme/web
    event: workflow-run
    workflow: ci.yml
    transport: gh
    jq: '.conclusion == "success"'
  approved:
    source: github
    repo: acme/web
    event: review
    pr: 4821
    token: env:GITHUB_TOKEN
    jq: '.state == "APPROVED"'
```

<!-- test: gh-config-check -->
```sh
monitaurus check -c github.yaml
```

```console
github.yaml: ok, 2 condition(s)
```

**Checked by tests.**

## Wait for an ntfy notification

**Needs credentials:** no, for a public topic. A protected topic takes
`--token env:NTFY_TOKEN`.

[ntfy.sh](https://ntfy.sh) hands you a push endpoint with an SSE view, which
makes "wake me when a human says so" a one-liner: anything published to the
topic ends the wait.

<!-- test: ntfy syntax -->
```sh
monitaurus wait sse --url https://ntfy.sh/mytopic/sse --timeout 1h
```

```json
{"event":"match","ts":"2026-12-11T04:44:11.201Z","seq":1,"condition":"default","source":"sse","target":"https://ntfy.sh/mytopic/sse","matched":{"default":"true"},"payload":{"id":"Xb2kQ1vZ","time":1797000251,"event":"message","topic":"mytopic","message":"approved, go ahead"}}
```

**Syntax-checked by tests** (it talks to the public internet). ntfy sends
`event: keepalive` frames on an idle topic, which also arrive as observations —
so filter if you only want real messages:

<!-- test: ntfy-filter syntax -->
```sh
monitaurus wait sse --url https://ntfy.sh/mytopic/sse --jq '.event == "message"' --extract text=.message --timeout 1h
```

**Syntax-checked by tests.**

## Wait inside a CI job

**Needs credentials:** depends on the endpoint. In a GitHub Actions step, pass
them through `env:` and reference them by name — never inline them into the
`run:` script, which is echoed into the build log.

{% raw %}
```yaml
- name: Install monitaurus
  run: go install github.com/peter-trerotola/monitaurus/cmd/monitaurus@latest

- name: Wait for the deploy to go live
  env:
    DEPLOY_TOKEN: ${{ secrets.DEPLOY_TOKEN }}
  run: |
    monitaurus wait http \
      --url https://staging.example.com/version \
      --token env:DEPLOY_TOKEN \
      --status 200 \
      --jq '.commit == $ENV.GITHUB_SHA' \
      --interval 10s --timeout 15m
```
{% endraw %}

The step's exit code is monitaurus's: 0 green, 124 the deploy never arrived, 2
the invocation was wrong. No `timeout`-wrapping, no polling loop, no `sleep`.

The `wait` line on its own, for pasting into any other CI system:

<!-- test: ci-wait syntax -->
```sh
monitaurus wait http --url https://staging.example.com/version --token env:DEPLOY_TOKEN --status 200 --jq '.commit == $ENV.GITHUB_SHA' --interval 10s --timeout 15m
```

**Syntax-checked by tests.** `$ENV.NAME` is jq's own environment lookup,
evaluated inside the matcher, so the value never becomes an argv element.

## The Claude Code background-Bash pattern

**Needs credentials:** whatever the wait itself needs.

This is the shape the whole tool exists for. The wait runs as a background Bash
tool call; the harness wakes the agent when the process exits; no tokens are
spent in between.

1. Start the wait in the background, with a run id you can refer to later:

<!-- test: cc-wait syntax -->
```sh
monitaurus wait exec --cmd 'gh pr checks 1234 --json state' --jq 'all(.[]; .state == "SUCCESS")' --run-id pr-1234 --timeout 30m
```

2. Register it, so the `Stop` hook will not let the turn end before the result
   is collected:

<!-- test: cc-register syntax -->
```sh
monitaurus hook register --run-id pr-1234 --note "pr 1234 checks" --deadline 30m
```

3. Keep working. The wait is a separate process.

4. Collect the result when the background task exits. The exit code is the
   answer; the matching event is one NDJSON line on its stdout.

5. Acknowledge it, which releases the `Stop` hook:

<!-- test: cc-ack syntax -->
```sh
monitaurus hook ack --run-id pr-1234
```

<!-- test: cc-list syntax -->
```sh
monitaurus hook list
```

**All syntax-checked by tests.** Install the hooks that make this automatic —
one that refuses hand-rolled polling loops, one that blocks a premature turn
end — as a Claude Code plugin:

```sh
/plugin install monitaurus
```

The plugin is `contrib/claude-code/`; its
[README](../contrib/claude-code/README.md) has the manual
`~/.claude/settings.json` wiring, the session-isolation story
(`MONITAURUS_HOOK_SESSION`), and the exact list of Bash commands the guard
refuses. Both hooks fail open: anything that goes wrong inside them exits 0 and
prints nothing.

## Register monitaurus as an MCP server

**Needs credentials:** no.

`monitaurus serve` speaks the Model Context Protocol over stdin and stdout — no
network listener — so an agent can start a wait as a tool call instead of
spawning a process per wait. Register it once:

```sh
claude mcp add monitaurus -- monitaurus serve --transport stdio
```

The command it registers, which you can run by hand to check the binary is
reachable:

<!-- test: mcp-serve syntax -->
```sh
monitaurus serve --transport stdio
```

**Syntax-checked by tests.** Four tools are exposed:

| Tool | Arguments | What it does |
| --- | --- | --- |
| `watch_start` | `config` (required), `timeout` | Starts a run and returns a watch id immediately. `config` is one inline condition object, a whole configuration document with a `conditions` map, or the document body as a string. |
| `watch_result` | `watch_id` (required), `wait` | Reports a watch's status, its exit code and reason, and the match events it produced. With `wait: true` it blocks until the watch finishes. |
| `watch_cancel` | `watch_id` (required) | Cancels a running watch and reports how it ended. |
| `watch_list` | none | Lists every watch this session started. |

A `watch_start` + `watch_result{wait:true}` pair is the whole idiom. An inline
condition looks exactly like one entry of a config file's `conditions` map:

```json
{"config": {"source": "http", "url": "https://app.example.com/healthz", "status": "200", "jq": ".status == \"healthy\""}, "timeout": "10m"}
```

Credentials resolve exactly as on the command line, and the same redaction
applies — except `stdin:`, which fails here because stdin carries the protocol.
A client disconnect cancels every wait the session started and exits 0.

## Describe a run in a config file

**Needs credentials:** as the conditions require, always as references.

A config file is the only way to wait for several things at once, and
`--any`/`--all` decide what "done" means. Secrets must be references here —
a literal is a validation error, because a config file gets committed.

<!-- test: ci-config -->
```yaml
# ci.yaml
version: 1
defaults:
  mode: any
  timeout: 30m
  interval: 15s
  keepalive: 1m
  max_payload: 16384
conditions:
  checks-green:
    source: exec
    cmd: gh pr checks 1234 --json state
    jq: 'all(.[]; .state == "SUCCESS")'
  checks-failed:
    source: exec
    cmd: gh pr checks 1234 --json state
    jq: 'any(.[]; .state == "FAILURE")'
  build-log-broke:
    source: file
    path: ./build.log
    regex: '(?i)\bFAILED\b'
```

Validate it without running anything — this compiles every matcher and
confirms every source is in the build:

<!-- test: config-check -->
```sh
monitaurus check -c ci.yaml
```

```console
ci.yaml: ok, 3 condition(s)
```

**Executed by tests.** Then run it. With `mode: any` the first condition to
match ends the run, and the event's `condition` field says which one did:

<!-- test: config-run syntax -->
```sh
monitaurus wait -c ci.yaml
```

```json
{"event":"open","ts":"2026-12-11T04:55:02.001Z","condition":"build-log-broke,checks-failed,checks-green"}
{"event":"match","ts":"2026-12-11T04:55:46.310Z","seq":1,"condition":"checks-green","source":"exec","target":"gh pr checks 1234 --json state","matched":{"checks-green":"true"},"payload":[{"state":"SUCCESS"}]}
{"event":"done","ts":"2026-12-11T04:55:46.310Z","exit_code":0,"reason":"matched"}
```

**Syntax-checked by tests** (it needs `gh` and a real pull request). `check`
reports every problem in one pass, each with the path of the field at fault:

```console
$ monitaurus check -c broken.yaml
2 problems in config:
  conditions.checks-green.interval: invalid duration "15 seconds": want a value like "30s", "5m" or "1h30m"
  conditions.deploy.url: url is not a field of source "exec"; exec accepts cmd, extract, interval, jq, jsonpath, negate, regex, timeout
$ echo $?
2
```

The flag form and the file form go through the same validator, so anything
`check` accepts, `wait -c` can run.
