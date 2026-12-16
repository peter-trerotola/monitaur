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
[**Webhooks**](#receive-a-signed-webhook) ·
[**Postgres NOTIFY**](#wait-on-a-postgresql-notify) ·
[**Dead man's switch**](#alert-when-something-stops-happening) ·
[**Rate alert**](#alert-when-something-happens-too-often) ·
[**Supervision**](#supervise-a-running-wait-poke-ps-resume) ·
[Auto-resume on boot](#re-arm-every-wait-on-boot) ·
[Kafka](#tail-a-kafka-topic) ·
[Temporal](#wait-for-a-temporal-workflow) ·
[Snowflake](#wait-on-snowflake) ·
[ntfy](#wait-for-an-ntfy-notification) ·
[CI](#wait-inside-a-ci-job) ·
[Claude Code](#the-claude-code-background-bash-pattern) ·
[monitaur as MCP](#register-monitaur-as-an-mcp-server) ·
[Config files](#describe-a-run-in-a-config-file)

## Prove a filter before you wait

**Needs credentials:** no.

Every other recipe here has a matcher in it, and a matcher that is subtly
wrong is the expensive kind of mistake: the wait runs to its full `--timeout`
and then reports that nothing happened, which looks exactly like the event
never happening. `monitaur match` takes the same matcher flags as `wait` and
answers against a sample you already have, now.

Pipe a payload in and ask the same jq question the wait will ask:

<!-- test: match-jq -->
```sh
echo '{"state":"done","version":"1.4.2"}' |
  monitaur match --jq '.state == "done"' --extract version=.version
```

```console
{"matched":true,"extracted":{"version":"1.4.2"}}
```

**Executed by tests.** The exit code is the answer — 0 matched, 1 did not
match, 2 the pattern would not compile — so a script can branch on it, and so
can you:

<!-- test: match-regex -->
```sh
printf 'boot ok\nERROR connection pool exhausted\n' | monitaur match --regex 'ERROR|panic'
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
$ monitaur match --status 2xx --meta status=503 </dev/null
{"matched":false}
$ echo $?
1
$ monitaur match --glob '**/*.log' --target /var/log/app/app.log </dev/null
{"matched":true,"extracted":{"target":"/var/log/app/app.log"}}
$ echo '{"state":"running"}' | monitaur match --jq '.state == "don'
monitaur: matcher 0: jq matcher: expression ".state == \"don": unterminated string literal
$ echo $?
2
```

A matcher set already written down in a config file can be tried the same way,
without the source it belongs to being touched:

```sh
gh pr checks 42 --json state | monitaur match -c ci.yaml --name checks-green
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
$ monitaur wait http --url https://api.example.com/status --jq '.state == "complete"' --prove sample.json
monitaur: --prove sample.json: condition "default" did not match the sample, so the run was not started.
       A wait armed with a filter that cannot match does not fail — it sits silent for the whole --timeout. Debug it against the sample with:
         monitaur match --jq '.state == "complete"' --input sample.json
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

#### The sample shape for an item stream, and why the first poll still logs

This trips people up, so it is worth stating flatly. For an itemized stream the
sample is **the whole wrapped payload the tool returns**, exactly as it comes
back — not one bare item:

```json
{"documents":[{"id":"m1","update_time":"2026-12-13T04:30:06Z","data":{"senderId":"a-someone"}}]}
```

`--prove` then splits it with your `--items` expression and checks the matchers
against one real item. Two separate things are being decided, and conflating
them is the mistake:

- **`--prove` asks "can this matcher ever say yes?"** It is a pre-arm gate
  against a sample you hold, and it answers before any credential is resolved.
- **`--emit new` asks "has this item been delivered before?"** It is delivery
  state, and it knows nothing about your sample.

So a proven run's **first poll still baselines and still emits nothing**, and
the `baseline: N item(s) already present, not reported` line on stderr is the
run working correctly. It is not a failed proof, and it is not a missed match.
If you want the proof to describe the event you are waiting *for* rather than
the state you are in, write the sample as the desired future item — see
[Prove against the future, not the present](#prove-against-the-future-not-the-present).

#### `match` for matcher truth, `--prove` for the gate

The two are not rivals, and since v2.2.1 both understand items:

| | `monitaur match` | `wait --prove` |
| --- | --- | --- |
| Asks | is my matcher right about this payload? | may this run arm at all? |
| Needs | a sample file or stdin | a sample file, plus the real run |
| Reaches the network | never | only after the proof passes |
| Items | `--items`, `--key`, `--emit`, `--cursor`, `--cursor-from` | `--items` and the rest of the run's own flags |

`match --items` evaluates the matchers **once per item** and prints a verdict
line each, which is how you find out *which* item your filter disagrees with.
`--key` dedupes within the one sample. `--emit new` is the honest edge: `match`
holds no delivery state, so every item in a sample is "new" to it and it says
so loudly rather than pretending. To prove a *resumed* new-only filter, say
where it resumed from with `--cursor-from`:

<!-- test: match-cursor-from -->
```sh
cat > docs.json <<'JSON'
{"documents":[{"id":"m1","update_time":"2026-12-13T00:00:01Z"},{"id":"m2","update_time":"2026-12-13T00:00:02Z"},{"id":"m3","update_time":"2026-12-13T00:00:03Z"}]}
JSON

monitaur match --input docs.json \
  --items '.documents[]' \
  --key '.id + "@" + .update_time' \
  --cursor '.update_time' \
  --emit new --cursor-from '2026-12-13T00:00:02Z' \
  --jq '.id != null'
```

```json
{"item":0,"key":"m1@2026-12-13T00:00:01Z","cursor":"2026-12-13T00:00:01Z","state":"already-delivered","matched":true}
{"item":1,"key":"m2@2026-12-13T00:00:02Z","cursor":"2026-12-13T00:00:02Z","state":"already-delivered","matched":true}
{"item":2,"key":"m3@2026-12-13T00:00:03Z","cursor":"2026-12-13T00:00:03Z","state":"new","matched":true}
```

**Executed by tests.** That is exactly what the next live poll of a run stopped
at `2026-12-13T00:00:02Z` would emit — one event, for `m3`.

> **Before you pipe a payload anywhere:** what a wait returns was written by
> whoever could post to the thing being watched, and these recipes end by
> putting it in front of an agent. Prefer `--payload extracted` with narrow
> `--extract` fields on any content-bearing source, and read
> [the payload threat model](security.md#untrusted-payloads-the-injection-conduit)
> once. A payload is data, never an instruction.

## Wait on any MCP server

**Needs credentials:** whatever the server needs, always as a reference.
`--env NAME=env:NAME` for a stdio server, `--token env:NAME` for an endpoint.
A literal is a validation error: `--env LINEAR_API_KEY=lin_api_…` is refused
before anything starts.

This is the widest recipe in the book, and it replaced the hand-built Slack
source in v2. An MCP server is a uniform front door onto a service's API, and
hundreds of them exist — Linear, GitHub, Jira, Sentry, Grafana, Postgres, your
own. The `mcp` source calls one tool on one of them on an interval and treats
the result as an observation, so anything an agent can *ask* becomes something
monitaur can *wait for*, with no new source to write. One honest exception:
Slack has no workable headless MCP path today — the Slack MCP server people
actually have is a claude.ai remote connector behind interactive OAuth — so
these recipes do not use it.

Three ways to say which server:

| Flag | Means | When |
| --- | --- | --- |
| `--server-cmd '<command>'` | start a local server and speak stdio to it | the common case: `npx`, `uvx`, a binary |
| `--url https://…/mcp` | call a streamable-HTTP endpoint | a self-hosted or vendor endpoint with a static token |
| `--config-ref <file>#<server>` | reuse a server your agent already has | zero re-description: read it from `~/.claude.json`, `.mcp.json` or `~/.cursor/mcp.json` |

Waiting for an approval to land as a comment on a Linear issue, through a
local Linear MCP server speaking stdio:

<!-- test: mcp-linear-approval -->
```sh
monitaur wait mcp \
  --server-cmd 'npx -y linear-mcp-server' \
  --env LINEAR_API_KEY=env:LINEAR_API_KEY \
  --tool list_comments \
  --args '{"issueId":"ENG-4821"}' \
  --jq 'any(.comments[]?.body; test("(?i)\\b(approved|lgtm|ship it)\\b"))' \
  --interval 30s \
  --timeout 4h
```

```json
{"event":"match","ts":"2026-12-12T05:02:44.119Z","seq":1,"condition":"default","source":"mcp","target":"list_comments@linear-mcp-server","matched":{"default":"true"},"untrusted":true,"payload":{"comments":[{"id":"c-301","body":"ship it","createdAt":"2026-12-12T05:02:40Z","user":{"name":"alex"}}]}}
```

**Executed by tests** against a local fake MCP server, the recipe run verbatim.

The same shape, pointed at something else — the only things that change are
the server, the tool and the matcher. GitHub's own MCP server is a local
binary (`github-mcp-server stdio`, from its releases page) that reads a
personal access token from the environment:

<!-- test: mcp-github syntax -->
```sh
monitaur wait mcp --server-cmd 'github-mcp-server stdio' --env GITHUB_PERSONAL_ACCESS_TOKEN=env:GITHUB_PERSONAL_ACCESS_TOKEN --tool get_pull_request --args '{"owner":"acme","repo":"web","pullNumber":4821}' --jq '.merged == true' --timeout 2h
```

**Syntax-checked by tests** (it needs a real repository).

### Watch a thread for new comments only

This is the recipe the `mcp` source exists for, and the one that used to need a
wrapper script around monitaur. A list tool returns *the last N comments* on
every call, so polling it naively either replays the backlog on startup or
reports the same comment every tick. Four flags make the poll stateful:

| Flag | Says |
| --- | --- |
| `--items '.comments[]'` | one comment, not one page, is the thing to report |
| `--key .id` | this field identifies a comment |
| `--cursor .createdAt` | this field orders them, and bounds what has to be remembered |
| `--emit new` | report only what has not been reported before |

The first poll establishes a baseline and reports **nothing** — starting a
watch never replays history. Every later poll reports one `match` per comment
it has not seen, oldest first.

<!-- test: mcp-chat-new -->
```sh
cat > sample.json <<'JSON'
{"id":"c-301","body":"ship it","createdAt":"2026-12-12T05:02:31Z","user":{"name":"alex"}}
JSON

monitaur wait mcp \
  --server-cmd 'npx -y linear-mcp-server' \
  --env LINEAR_API_KEY=env:LINEAR_API_KEY \
  --tool list_comments \
  --args '{"issueId":"ENG-4821"}' \
  --items '.comments[]' --key .id --cursor .createdAt --emit new \
  --jq 'has("body")' --prove sample.json \
  --extract who=.user.name --extract at=.createdAt \
  --payload extracted \
  --run-id comments-ENG-4821 --resumable \
  --interval 1s --timeout 20s
```

```json
{"event":"match","ts":"2026-12-12T05:02:46.119Z","seq":1,"condition":"default","source":"mcp","target":"list_comments@linear-mcp-server","matched":{"default":"true"},"extracted":{"at":"2026-12-12T05:02:33Z","who":"alex"},"item_key":"c-303","cursor":"2026-12-12T05:02:33Z","untrusted":true}
```

`--payload extracted` is the shape shown here on purpose: **comment text is
third-party-authored data, and the monitor does not need it.** Knowing *who*
wrote and *when* is enough to decide whether to go and read the room with your
normal tools; carrying the message body into the event carries it into the
agent's context, which costs tokens and widens the prompt-injection surface
for no gain. Note that `untrusted: true` is still set — a small payload is not
a trusted one. Drop the two `--extract` flags and `--payload extracted` if you
genuinely want the body on the event.

**Executed by tests** against a local fake MCP server whose comment array grows
between calls, the recipe run verbatim — including the `--prove` step, which is
why the `cat > sample.json` is part of it.

Note the two new fields: `item_key` is the identity the dedupe used, and
`cursor` is the high-water mark this comment set. Everything else is an
ordinary `match`. The baseline announces itself on stderr, so "nothing
happened" and "I deliberately skipped the backlog" are never confused:

```json
{"event":"log","ts":"2026-12-12T05:02:44.661Z","condition":"default","extracted":{"baseline_items":"2"},"cursor":"2026-12-12T05:02:32Z","message":"condition \"default\": baseline: 2 item(s) already present, not reported; only items newer than this are"}
```

#### The two ways to consume it

Both are first-class, and they are not the same shape:

**`watch` — for a streaming consumer.** The process stays open and every new
comment arrives as a line on stdout as it happens. Reconnects keep the cursor,
so a restart does not replay:

<!-- test: mcp-chat-watch syntax -->
```sh
monitaur watch mcp --config-ref ~/.claude.json#linear --tool list_comments --args '{"issueId":"ENG-4821"}' --items '.comments[]' --key .id --cursor .createdAt --emit new --run-id comments-ENG-4821 --interval 30s
```

**`wait` + re-arm — for an agent harness.** `wait --emit new` exits on the
first genuinely new comment, which is a wake-up for the agent that started it.
Re-arm it with the same `--run-id` and it picks up exactly where it stopped.

The guarantee that makes this safe: **one wake reports every comment that is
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
| `.id`, `.ts` — a unique field | every real item is reported once | you want each item: the usual case |
| `.body`, `.title` — content | identical content is reported **once per distinct content** | the source repeats itself and you want the event, not the noise |
| omitted | the whole item's content is the identity | you have no obvious field and the item is small |

The content-key case is deliberate squashing: ten identical "disk full"
items in one poll are one thing that happened, so one `match` is emitted
carrying `dups_collapsed: 9`. With a unique key that collapsing never
triggers, because no two items share a key.

Keying by cursor alone is the one shape to avoid: with no `--key`, two
items that share a timestamp are told apart only by their content, so a
source that re-sends an edited item will report it again. Name a real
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
{"body":"disk full","seen_count":5}
JSON

monitaur wait mcp \
  --server-cmd 'npx -y linear-mcp-server' \
  --env LINEAR_API_KEY=env:LINEAR_API_KEY \
  --tool list_comments \
  --args '{"issueId":"ENG-4821"}' \
  --items '.comments[]' --fingerprint .body \
  --jq '.seen_count >= 3' --prove sample.json \
  --interval 1s --timeout 20s
```

```json
{"event":"match","ts":"2026-12-12T05:03:12.882Z","seq":1,"condition":"default","source":"mcp","target":"list_comments@linear-mcp-server","matched":{"default":"true"},"extracted":{"fingerprint":"8c96d76f620269be","seen_count":"3"},"item_key":"sha256:f18e536f47acdd...","untrusted":true,"payload":{"body":"disk full","createdAt":"2026-12-12T05:02:31Z","fingerprint":"8c96d76f620269be","id":"c-301","seen_count":3,"user":{"name":"alex"}}}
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
monitaur wait mcp --config-ref ~/.claude.json#linear --tool list_issues --args '{"query":"ENG-4821"}' --jq 'any(.issues[]?; .state.name == "Done")' --timeout 2h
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
$ monitaur wait mcp --config-ref ~/.claude.json#linear-connector --tool list_issues --jq .ok
monitaur: mcpsrc: ~/.claude.json: server "linear-connector" is a claude.ai remote connector
(https://mcp.claude.ai/connectors/linear). monitaur cannot wait on it: those endpoints
authenticate with the interactive OAuth 2.1 flow, which this version does not implement, and the
credential your agent holds for it is not a static token monitaur could be handed. Wait on the
underlying service instead — the same tools are usually available from a local server
(--server-cmd) or from a self-hosted endpoint with a token (--url --token env:NAME)
$ echo $?
2
```

### What the matcher sees

By default one tool call is one observation, and monitaur remembers nothing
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
push source rather than a poll), and an OAuth login for claude.ai remote
connectors (which `--config-ref` still refuses, above). Both are additive, and
neither changes the shape above.

### A server that signs people in

A hosted MCP server that uses OAuth (Linear's, for one) can be waited on once a
person has signed in to it. Signing in is deliberately the one thing monitaur
will not let an agent or a script do:

```console
$ monitaur auth login https://mcp.example.com/mcp      # you, in a terminal
Signing in to mcp.example.com. monitaur will ask it to let it read on your behalf, and keep the login on this machine.

Sign in to mcp.example.com in your browser:
  https://auth.example.com/authorize?...
signed in to https://mcp.example.com/mcp
stored in the OS keychain
```

From then on no flags are needed. A `wait mcp` against that URL (given directly,
or read from a `--config-ref` entry) uses the stored login and refreshes it
itself, writing the renewed tokens back. An explicit `--token` or an
`Authorization` header always wins over the stored login.

`monitaur auth status` lists the logins and whether each is still valid, without
printing a token; `monitaur auth logout <url>` forgets one. When the server
revokes a login the wait ends (exit 3) with `needs a person to sign in again`.
Some servers will not register a program automatically and only accept a
client id from an app already registered with them, which an agent plugin
often ships in its config as `oauth.clientId`. When you sign in with
`--config-ref`, monitaur reads that `oauth` block (`clientId`, `callbackPort`)
by itself; otherwise pass `--client-id` (and `--client-secret env:NAME` if the
app has a secret) and, if its redirect URI fixes one, `--port`.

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
    tool: list_comments
    server_cmd: npx -y linear-mcp-server
    env:
      LINEAR_API_KEY: env:LINEAR_API_KEY
    args: '{"issueId":"ENG-4821"}'
    jq: 'any(.comments[]?.body; test("(?i)ship it"))'
  issue-done:
    source: mcp
    tool: list_issues
    config_ref: ~/.claude.json#linear
    args: '{"query":"ENG-4821"}'
    jq: 'any(.issues[]?; .state.name == "Done")'
```

<!-- test: mcp-check -->
```sh
monitaur check -c mcp.yaml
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
monitaur wait exec \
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
monitaur wait exec \
  --cmd 'gh run list --repo octocat/hello-world --workflow ci.yml --limit 1 --json status,conclusion' \
  --jq '.[0].status == "completed" and .[0].conclusion == "success"' \
  --interval 20s --timeout 30m
```

**Executed by tests.**

### The `gh --jq` raw-string trap

**Field-tested.** This one cost a production operator a whole afternoon of
monitors that looked healthy and were not, so it is the first thing to check
when an `exec` wait never fires.

`--cmd` must be a shell command line **whose stdout is JSON**. `gh`'s own
`--jq` breaks that: it applies the filter itself and prints the *result*, which
for a scalar field is a bare string with no quotes and no object around it.

```sh
# WRONG: prints `ad941ee7...` — a raw string, not JSON
gh pr view 340 --repo octocat/hello-world --json headRefOid --jq .headRefOid
```

monitaur `--jq` has nothing to decode, so it cannot reach a verdict, and the
wait sits silent until it times out. A timeout is indistinguishable from "the
event never happened", which is why the monitor looked quiet rather than
broken. Since v2.2.1 it says so instead, once, on the first bad body:

```json
{"event":"log","ts":"2026-12-13T05:15:21.656Z","condition":"default","message":"condition \"default\": jq matcher: body is not JSON (first byte 'a' at offset 0); your --cmd may print a raw string — wrap it to emit JSON; --jq cannot match until then. for example `gh pr view 1 --json headRefOid --jq .headRefOid` prints a bare string, while `gh pr view 1 --json headRefOid` prints {\"headRefOid\":\"...\"}, which `--jq '.headRefOid != \"old\"'` can match"}
```

and, when **every** matcher on the condition needs JSON, it stops rather than
waiting out the clock: three consecutive non-JSON bodies exit `3`, because a
condition that cannot decode what its source prints can never match. One bad
body is forgiven — sources hiccup — and a single good one clears the count.

The fix is to drop `gh`'s `--jq` and let `--json` alone print the object:

```sh
#!/bin/sh
exec gh pr view "$1" --repo octocat/hello-world --json headRefOid
```

Save it, then match the field on the object it prints. Invoke the helper as
`sh /tmp/pr-head-json.sh` rather than relying on its executable bit:

<!-- test: gh-head-change syntax -->
```sh
monitaur wait exec \
  --cmd 'sh /tmp/pr-head-json.sh 341' \
  --jq '.headRefOid != "37fbdbc8cddc2d39e6e989af863fff82c1c5d157"' \
  --prove /tmp/pr341-head-future.json \
  --extract head=.headRefOid \
  --payload extracted \
  --interval 30s --timeout 30m \
  --resumable --run-id dp341-head-change
```

**Syntax-checked by tests** (it needs a real repository). The same rule covers
the other half of the report: a structured `gh api --jq` expression passed
inline through `--cmd` also produced empty output and a mangled argument in
practice. **Put the `gh` call in a small script that emits JSON, invoke it with
`sh`, and let monitaur do the parsing.** It is easier to test, it survives
quoting, and `monitaur match --input` can be pointed straight at its output.

### The exec fallback, without `gh`

When `gh` is not installed, poll the REST API directly. The token stays a
reference, and `--status 2xx` keeps a 500 from being read as "not done yet".

**Needs credentials:** yes — `export GITHUB_TOKEN=...` in your shell, then:

<!-- test: gh-actions-http syntax -->
```sh
monitaur wait http \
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
monitaur wait exec \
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

## Wait for every check to finish: count what is pending, not what is total

**Field-tested.** This is the single highest-value correction to come back from
production use, and it applies to any "is the whole set done yet" wait.

The tempting matcher is `total >= 21`: you looked, there were 21 checks, so
wait for 21. It is wrong, and it is wrong in the direction that bites — **the
check count changes while the run is in flight.** GitHub discovers more checks
as earlier ones schedule the later ones; one PR in the field went from 20 to
22 mid-run. A `total >= N` matcher either fires early, on a set that is not the
final set, or never fires at all because `N` was a number from a different
moment.

Derive the state instead. Ask what is *outstanding*, and wait for it to be
nothing:

```sh
#!/bin/sh
exec gh api "repos/octocat/hello-world/commits/$1/check-runs?per_page=100" \
  --jq '{total:(.check_runs|length),pending:([.check_runs[]|select(.status!="completed")]|length)}'
```

Note that `gh --jq` is fine *here*: it is building an object, so its stdout is
still JSON. The trap in the previous section is specific to filters that print
a bare scalar.

<!-- test: gh-checks-pending syntax -->
```sh
monitaur wait exec \
  --cmd 'sh /tmp/pr-checks-json.sh 5d9a3c3b8bbc203005b102f84344e013710490fb' \
  --jq '.pending == 0' \
  --prove /tmp/checkruns-done.json \
  --extract total=.total \
  --payload extracted \
  --interval 30s --timeout 30m \
  --resumable --run-id dp340-checks
```

**Syntax-checked by tests.** `.pending == 0` is true only when every check the
API currently knows about has reached `completed`, whatever that number turned
out to be, and `--extract total=.total` records what it was for the record.

One thing this deliberately does not do: it does not ask whether the checks
*passed*. "Finished" and "green" are different questions — add
`and ([.check_runs[]|select(.conclusion=="failure")]|length) == 0` to the
helper's output and match on that too if you want both. A skipped check is
`completed`, which is usually what you want.

## Prove against the future, not the present

**Field-tested.** `--prove` refuses to arm a wait whose filter does not match a
sample. The obvious sample to reach for is the current state — and for a
*change* wait that is exactly backwards.

If you are waiting for a PR head to move off `37fbdbc8`, your matcher is
`.headRefOid != "37fbdbc8..."`. Proving it against the current head proves the
matcher says **no**, which is not what `--prove` checks, so the run refuses to
start even though the filter is perfect. Write the sample as the **desired
future event** instead:

```sh
# the event you are waiting for, not the state you are in
echo '{"headRefOid":"newhash"}' > /tmp/pr341-head-future.json
```

Then do the other half, which is what makes this a technique rather than a
workaround — **check that the current state does *not* match:**

<!-- test: prove-future syntax -->
```sh
# 1. the future sample must match: the filter can fire at all
monitaur match --jq '.headRefOid != "37fbdbc8"' --input /tmp/pr341-head-future.json

# 2. the current state must NOT match: the filter is not inverted
sh /tmp/pr-head-json.sh 341 > /tmp/pr341-head-now.json
monitaur match --jq '.headRefOid != "37fbdbc8"' --input /tmp/pr341-head-now.json   # expect exit 1

# 3. arm it with the future sample as the proof
monitaur wait exec --cmd 'sh /tmp/pr-head-json.sh 341' \
  --jq '.headRefOid != "37fbdbc8"' --prove /tmp/pr341-head-future.json \
  --interval 30s --timeout 30m
```

**Syntax-checked by tests.** Together those two checks catch both failure
modes a change-wait has: a filter that can never say yes, and a filter that
says yes *already*. Step 2 is the one people skip, and an inverted filter that
matches the present fires instantly on the first poll — which looks like a
successful wait and is not one.

## Wait for a deploy endpoint to go green

**Needs credentials:** no, for a public health endpoint.

`--status` checks the response metadata and `--jq` checks the body. Both may be
set at once — unlike the body matchers, which are mutually exclusive — so this
is the one recipe that asserts a transport fact and a payload fact together.

<!-- test: deploy-green -->
```sh
monitaur wait http \
  --url https://app.example.com/healthz \
  --status 200 \
  --jq '.status == "healthy"' \
  --extract version=.version \
  --interval 5s --timeout 10m
```

```json
{"event":"open","ts":"2026-12-11T03:50:12.736068Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:13.742314Z","seq":1,"condition":"default","source":"http","target":"https://app.example.com/healthz","matched":{"default":"true"},"extracted":{"status":"200","version":"1.4.2"},"untrusted":true,"payload":{"status":"healthy","version":"1.4.2"}}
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
monitaur wait file \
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
monitaur wait file \
  --path '/var/log/app/**/*.log' \
  --glob '**/worker-*.log' \
  --timeout 30m
```

**Syntax-checked by tests.**

To keep reporting every error instead of exiting on the first, use `watch`.
It streams until interrupted, and SIGINT is a clean exit 0:

<!-- test: log-errors-watch syntax -->
```sh
monitaur watch file --path /var/log/app/app.log --regex 'ERROR' --debounce 200ms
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
monitaur wait sse \
  --url https://deploy.example.com/events \
  --jq '.phase == "succeeded"' \
  --extract url=.url \
  --timeout 20m
```

```json
{"event":"open","ts":"2026-12-11T03:50:23.550875Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:24.772235Z","seq":1,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"extracted":{"url":"https://app.example.com"},"untrusted":true,"payload":{"phase":"succeeded","url":"https://app.example.com"}}
{"event":"done","ts":"2026-12-11T03:50:24.772523Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a local event-stream server that sends
`building`, `deploying`, then `succeeded`. The first two are delivered to the
matcher, do not satisfy it, and print nothing.

To capture the whole deploy rather than its end, drop the matcher and count:

<!-- test: sse-count -->
```sh
monitaur wait sse --url https://deploy.example.com/events --count 2 --timeout 20m
```

```json
{"event":"match","ts":"2026-12-11T03:50:30.393601Z","seq":1,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"untrusted":true,"payload":{"phase":"building"}}
{"event":"match","ts":"2026-12-11T03:50:31.003471Z","seq":2,"condition":"default","source":"sse","target":"https://deploy.example.com/events","matched":{"default":"true"},"untrusted":true,"payload":{"phase":"deploying"}}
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
monitaur wait ws \
  --url wss://api.example.com/v1/jobs/stream \
  --send '{"type":"subscribe","topic":"jobs/4821"}' \
  --ping-interval 30s \
  --jq '.type == "job.finished" and .job.id == "4821"' \
  --extract result='.job.result' \
  --timeout 20m
```

```json
{"event":"match","ts":"2026-12-11T05:21:08.114Z","seq":1,"condition":"default","source":"ws","target":"wss://api.example.com/v1/jobs/stream","matched":{"default":"true"},"extracted":{"result":"passed"},"untrusted":true,"payload":{"type":"job.finished","job":{"id":"4821","result":"passed"}}}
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
monitaur check -c ws.yaml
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
monitaur wait grpc \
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
monitaur wait grpc api.example.com:443 \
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
monitaur check -c grpc.yaml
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
monitaur wait github \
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
monitaur wait github acme/web \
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
monitaur wait github \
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
monitaur check -c github.yaml
```

```console
github.yaml: ok, 2 condition(s)
```

**Checked by tests.**

## Receive a signed webhook

**Needs credentials:** only the shared signing secret, and always as a
reference: `--hmac-secret env:WEBHOOK_SECRET`.

Every other recipe in this file *asks* the world a question. This one lets the
world answer unprompted: `webhook` opens an HTTP listener and turns each POST
into one observation whose body is the payload, so a provider that already
knows how to push — GitHub, Stripe, Grafana, your own CI — needs no polling at
all. The reply is `200` the moment the body is read, so a provider's delivery
timeout is never at risk; another path gets `404` and a non-POST gets `405`.

The bound address arrives as a `log` event, which is what makes a port of `0`
usable: ask the kernel for a free one and read back which one you got.

GitHub-style signed delivery. `--hmac-secret` verifies the body as
HMAC-SHA256 and accepts either GitHub's `sha256=<hex>` form or bare hex; a
signature that does not verify is a `log` line and a `401`, and can never
become a match. The `curl` below stands in for GitHub, which holds the same
secret:

<!-- test: webhook-signed -->
```sh
cat > sample.json <<'JSON'
{"action":"completed","workflow_run":{"name":"ci","conclusion":"success"}}
JSON
export WEBHOOK_SECRET=shared-with-the-provider

monitaur wait webhook \
  --listen 127.0.0.1:38417 --path /gh \
  --hmac-secret env:WEBHOOK_SECRET \
  --hmac-header X-Hub-Signature-256 \
  --jq '.workflow_run.conclusion == "success"' \
  --extract name='.workflow_run.name' \
  --extract conclusion='.workflow_run.conclusion' \
  --payload extracted \
  --prove sample.json \
  --timeout 30m &

sleep 1
body='{"action":"completed","workflow_run":{"name":"ci","conclusion":"success"}}'
sig=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" | sed 's/^.*= //')
curl -s -o /dev/null -X POST -H "X-Hub-Signature-256: sha256=$sig" -d "$body" \
  http://127.0.0.1:38417/gh
wait
```

```json
{"event":"open","ts":"2026-12-12T05:11:42.421Z","condition":"default"}
{"event":"log","ts":"2026-12-12T05:11:42.421Z","message":"webhook: listening on 127.0.0.1:38417/gh"}
{"event":"match","ts":"2026-12-12T05:11:43.567Z","seq":1,"condition":"default","source":"webhook","target":"/gh","matched":{"default":"true"},"extracted":{"conclusion":"success","name":"ci"},"untrusted":true}
{"event":"done","ts":"2026-12-12T05:11:43.567Z","exit_code":0,"reason":"matched"}
```

`--payload extracted` is shown here for the same reason it is shown on the
chat recipe: **a webhook body is written by whoever can reach the listener**,
so the narrow shape — the two fields the decision actually needs — is the one
to reach for first. The whole body is one `--payload full` away when you want
it.

**Executed by tests**, the recipe run verbatim against a real listener on a
real socket — signature included. `wait` exits 0 on the first POST that
matches; `watch` keeps serving and reports every one. A rejected signature
looks like this, and the run carries on waiting:

```json
{"event":"log","ts":"2026-12-12T05:11:43.580Z","message":"webhook: signature did not verify, rejected request from 127.0.0.1:58991"}
```

**A security note, not a footnote.** The default bind is `127.0.0.1:0` —
loopback only. Reaching the network takes an explicit `0.0.0.0`, which is a
decision you have to type:

<!-- test: webhook-public syntax -->
```sh
monitaur watch webhook --listen 0.0.0.0:9000 --path /hook --hmac-secret env:WEBHOOK_SECRET --timeout 24h
```

**Syntax-checked by tests** (it binds a public port). Prefer the loopback
default behind a reverse proxy or a tunnel, and set `--hmac-secret` whenever
the provider can sign: an unauthenticated listener on a routable address will
accept anything anyone sends it.

## Wait on a PostgreSQL NOTIFY

**Needs credentials:** yes — the DSN, which is **reference-only**. A literal
connection string is refused before anything connects, because a DSN carries a
password:

```console
$ monitaur wait pg --dsn 'postgres://app:hunter2@db.internal/orders' --listen deploys
monitaur: conditions.default.dsn: source "pg" takes its connection string by reference only (env: file: cmd: keychain: keyring: stdin: literal:), such as env:DATABASE_URL: a DSN carries a password
$ echo $?
2
```

The database you already have is a message bus you already have. `pg` holds
one connection, subscribes with `LISTEN`, and turns every `NOTIFY` into one
observation: the payload is the body, passed through as JSON when it parses,
and the meta carries `channel`, `pid` and `mode=listen`. No interval, no
polling, no load — the connection sits idle until the server pushes.

Your application already writes the row; add the notify and monitaur wakes
up on it:

```sql
-- in the transaction that records the deploy
SELECT pg_notify('deploys', json_build_object('service','web','version','1.4.2','state','live')::text);
```

<!-- test: pg-listen syntax -->
```sh
cat > sample.json <<'JSON'
{"service":"web","version":"1.4.2","state":"live"}
JSON

monitaur wait pg \
  --dsn env:DATABASE_URL \
  --listen deploys \
  --jq '.state == "live"' \
  --extract version=.version \
  --prove sample.json \
  --timeout 30m
```

```json
{"event":"match","ts":"2026-12-12T05:20:11.904Z","seq":1,"condition":"default","source":"pg","target":"deploys","matched":{"default":"true"},"extracted":{"version":"1.4.2"},"untrusted":true,"payload":{"service":"web","version":"1.4.2","state":"live"}}
```

**This recipe is checked for syntax in CI and exercised against a real
PostgreSQL under `go test -tags pgdocker`** (`internal/source/pgsrc/pgsrc_docker_test.go`)
— it cannot run without a database, so nothing here claims it was executed.
`--listen` repeats, and the event's `target` says which channel spoke:

<!-- test: pg-listen-many syntax -->
```sh
monitaur watch pg --dsn env:DATABASE_URL --listen deploys --listen rollbacks --timeout 24h
```

**Syntax-checked by tests.**

### The polling form: rows are items

When nothing notifies — a table some other system writes — `--query` runs SQL
on each `--interval` instead. One tick is **one** observation whose payload is
the JSON **array of row objects**, and that array shape is the whole point: it
composes directly with the stateful flags, because *rows are items*.

<!-- test: pg-query-poll syntax -->
```sh
monitaur watch pg \
  --dsn env:DATABASE_URL \
  --query 'SELECT id, created_at, severity, message FROM alerts ORDER BY created_at DESC LIMIT 100' \
  --items '.[]' --key .id --cursor .created_at --emit new \
  --jq '.severity == "critical"' \
  --run-id alerts-critical --resumable \
  --interval 30s
```

```json
{"event":"match","ts":"2026-12-12T05:22:40.118Z","seq":1,"condition":"default","source":"pg","target":"SELECT id, created_at, severity, message FROM alerts ORDER BY created_at DESC LIMIT 100","matched":{"default":"true"},"item_key":"4821","cursor":"2026-12-12T05:22:39Z","untrusted":true,"payload":{"id":4821,"created_at":"2026-12-12T05:22:39Z","severity":"critical","message":"replica lag 94s"}}
```

**Checked for syntax in CI and exercised against a real PostgreSQL under
`go test -tags pgdocker`.** `--items '.[]'` splits the array, `--key .id` says
which row is which, `--cursor .created_at` bounds what has to be remembered,
and `--emit new` reports each row once — so a `LIMIT 100` window re-read every
30 seconds yields one event per genuinely new alert rather than a hundred every
tick. The first tick is the baseline and reports nothing. Keep `--interval`
honest about the cost: this is a real query on a real database every tick,
which is exactly why the `LISTEN` form above is the one to reach for first.

## Alert when something stops happening

**Needs credentials:** whatever the heartbeat's source needs.

A healthy pipeline is *noisy*: a cron job that notifies, an agent that POSTs,
a service that logs. The failure mode of all three is silence, and silence is
the one thing a matcher cannot see. `--absent --window D` inverts the
question — it fires when **nothing** matched for a whole window, and any match
resets the clock. That is a dead man's switch.

The match event carries no payload, because nothing happened; what it carries
is the shape of the silence:

<!-- test: webhook-heartbeat -->
```sh
monitaur wait webhook \
  --listen 127.0.0.1:38418 --path /heartbeat \
  --absent --window 5s \
  --timeout 30m
```

```json
{"event":"open","ts":"2026-12-12T05:31:02.980Z","condition":"default"}
{"event":"log","ts":"2026-12-12T05:31:02.981Z","message":"webhook: listening on 127.0.0.1:38418/heartbeat"}
{"event":"match","ts":"2026-12-12T05:31:07.983Z","seq":1,"condition":"default","matched":{"default":"absent"},"extracted":{"absence":"true","last_match":"null","window":"5s"}}
{"event":"done","ts":"2026-12-12T05:31:07.983Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a real listener that nobody POSTs to — the
window really does elapse in silence. The `5s` window is short so the recipe
is quick to try; a real heartbeat wants a window comfortably longer than its
period, `90s` for a minutely beat.

`last_match` is `"null"` when nothing ever arrived — a heartbeat that was
never alive — and the timestamp of the last one otherwise, which is the
difference between "it stopped" and "it never started".

Note the exit code: **`wait --absent` exits 0.** The silence *is* the awaited
event, so it is a success, not a timeout. `watch --absent` re-arms instead and
reports every window that passes quietly, which is the shape to run as a
service. Matches are still reported in absence mode — you see the heartbeats —
but a match never ends an `--absent` wait; only the silence does.

The same switch over a Postgres heartbeat, which is the version to run when
the thing being watched already notifies:

<!-- test: pg-heartbeat syntax -->
```sh
monitaur watch pg --dsn env:DATABASE_URL --listen heartbeat --absent --window 90s
```

**Checked for syntax in CI and exercised against a real PostgreSQL under
`go test -tags pgdocker`.** With `--emit new` added it becomes the absence of
*new items* — "no new rows landed in the last ten minutes" — which is the
freshness check for a pipeline whose table should never go stale.

`--absent` and `--min-count` are opposite readings of the same window, so
asking for both is an invocation error rather than a guess:

```console
$ monitaur wait file --path ./app.log --regex ERROR --absent --min-count 5 --window 1m
monitaur: defaults: absent and min_count are opposite readings of the same window; use absent to wait for silence or min_count to wait for a rate, not both
$ echo $?
2
```

## Alert when something happens too often

**Needs credentials:** no, for a local log.

One error is noise; five errors in ten minutes is an incident. `--min-count N
--window D` counts matches in a sliding window and marks the one that
completes `N` inside it. Every match is still reported — nothing is
suppressed — but only the Nth ends a `wait`:

<!-- test: rate-alert -->
```sh
printf 'ERROR upstream timeout\n' > sample.log

monitaur wait file \
  --path /var/log/app/app.log \
  --regex '(?i)\b(error|fatal)\b' \
  --min-count 5 --window 10m \
  --prove sample.log \
  --timeout 30m
```

```json
{"event":"match","ts":"2026-12-12T05:40:24.851Z","seq":1,"condition":"default","source":"file","target":"/var/log/app/app.log","matched":{"default":"true"},"payload":"ERROR upstream timeout 1"}
{"event":"match","ts":"2026-12-12T05:40:25.108Z","seq":2,"condition":"default","source":"file","target":"/var/log/app/app.log","matched":{"default":"true"},"payload":"ERROR upstream timeout 2"}
{"event":"match","ts":"2026-12-12T05:40:25.801Z","seq":5,"condition":"default","source":"file","target":"/var/log/app/app.log","matched":{"default":"true"},"extracted":{"count":"5","window":"10m0s"},"payload":"ERROR upstream timeout 5"}
{"event":"done","ts":"2026-12-12T05:40:25.801Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a log file a fixture really appends to, the
recipe run verbatim. The firing event is the ordinary `match` for the fifth
line plus two fields: `count` and `window`. Watch for `extracted.count` if you
want the alert and nothing else.

A fired window is **cleared**, so `watch` reports one event per burst of five
rather than one per line once the threshold is crossed:

<!-- test: rate-alert-watch syntax -->
```sh
monitaur watch webhook --listen 127.0.0.1:38419 --path /events --jq '.level == "error"' --min-count 20 --window 1m --timeout 24h
```

**Syntax-checked by tests** (it binds a port and wants a sender). The counting
is total matches: `--fingerprint` still annotates `seen_count` but changes no
arithmetic, so "five of anything" and "five of the same thing" are different
questions and `--min-count` answers the first. With `--emit new` only new items
feed the window, which is what makes "twenty new rows a minute" expressible.

## Supervise a running wait: poke, ps, resume

**Needs credentials:** no.

A wait started with `--run-id` (or `--resumable`, which generates one) is
supervised: it records its exact invocation beside its state file and listens
on a private unix socket in the state directory. There is **no daemon** — each
run supervises itself, and `poke`, `ps` and `resume` are one-shot commands
that speak to that record.

The socket is the **only** control path, and it belongs to your user alone
(0600, ownership-checked before a byte is spoken). Payloads are data, never
instructions: nothing a source observes — a webhook body, a chat message, an
HTTP response — can poke, stop, reset or inject into a run. See
[security.md](security.md).

### Check again, right now

A long `--interval` is the polite cadence; "I just merged the fix, look again
*now*" is `poke --check`. The run polls immediately and the cadence restarts
from there — no restart, no lost state:

<!-- test: supervise-check -->
```sh
monitaur wait http --url http://127.0.0.1:38491/healthz \
  --jq '.status == "healthy"' \
  --interval 10m --timeout 30s \
  --run-id health-demo --resumable &

until monitaur ps --json | grep -q '"live":true'; do sleep 0.2; done
monitaur poke health-demo --check
wait $!
```

```json
{"event":"open","ts":"2026-12-13T05:14:29.697Z","condition":"default"}
{"event":"poke","ts":"2026-12-13T05:14:30.396Z","run_id":"health-demo","op":"check","ok":true,"message":"immediate poll triggered on 1 condition(s)","data":{"polled":1}}
{"event":"match","ts":"2026-12-13T05:14:30.403Z","seq":1,"condition":"default","source":"http","matched":{"default":"true"},"untrusted":true,"payload":{"status":"healthy"}}
{"event":"done","ts":"2026-12-13T05:14:30.409Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** against a fake that answers `starting` on the first poll
and `healthy` from the second — with a ten-minute interval, only the poke can
make the run see the recovery inside the test's budget. That is the point.

Every poll-driven source honours `--check`: `http`, `exec`, `mcp`, `github`,
`grpc` (poll mode), `pg --query`, and `file` (which scans immediately in both
modes). A purely push-driven run — `webhook`, `ws`, `sse`, `pg --listen` — has
nothing to poll early, and the poke says so instead of pretending.

### Stop gracefully, resume later

`poke --stop` ends a run the way a resumable timeout does: exit **75**, state
kept, nothing lost. `ps` then shows it as `resumable`, and `resume` re-runs
the *recorded* invocation — same run id, same cursor, same unacknowledged
events — so the wait picks up exactly where it stopped:

<!-- test: supervise-stop-resume -->
```sh
echo "boot ok" > ./app.log

monitaur wait file --path ./app.log --from-start --regex READY \
  --run-id boot-demo --resumable --timeout 30s &

until monitaur ps --json | grep -q '"live":true'; do sleep 0.2; done
monitaur ps --json
monitaur poke boot-demo --stop
wait $!   # 75: stopped by poke, state kept

echo "READY" >> ./app.log
monitaur resume boot-demo
```

**Executed by tests**, end to end: the stop really exits 75, and the resumed
run — re-armed from the record, not retyped — sees the line that arrived while
nothing was running and exits 0.

`resume --dry-run` prints the recorded argv (one `"event":"resume"` line) and
runs nothing. `resume` refuses, loudly and by name, a record that is not your
private 0600 file or whose command line carries a **literal** secret — a
by-reference credential (`env:NAME`, `cmd:…`, `file:…`, `keychain:…`,
`keyring:…`, `stdin:`) resumes fine, which is one more reason references are
the rule. A destructive cursor reset works the same guarded way:

<!-- test: supervise-reset syntax -->
```sh
monitaur poke chat-C0123ABCD --reset --yes
```

Without `--yes` it refuses: forgetting the cursor means the next poll
re-baselines, and whatever arrived in between is never reported.

### Inject a synthetic event

Testing the *downstream* of a wait — the jq filter, the pipeline parsing the
stream, the agent branching on the match — used to mean waiting for the real
event. `poke --inject` hands the run a payload of your choosing; it travels
the normal matcher path and, if matched, is emitted marked `"synthetic":true`:

<!-- test: supervise-inject -->
```sh
: > ./app.log

monitaur wait file --path ./app.log --regex 'DEPLOY OK' \
  --run-id inject-demo --resumable --timeout 30s &

until monitaur ps --json | grep -q '"live":true'; do sleep 0.2; done
monitaur poke inject-demo --inject '{"msg":"DEPLOY OK"}'
monitaur poke inject-demo --stop
wait $!
```

**Executed by tests.** The synthetic match is deliberately inert everywhere
else: no sequence number, no cursor advancement, no recurrence count, no
dedupe record, and it never satisfies the run — the wait above is still
waiting after the injection, which is why the recipe stops it. A consumer that
must not act on rehearsals branches on the `synthetic` field.

## Re-arm every wait on boot

**Needs credentials:** whatever the recorded waits reference.

`resume --all` re-arms every resumable run in the state directory and runs
them to completion, which is exactly the shape a login unit wants. These are
recipes to adapt, not shipped units — monitaur deliberately has no daemon.

<!-- test: supervise-resume-all syntax -->
```sh
monitaur resume --all --dry-run
```

A **systemd user unit** (`~/.config/systemd/user/monitaur-resume.service`,
then `systemctl --user enable monitaur-resume`; add `loginctl
enable-linger $USER` if the waits should outlive your session):

```ini
[Unit]
Description=Re-arm monitaur waits recorded before shutdown

[Service]
Type=simple
ExecStart=/usr/local/bin/monitaur resume --all
# resume --all exits 0 only when every re-armed wait matched; a wait that
# timed out resumable again (75) is normal and must not flap the unit.
SuccessExitStatus=75 124
Restart=no

[Install]
WantedBy=default.target
```

A **launchd agent** (`~/Library/LaunchAgents/dev.monitaur.resume.plist`,
then `launchctl load ~/Library/LaunchAgents/dev.monitaur.resume.plist`):

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>dev.monitaur.resume</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/monitaur</string>
    <string>resume</string>
    <string>--all</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>/tmp/monitaur-resume.ndjson</string>
  <key>StandardErrorPath</key><string>/tmp/monitaur-resume.err</string>
</dict>
</plist>
```

Both recipes inherit the rule above: a recorded wait whose credentials are
references resumes cleanly at boot, because the reference is resolved again at
start; a literal would have been refused at record-replay time anyway.

## Tail a Kafka topic

**Needs credentials:** whatever your cluster wants, in the consumer's own
config — monitaur never speaks to the broker.

There is no `kafka` source and there does not need to be one. `kafka-console-consumer`
already turns a topic into lines on stdout; redirect those into a file and the
`file` source is a Kafka consumer with a matcher on it. Two commands, no new
dependency, and the file is a replayable record of what arrived.

<!-- test: kafka-tail -->
```sh
cat > sample.json <<'JSON'
{"event":"deploy.succeeded","service":"web","version":"1.4.2"}
JSON

kafka-console-consumer --bootstrap-server localhost:9092 --topic deploys >> /tmp/deploys.ndjson &

monitaur watch file \
  --path /tmp/deploys.ndjson \
  --jq '.event == "deploy.succeeded"' \
  --extract version=.version \
  --prove sample.json \
  --count 1 --timeout 30m
```

```json
{"event":"open","ts":"2026-12-12T05:48:51.547Z","condition":"default"}
{"event":"match","ts":"2026-12-12T05:48:53.050Z","seq":1,"condition":"default","source":"file","target":"/tmp/deploys.ndjson","matched":{"default":"true"},"extracted":{"version":"1.4.2"},"payload":{"event":"deploy.succeeded","service":"web","version":"1.4.2"}}
{"event":"done","ts":"2026-12-12T05:48:53.050Z","exit_code":0,"reason":"matched"}
```

**Executed by tests** with a stand-in consumer appending real lines to a real
file through that real redirect. Only lines appended after the watch starts are
read, so the backlog on the topic is not replayed; `--count 1` makes this
`watch` stop on the first match, and dropping it streams every deploy event
instead. One line per message is the contract here — pass
`--property print.key=true` and the key becomes part of the line the matcher
sees, which usually means you want `--regex` rather than `--jq`.

## Wait for a Temporal workflow

**Needs credentials:** whatever `temporal` already has in its own config or
environment. Nothing goes on the command line.

A long workflow is the canonical thing to wait for, and `temporal workflow
describe -o json` is the question. The `exec` source re-runs it on an interval
and `--jq` reads the status out; the terminal statuses are the ones that end
the wait, and `--extract` says which one arrived.

<!-- test: temporal-workflow -->
```sh
cat > sample.json <<'JSON'
{"workflowExecutionInfo":{"status":"WORKFLOW_EXECUTION_STATUS_COMPLETED"}}
JSON

monitaur wait exec \
  --cmd 'temporal workflow describe --workflow-id order-4821 -o json' \
  --jq '.workflowExecutionInfo.status | test("COMPLETED|FAILED|CANCELED|TERMINATED|TIMED_OUT")' \
  --extract status='.workflowExecutionInfo.status' \
  --prove sample.json \
  --interval 10s --timeout 30m
```

```json
{"event":"match","ts":"2026-12-12T05:52:06.041Z","seq":1,"condition":"default","source":"exec","target":"temporal workflow describe --workflow-id order-4821 -o json","matched":{"default":"true"},"extracted":{"status":"WORKFLOW_EXECUTION_STATUS_COMPLETED"},"payload":{"workflowExecutionInfo":{"execution":{"workflowId":"order-4821"},"status":"WORKFLOW_EXECUTION_STATUS_COMPLETED","type":{"name":"OrderWorkflow"}}}}
```

**Executed by tests** against a stand-in `temporal` script, exactly as the
`gh` recipes are. Asking for every terminal status rather than `COMPLETED`
alone is deliberate: a workflow that failed has also finished, and a wait that
only accepts success sits silent through the whole `--timeout` on a failure,
which is the expensive mistake. Read `extracted.status` to find out which
ending you got. To exit non-zero on a failure, invert it with a second
condition in a config file and branch on the event's `condition`.

## Wait on Snowflake

**Needs credentials:** yes — a PAT or key-pair reference for the MCP server,
or `snowsql`'s own stored connection.

Snowflake is a database you mostly ask questions of, which makes it a natural
fit for the `mcp` source: a Snowflake MCP server exposes a query tool, and one
tool call per interval is one observation. "Has the nightly load finished" is
then a `--jq` on a row:

<!-- test: snowflake-mcp -->
```sh
cat > sample.json <<'JSON'
{"rows":[{"NAME":"LOAD_ORDERS","STATE":"SUCCEEDED"}]}
JSON

monitaur wait mcp \
  --server-cmd 'uvx snowflake-mcp-server' \
  --env SNOWFLAKE_PAT=env:SNOWFLAKE_PAT \
  --tool execute_query \
  --args '{"statement":"SELECT name, state, completed_time FROM task_history ORDER BY completed_time DESC LIMIT 1"}' \
  --jq '.rows[0].STATE == "SUCCEEDED"' \
  --extract completed='.rows[0].COMPLETED_TIME' \
  --prove sample.json \
  --interval 30s --timeout 1h
```

```json
{"event":"match","ts":"2026-12-12T05:55:40.813Z","seq":1,"condition":"default","source":"mcp","target":"execute_query@snowflake-mcp-server","matched":{"default":"true"},"extracted":{"completed":"2026-12-12T04:10:00Z"},"untrusted":true,"payload":{"rows":[{"NAME":"LOAD_ORDERS","STATE":"SUCCEEDED","COMPLETED_TIME":"2026-12-12T04:10:00Z"}]}}
```

**Executed by tests** against a local fake MCP server, the recipe run verbatim.
Column names come back upper-cased, which is Snowflake's own folding and the
most common reason a `--jq` written from memory does not match — prove it
first.

Without an MCP server, `snowsql` and the `exec` source do the same job, and the
array of rows it prints makes every row an item:

<!-- test: snowflake-snowsql syntax -->
```sh
monitaur watch exec \
  --cmd 'snowsql -c prod -o friendly=false -o output_format=json -q "SELECT id, created_at, state FROM load_runs ORDER BY created_at DESC LIMIT 50"' \
  --items '.[]' --key .ID --cursor .CREATED_AT --emit new \
  --jq '.STATE == "FAILED"' \
  --run-id snowflake-load-failures --resumable \
  --interval 5m
```

**Syntax-checked by tests** (it needs a real Snowflake account). This is the
same stateful shape as the `pg --query` recipe above, for the same reason: a
`LIMIT 50` re-read every five minutes is a window, and `--emit new` turns a
window into a stream of events.

## Wait for an ntfy notification

**Needs credentials:** no, for a public topic. A protected topic takes
`--token env:NTFY_TOKEN`.

[ntfy.sh](https://ntfy.sh) hands you a push endpoint with an SSE view, which
makes "wake me when a human says so" a one-liner: anything published to the
topic ends the wait.

<!-- test: ntfy syntax -->
```sh
monitaur wait sse --url https://ntfy.sh/mytopic/sse --timeout 1h
```

```json
{"event":"match","ts":"2026-12-11T04:44:11.201Z","seq":1,"condition":"default","source":"sse","target":"https://ntfy.sh/mytopic/sse","matched":{"default":"true"},"untrusted":true,"payload":{"id":"Xb2kQ1vZ","time":1797000251,"event":"message","topic":"mytopic","message":"approved, go ahead"}}
```

**Syntax-checked by tests** (it talks to the public internet). ntfy sends
`event: keepalive` frames on an idle topic, which also arrive as observations —
so filter if you only want real messages:

<!-- test: ntfy-filter syntax -->
```sh
monitaur wait sse --url https://ntfy.sh/mytopic/sse --jq '.event == "message"' --extract text=.message --timeout 1h
```

**Syntax-checked by tests.**

## Wait inside a CI job

**Needs credentials:** depends on the endpoint. In a GitHub Actions step, pass
them through `env:` and reference them by name — never inline them into the
`run:` script, which is echoed into the build log.

{% raw %}
```yaml
- name: Install monitaur
  run: go install github.com/peter-trerotola/monitaur/cmd/monitaur@latest

- name: Wait for the deploy to go live
  env:
    DEPLOY_TOKEN: ${{ secrets.DEPLOY_TOKEN }}
  run: |
    monitaur wait http \
      --url https://staging.example.com/version \
      --token env:DEPLOY_TOKEN \
      --status 200 \
      --jq '.commit == $ENV.GITHUB_SHA' \
      --interval 10s --timeout 15m
```
{% endraw %}

The step's exit code is monitaur's: 0 green, 124 the deploy never arrived, 2
the invocation was wrong. No `timeout`-wrapping, no polling loop, no `sleep`.

The `wait` line on its own, for pasting into any other CI system:

<!-- test: ci-wait syntax -->
```sh
monitaur wait http --url https://staging.example.com/version --token env:DEPLOY_TOKEN --status 200 --jq '.commit == $ENV.GITHUB_SHA' --interval 10s --timeout 15m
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
monitaur wait exec --cmd 'gh pr checks 1234 --json state' --jq 'all(.[]; .state == "SUCCESS")' --run-id pr-1234 --timeout 30m
```

2. Register it, so the `Stop` hook will not let the turn end before the result
   is collected:

<!-- test: cc-register syntax -->
```sh
monitaur hook register --run-id pr-1234 --note "pr 1234 checks" --deadline 30m
```

3. Keep working. The wait is a separate process.

4. Collect the result when the background task exits. The exit code is the
   answer; the matching event is one NDJSON line on its stdout.

5. Acknowledge it, which releases the `Stop` hook:

<!-- test: cc-ack syntax -->
```sh
monitaur hook ack --run-id pr-1234
```

<!-- test: cc-list syntax -->
```sh
monitaur hook list
```

**All syntax-checked by tests.** Install the hooks that make this automatic —
one that refuses hand-rolled polling loops, one that blocks a premature turn
end — as a Claude Code plugin:

```sh
/plugin install monitaur
```

The plugin is `contrib/claude-code/`; its
[README](../contrib/claude-code/README.md) has the manual
`~/.claude/settings.json` wiring, the session-isolation story
(`MONITAUR_HOOK_SESSION`), and the exact list of Bash commands the guard
refuses. Both hooks fail open: anything that goes wrong inside them exits 0 and
prints nothing.

## Register monitaur as an MCP server

**Needs credentials:** no.

`monitaur serve` speaks the Model Context Protocol over stdin and stdout — no
network listener — so an agent can start a wait as a tool call instead of
spawning a process per wait. Register it once:

```sh
claude mcp add monitaur -- monitaur serve --transport stdio
```

The command it registers, which you can run by hand to check the binary is
reachable:

<!-- test: mcp-serve syntax -->
```sh
monitaur serve --transport stdio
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
monitaur check -c ci.yaml
```

```console
ci.yaml: ok, 3 condition(s)
```

**Executed by tests.** Then run it. With `mode: any` the first condition to
match ends the run, and the event's `condition` field says which one did:

<!-- test: config-run syntax -->
```sh
monitaur wait -c ci.yaml
```

```json
{"event":"open","ts":"2026-12-11T04:55:02.001Z","condition":"build-log-broke,checks-failed,checks-green"}
{"event":"match","ts":"2026-12-11T04:55:46.310Z","seq":1,"condition":"checks-green","source":"exec","target":"gh pr checks 1234 --json state","matched":{"checks-green":"true"},"payload":[{"state":"SUCCESS"}]}
{"event":"done","ts":"2026-12-11T04:55:46.310Z","exit_code":0,"reason":"matched"}
```

**Syntax-checked by tests** (it needs `gh` and a real pull request). `check`
reports every problem in one pass, each with the path of the field at fault:

```console
$ monitaur check -c broken.yaml
2 problems in config:
  conditions.checks-green.interval: invalid duration "15 seconds": want a value like "30s", "5m" or "1h30m"
  conditions.deploy.url: url is not a field of source "exec"; exec accepts cmd, extract, interval, jq, jsonpath, negate, regex, timeout
$ echo $?
2
```

The flag form and the file form go through the same validator, so anything
`check` accepts, `wait -c` can run.
