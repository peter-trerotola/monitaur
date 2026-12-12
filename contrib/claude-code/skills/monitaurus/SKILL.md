---
name: monitaurus
description: Wait for an external event — a CI run finishing, a PR review, a deploy going green, a log line, a Slack or Linear update via its MCP server, an HTTP endpoint changing — without polling in a loop. Use whenever you would otherwise sleep-and-check, poll an API repeatedly, or schedule a blind wakeup.
---

# Waiting for events with monitaurus

Never write `while … sleep … done` polling loops — every check burns a tool
call and tokens, and this plugin's PreToolUse hook will refuse the command
anyway. Run `monitaurus wait` as a **background Bash** command instead: it
blocks as a subprocess costing zero tokens, and the harness wakes you when
it exits.

> ## ⛔ NEVER start a wait with an unproven filter
>
> **A wrong filter does not error. It waits forever**, then reports a timeout
> that looks exactly like the event never happening. You will have burned the
> whole `--timeout` learning nothing.
>
> Prove it first, with `monitaurus match` against a real sample — or let the
> binary enforce it: **`--prove sample.json` refuses to start** a wait whose
> matchers do not match the sample (exit 2, naming the filter). Save one
> sample, pass `--prove`, and the wait *physically cannot* arm with a filter
> that never matched real data.
>
> **No exceptions** for any non-trivial filter. The only filter that needs no
> proof is a fixed string you can already see in a sample in front of you.

## The pattern

0. **Prove the filter — always.** Get one sample (run the probe once, curl the
   endpoint once, take a line from the log), then either:

   ```
   monitaurus match --jq '.state == "done"' --input sample.json   # exit 0 = proven
   ```

   or pass `--prove sample.json` to the wait itself and let it refuse. When the
   matching case has not happened yet (waiting for `state=="done"` while it is
   `"running"`), hand-write the expected payload and prove against that — then
   prove the *current* payload does **not** match, which catches inverted logic.

1. Optionally record the wait so the Stop hook keeps the turn alive:

   ```
   monitaurus hook register --run-id deploy-done --note "waiting for deploy" --deadline 30m
   ```

2. Start the wait with `run_in_background: true` on the Bash tool:

   ```
   monitaurus wait http --url https://api.example.com/status --jq '.state == "done"' --prove sample.json --interval 15s --timeout 30m
   ```

3. When it exits, branch on the exit code, then parse the **last stdout
   line** (NDJSON; the `match` event carries `extracted` fields):

   | Exit | Meaning | Do |
   | --- | --- | --- |
   | 0 | matched | read the final `match` line, continue the task |
   | 3 | source fatal (bad auth, missing repo/path) | fix the command, don't retry blindly |
   | 75 | resumable timeout | rerun with the same `--run-id` to continue |
   | 124 | timeout, no match | report that the event never happened |
   | 2 | your flags/config were wrong, or `--prove` refused | read stderr, fix the filter |

4. Acknowledge so the Stop hook releases the turn:

   ```
   monitaurus hook ack --run-id deploy-done
   ```

## Wait on any MCP server — start here

The `mcp` source is the widest one and usually the right answer: it calls a
tool on any MCP server every `--interval` and treats the result as an
observation. If a service has an MCP server — Slack, Linear, Jira, Sentry,
Grafana, GitHub, Postgres — you can wait on it with no new source and no
webhook. Name the server one of three ways:

```
--config-ref ~/.claude.json#linear           # reuse a server you already have (shortest)
--server-cmd 'npx -y linear-mcp-server'      # start it locally, speak stdio
--url https://mcp.example.com/mcp            # a streamable-http endpoint
```

`--config-ref <file>#<server>` reads the entry out of `~/.claude.json`, a
project's `.mcp.json` or `~/.cursor/mcp.json`, so the command and its
environment are not described twice. One exception, stated plainly rather than
failed later: a **claude.ai remote connector** cannot be waited on, because it
authenticates with an interactive OAuth flow. Use a local server or a
token-authenticated endpoint for that service instead.

The payload is the tool's `structuredContent`, or its text when that is JSON —
so write `--jq` against the tool's documented output. A tool that reports
failure is a match, not an error; the matcher decides. A missing tool, bad
`--args` or a twice-refused credential ends the run (exit 3) and the message
says which.

**Prove the filter first** (⛔ above): run the tool once by hand, save the
result, `monitaurus match --jq '…' < result.json`, or pass `--prove`.

## New items only, statefully

A polled source re-reads the same snapshot every tick, so a chat tool returns
the same last-50 messages forever. **Do not write a dedupe wrapper
script — these flags replace it:**

```
monitaurus wait mcp --config-ref ~/.claude.json#slack \
  --tool get_channel_history --args '{"channel_id":"C0123ABCD"}' \
  --items '.messages[]' --key .ts --cursor .ts --emit new \
  --run-id chat-C0123ABCD --resumable --timeout 4h
```

| Flag | Says |
| --- | --- |
| `--items JQ` | what one item is (`.messages[]`); absent = the whole payload is one item |
| `--key JQ` | which field identifies an item (`.id`, `.ts`) |
| `--cursor JQ` | which field orders them (`.createdAt`); bounds the state kept |
| `--emit new` | baseline on the first poll, then report only unseen items |

