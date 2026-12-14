# Lobste.rs submission

## URL

`https://github.com/peter-trerotola/montitaur`

## Title

```
Montitaur: a wait primitive with an exit-code and NDJSON contract
```

Alternate: `Montitaur: block until a condition holds, then exit with a code that says why`

## Tags

Suggested: `go`, `devops`, `ai`

Pick at most three. `go` and `devops` are the safe pair; add `ai` only because
the agent-loop integration is the motivating use case and Lobsters readers
would rather see it declared than discover it in paragraph two. If `ai` draws
flags, `release` is the neutral third.

## Comment (post as "authored by me" — tick the author box)

Lobsters wants the design, so: this is a CLI that blocks until a condition over
some stream is satisfied, then exits with a code that distinguishes *why* and
prints one NDJSON line describing *what*. It exists because a calling process —
in my case an AI agent, but a Makefile has the same problem — has no good way
to wait for an external event, so it polls, and in an agent's case every
iteration of the poll is a tool call whose output occupies context permanently.

The interesting part isn't the sources, it's the contract, which was frozen
before the implementations landed.

**Exit codes** carry the outcome, so a caller branches on `$?` without parsing
anything:

```
  0  matched, or clean shutdown
  1  runtime error
  2  usage or configuration error
  3  a source gave up (unrecoverable)
 75  timed out in --resumable mode; run state was kept
124  timed out
```

75 is the one that earns its keep: it means "this isn't over, resume me" as
distinct from 124's "this is over".

**Events** are NDJSON, six types (`open`, `match`, `done`, `error`, `log`,
`keepalive`), with `log` and `error` on stderr so stdout stays a clean stream.
Golden-file tested, and additive-only by policy, so the shape is a parse target
rather than something to scrape:

```json
{"event":"match","ts":"2026-12-11T03:50:40.731497Z","seq":1,"condition":"default",
 "source":"http","target":"http://127.0.0.1:9477/health","matched":{"default":"true"},
 "extracted":{"status":"200"},"payload":{"status":"ok"}}
```

**At-least-once delivery.** `--run-id` plus `--resumable` persists
unacknowledged events on timeout. Resuming the same run id re-emits them with
`"replay":true` and a monotonic `seq`; `--ack N` advances the cursor so they
stop coming. The consumer dedupes by sequence number instead of assuming the
process never dies — the usual choice, chosen deliberately toward duplicates
over loss.

**Credentials are references, not values.** `--token env:GITHUB_TOKEN`, or
`file:`, `cmd:`, `keychain:`, `stdin:`. Nothing secret lands in argv, so it
isn't in `ps` output or the agent's own transcript of the command it ran.
Resolved values are registered with a redactor that every emitted line passes
through — events, stderr, and the on-disk state file — so a token reflected in
a response body comes out as `"Bearer [redacted:GITHUB_TOKEN]"`. The config
linter refuses a credential pasted in literally (vendor prefixes, long hex
digests, high-entropy token shapes) and names the scheme to move it to; a
world-readable credential file gets a warning rather than a refusal.

Eight compiled-in sources: `file` (fsnotify over a path, directory or
doublestar glob), `exec` (command on an interval), `http` (poll), `sse`
(held-open stream), `ws` (held-open websocket with liveness pings), `grpc`
(server stream followed, or a unary method polled, with the method described at
run time from reflection or a descriptor file), `mcp` (call a tool on any Model Context Protocol
server — Slack, Linear, Jira, Sentry, your own — started locally, reached over
HTTP, or taken from a config your agent already has) and `github` (checks, reviews, comments, workflow runs or
releases, over `gh` or the REST API). Matchers are `regex`, `jq`
(gojq), `jsonpath`, `css` (goquery) and `glob`, plus `status` for HTTP; each
source accepts only the matchers its observations can answer, one body matcher
per condition, which the validator enforces, and several conditions compose
with `--any`/`--all`. `montitaur sources` emits the whole surface as JSON
generated from the flag definitions, so there's one source of truth for it.

Honest about the obvious objection: half the sources still poll. `http`,
`exec`, `mcp`, `github` and `grpc` in `--mode poll` don't abolish polling; they
relocate the loop from the caller's context window into one process with a
bounded interval. `file`, `sse`, `ws` and `grpc` in `--mode stream` are genuinely
event-driven.

Closest prior art is [wait4x](https://github.com/wait4x/wait4x) (~1.4k stars as
of Dec 2026), which does readiness checks against a fixed catalogue of services
and does them well; this aims one step past readiness at arbitrary conditions
plus a delivery contract. `watchexec` is the file-watching ancestor but exists
to run something on change rather than to exit and report. `ntfy` composes
rather than competes — `montitaur wait sse --url https://ntfy.sh/<topic>/sse`
makes any ntfy topic a source.

Go 1.25, CGO off, single static binary, tests on Linux/macOS/Windows. MIT.
I'd particularly like holes poked in the exit-code table and the replay
semantics while they're still cheap to change.

---

## Posting notes (not part of the post)

- Lobsters rate-limits new submitters; check invite/karma standing before
  submitting, and never submit the same project twice.
- Post after HN, not the same day (see launch-sequence.md).
- Lead with the contract, not the token math — that framing plays on HN and
  r/ClaudeAI but reads as marketing here.