The first poll reports **nothing** — it baselines, so you never replay a
backlog — and says so with a `log` line carrying `baseline_items`. Each match
then carries `item_key` and `cursor`. `--emit all` is the default, so nothing
changes unless you ask.

**Two ways to consume it, both first-class:**

- **`watch … --emit new`** — for a *streaming consumer*. The process stays open
  and each new item arrives as a line as it happens. With `--run-id`, a
  reconnect keeps the cursor instead of replaying.
- **`wait … --emit new` + re-arm** — for *you*, the agent harness. It exits 0 on
  the first genuinely-new item, which wakes you; re-arm it with the **same
  `--run-id`** and it continues from exactly where it stopped. **Guarantee: one
  wake reports every item that is currently new** — if three arrived while you
  were away you get all three, in cursor order, then exit 0. Nothing is lost
  between an exit and the next re-arm.

**Three ways to key a stream** — this is the definition of "the same thing":

| `--key` | Behaviour | Use when |
| --- | --- | --- |
| `.id` / `.ts` (unique) | every real item reported once | the usual case |
| `.text` (content) | identical content reported once — repeats squashed, `dups_collapsed` says how many | the source repeats itself and you want the event, not the noise |
| omitted | the item's whole content is its identity | no obvious id field |

⛔ An unproven filter is *extra* silent here: the cursor advances past items
your matcher declined, so a wrong `--jq` discards messages quietly. Prove it.

## Wake me when it has happened N times

`--fingerprint` counts recurrences and annotates every reported item with
`fingerprint`, `seen_count` (1 = first occurrence) and `first_seen`. The fields
go *into* the item, so the matcher you already use selects on them:

```
--fingerprint .text --jq '.seen_count == 1'   # once ever: tell me the first time only
--fingerprint .text --jq '.seen_count >= 5'   # escalation: tell me once it has happened 5×
```

Counting never suppresses anything — occurrences your matcher rejects are still
counted, which is why `>= 5` arrives on the fifth. It is bounded
(`--fingerprint-cap`, 10k default); an evicted fingerprint restarts at 1, so a
count is a lower bound. Persisted with `--run-id`.

## One-liners per source

```
monitaurus wait mcp --config-ref ~/.claude.json#slack --tool get_channel_history --args '{"channel_id":"C0123ABCD"}' --items '.messages[]' --key .ts --cursor .ts --emit new --timeout 1h
monitaurus wait mcp --server-cmd 'npx -y linear-mcp-server' --env LINEAR_API_KEY=env:LINEAR_API_KEY --tool list_issues --args '{"query":"ENG-4821"}' --jq 'any(.issues[]?; .state.name == "Done")' --timeout 2h
monitaurus wait github --repo acme/api --event checks --pr 42 --timeout 20m
monitaurus wait exec --cmd 'gh pr checks 42 --json state' --jq 'all(.[]; .state=="SUCCESS")' --interval 30s
monitaurus wait file --path server.log --regex 'ERROR|panic' --timeout 10m
monitaurus wait http --url https://api.example.com/status --jq '.state == "done"' --interval 15s
monitaurus wait sse --url https://ntfy.sh/mytopic/sse --regex deployed --timeout 1h
monitaurus wait ws --url wss://events.example.com/feed --send '{"op":"subscribe"}' --jq '.type=="alert"'
monitaurus watch file --path app.log --regex ERROR
```

`watch` streams every match until stopped; `wait` exits on the first (or
`--count N`).

> The `slack` source was removed in v2. `monitaurus wait slack` now exits 2 and
> points at the `mcp` source above.

## Test your filter first

`match` takes the same matcher flags as `wait` and answers immediately, so a
proved filter pastes into the wait unchanged:

```
monitaurus match --jq '.state == "done"' --extract version=.version
monitaurus match --regex 'ERROR|panic' --input /tmp/app.log
monitaurus match --status 2xx --meta status=503
monitaurus match --glob '**/*.log' --target /var/log/app/app.log
monitaurus match -c checks.yaml --name checks-green
```

The sample body comes from stdin or `--input FILE`, so piping works:
`gh pr checks 42 --json state | monitaurus match --jq 'all(.[]; .state=="SUCCESS")'`.

One verdict line goes to stdout — `{"matched":true,"extracted":{…}}` — and the
exit code is the answer: **0 matched, 1 did not match, 2 the pattern would not
compile** (the message says which one and why).

## Rules

- **Never put a literal token in a command** — your own transcript leaks it.
  Use credential references: `--token env:GITHUB_TOKEN`,
  `--token 'cmd:gh auth token'`, `--token file:~/.secrets/api-token`. The same
  rule covers `--env NAME=env:NAME` for an MCP server: a literal is refused.
- Prefer **server-side filtering** when the tool supports it — a tool taking
  `since` or `oldest` should be given one, with `--emit new` guarding the
  overlap. Fewer items on the wire beats filtering them locally.
- Multiple conditions: write a YAML/JSON config and run
  `monitaurus wait -c checks.yaml --any` (first to fire wins) or `--all`.
  Validate with `monitaurus check -c checks.yaml` first.
- `monitaurus sources` lists every source and its flags as JSON.
- Deep recipes live in the repo's `docs/cookbook.md`; an MCP surface
  (`monitaurus serve`) exists for harnesses that prefer tools over Bash.
