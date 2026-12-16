---
layout: default
title: Wire format
---

# The monitaur wire format

Everything monitaur reports is NDJSON: one JSON object per line, one line per
event. Event-stream kinds (`open`, `match`, `keepalive`, `done`) go to stdout.
Diagnostic kinds (`log`, `error`) go to stderr. That split is the whole reason
stdout can be piped into a parser while a human still watches the noise.

## The additive-only promise

Only `event` and `ts` are ever present on every line. Every other field is
omitted when empty.

A future release may **add** a field or an `event` kind. It will never remove a
field, rename one, change the type of one, or make a previously optional field
mandatory. Consumers must therefore:

- ignore fields they do not recognise, and
- tolerate an unrecognised `event` value rather than failing on it.

Writing `jq -r 'select(.event == "match") | .payload'` is safe forever. Writing
a strict schema validator that rejects unknown keys is not.

### What the promise does not cover

The promise is about the **shape** of an event, not about the set of sources
that can produce one. A release may remove a source, and that is a breaking
change announced as one, with a major version behind it — the `source` field
is still a string, still present on every `match`, and a consumer that reads it
as a string keeps working. It is only a consumer that *enumerates* the legal
values of `source` that can break, which is why `monitaur sources` is the
authority on that set rather than this document.

**v2.0.0 removed the `slack` source.** Anything with an MCP server is waited
on through the `mcp` source now — one uniform surface, no per-service
integration. (Slack itself has no workable headless MCP path today: its common
server is a claude.ai remote connector behind interactive OAuth.) A `match`
produced by that path carries `"source":"mcp"` and a `target` of
`tool@server`. `monitaur wait slack` still exists as a signpost: it exits 2
and names the replacement. See
[the cookbook](cookbook.md#wait-on-any-mcp-server) for the migration.

## Field reference

| Field | Type | On which kinds | Meaning |
| --- | --- | --- | --- |
| `event` | string | all | The discriminator: `open`, `match`, `keepalive`, `done`, `log`, `error`. Always present. |
| `ts` | string | all | When the event was produced, RFC 3339 with nanoseconds, always UTC. Always present. |
| `seq` | number | `match` | Monotonic sequence number, from 1. The only kind that carries one; it is what `--ack N` acknowledges. |
| `replay` | bool | `match` | `true` when this event was produced by an earlier run and is being re-emitted from persisted state. Absent means `false`. |
| `condition` | string | `open`, `match`, `error` | On `match`, the condition's name (`--name`, or `default`). On `open`, every declared condition name joined by commas. |
| `source` | string | `match` | The source kind that observed it, as listed by `monitaur sources`. |
| `target` | string | `match` | The specific thing observed: the file path, the command line, the URL, the channel. |
| `matched` | object | `match` | Which conditions this observation satisfied, as condition name → `"true"`. A single-condition run reports `{"default":"true"}`. |
| `extracted` | object | `match`, `error` | Named values pulled out of the observation by `--extract`, plus the engine-owned keys below. All values are strings. |
| `item_key` | string | `match` | The identity of the item this event reports, when the condition splits a polled payload into items (`--items`/`--key`). It is what "already delivered" is decided on. |
| `cursor` | string | `match`, `log` | The orderable high-water mark `--cursor` extracted from this item. On the baseline `log` line, the mark the first poll established. |
| `untrusted` | bool | `match` | `true` when this event's content was authored by somebody other than the operator — a chat message, a webhook body, a `NOTIFY` payload, an HTTP response. Absent means monitaur **cannot classify** the source, not that the content is trusted: see [the classification table](security.md#who-can-write-each-sources-payload). |
| `payload` | any | `match` | The observed body: the parsed JSON when the body was JSON, a JSON string otherwise. Omitted for a body-less observation, and replaced by a truncation marker past the payload ceiling. |
| `message` | string | `log`, `error` | Human-readable diagnostic text. |
| `exit_code` | number | `done` | The process exit status. Always emitted on `done`, including the value `0`. |
| `reason` | string | `done` | Why the run finished: `matched`, `timeout`, `timeout (state kept, resumable)`, `canceled`, or an error string. |

### Engine-owned `extracted` keys

These names are reserved. A matcher that extracts a value under one of them is
overwritten, and their meaning is part of the contract.

| Key | On | Meaning |
| --- | --- | --- |
| `batch_size` | `match` | How many match events this debounced batch contains. |
| `batch_index` | `match` | This event's zero-based position inside its batch. |
| `batch_id` | `match` | Batch identifier, counting from 1 within a run. |
| `attempt` | `error` | Consecutive-failure count for a retrying source, from 1. |
| `retry_in` | `error` | Backoff delay before the next start, as a Go duration string. |
| `retry_in_ms` | `error` | The same delay in whole milliseconds. |
| `status` | `match` | Set by `--status`: the HTTP status (or process exit code) the matcher saw. |
| `target` | `match` | Set by `--glob`: the observation target the glob matched. |
| `baseline_items` | `log` | How many items a first poll skipped, on the baseline line `--emit new` writes. |
| `dups_collapsed` | `match` | How many same-key siblings within one poll this match stood in for. Set only when there was at least one. |
| `fingerprint` | `match` | What recurred, when `--fingerprint` is on. Also written into the item's own payload. |
| `seen_count` | `match` | How many times this fingerprint has been reported, counting this one. `1` is a first occurrence. |
| `first_seen` | `match` | The cursor value of this fingerprint's first occurrence. |
| `absence` | `match` | `"true"` on the event an `--absent` window produced. Branch on this rather than on a missing payload. |
| `window` | `match` | The window the event is about, as a Go duration string. Carried by both `--absent` and `--min-count`. |
| `last_match` | `match` | On an absence event: when the condition last matched, RFC 3339 with nanoseconds — or the literal string `"null"` when it never matched at all. |
| `count` | `match` | How many matches fell inside the `--min-count` window that fired. Set only on the event that completed the threshold. |

### How much payload travels: `--payload`

`--payload` decides how much of an observation a `match` event carries. It is a
security control rather than a formatting option — see
[the payload threat model](security.md#untrusted-payloads-the-injection-conduit).

| Mode | `payload` | `extracted` | Use it when |
| --- | --- | --- | --- |
| `full` (default) | the whole body | your `--extract` fields plus engine keys | you need the content, and you trust the reader to treat it as data |
| `extracted` | **omitted** | your `--extract` fields plus engine keys | recommended for a content-bearing source: name the fields in advance and the prose never travels |
| `none` | **omitted** | engine keys only | the fact of the match is the whole answer |

The narrowing applies everywhere the body could otherwise appear, the
`--resumable` state file included: a run that checkpointed an event under
`--payload extracted` has no body on disk to replay later.

An `--absent` event carries no payload in any mode: the silence is
monitaur's own observation, not somebody's content.

### The `mcp` source's payload

A `match` from the `mcp` source is one `tools/call` result. Its `payload` is
the tool's `structuredContent` when the server sent any, and otherwise the
tool's text content — passed through byte for byte when that text is itself
JSON, which is what most servers return. A tool that reports failure (MCP's
`isError`) produces an ordinary `match`, not an `error`: it is an observation,
and the matcher decides what it means, exactly as a non-zero exit is for the
`exec` source.

`target` is `tool@server`, where the server is the name it reported at
`initialize`.

`--extract name=expr` adds your own keys alongside these. The expression is
written in the host matcher's language: a jq expression with `--jq`, a capture
group's name or index with `--regex`, a CSS selector (optionally `@attr`) with
`--css`, a JSONPath expression with `--jsonpath`. The `--glob` and `--status`
matchers have no expression language and reject extractors at compile time — if
those are the only matchers on the condition, a match-everything regex carries
the extractors instead, so `--extract` works on its own.

### Payload truncation

A payload is capped at 64 KiB by default, or at `--max-payload` bytes. An
oversized payload is replaced — so the line stays valid JSON — by a marker:

```json
{"truncated":true,"bytes":194000,"preview":"{\"items\":[{\"id\":1,..."}
```

`bytes` is the original size; `preview` is a UTF-8-safe prefix of at most half
the ceiling.

## Exit codes

The exit code is the contract. A shell script or an agent branches on it
without parsing anything.

| Code | Name | Meaning |
| --- | --- | --- |
| 0 | matched | The wait was satisfied, or `watch` was stopped by SIGINT/SIGTERM and flushed cleanly. |
| 1 | runtime error | Something failed that was neither your configuration nor a source giving up — in practice, a stream monitaur could not write to. |
| 2 | usage | The invocation or the configuration was invalid. **Nothing was observed.** A bad flag, an unparseable config, a matcher that will not compile, a credential that will not resolve, and a source this build does not have all land here. |
| 3 | source fatal | A source reported an unrecoverable failure: credentials the server refused twice, a target whose parent directory does not exist, a command that cannot be started. Retrying is futile. |
| 75 | resumable timeout | The run timed out with `--resumable` set. Run state was kept on disk; resume with the same `--run-id`. Mirrors `EX_TEMPFAIL` from `sysexits.h`. |
| 124 | timeout | The run timed out and no state was kept. Matches `timeout(1)`. |

A retryable failure is *not* an exit code. A refused connection produces an
`error` line on stderr, a backoff, and another attempt; the run still ends in 0
or 124 depending on whether the target eventually answered:

```console
$ monitaur wait http --url http://127.0.0.1:1/x --status 200 --timeout 2s
{"event":"open","ts":"2026-12-11T03:50:02.912125Z","condition":"default"}
{"event":"done","ts":"2026-12-11T03:50:04.914427Z","exit_code":124,"reason":"timeout"}
$ echo $?
124
```

with, on stderr:

```json
{"event":"error","ts":"2026-12-11T03:50:02.912881Z","condition":"default","extracted":{"attempt":"1","retry_in":"106.253411ms","retry_in_ms":"106"},"message":"condition \"default\" failed (attempt 1), retrying in 106.253411ms: httpsrc: GET http://127.0.0.1:1/x: Get \"http://127.0.0.1:1/x\": dial tcp 127.0.0.1:1: connect: connection refused"}
```

## `seq`, `--ack` and replay

Delivery is at-least-once with an acknowledgement cursor. The guarantee is that
a crash costs you a duplicate, never a lost event.

A run keeps state on disk when it is given `--run-id`, `--resumable` or
`--ack`. State lives in `$XDG_STATE_HOME/monitaur/<run-id>.json`, falling
back to `~/.local/state/monitaur/`. For every match the store assigns the
next `seq`, appends the event to the unacknowledged list and fsyncs **before**
the line is written to stdout. On the next run with the same `--run-id`,
anything still unacknowledged is re-emitted with `"replay":true`, and you
collapse the duplicate by passing back the highest `seq` you actually
processed.

### A worked example

A resumable run that finds nothing keeps its state and exits 75:

```console
$ monitaur wait file --path /tmp/r.log --regex 'READY' --resumable --run-id demo-1 --timeout 2s
{"event":"open","ts":"2026-12-11T03:50:38.243275Z","condition":"default"}
{"event":"done","ts":"2026-12-11T03:50:40.245653Z","exit_code":75,"reason":"timeout (state kept, resumable)"}
$ echo $?
75
```

Resume it with the same id. This time the line appears, so `seq` 1 is assigned,
checkpointed and printed:

```console
$ monitaur wait file --path /tmp/r.log --regex 'READY' --resumable --run-id demo-1 --timeout 5s
{"event":"open","ts":"2026-12-11T03:50:40.270204Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:41.297905Z","seq":1,"condition":"default","source":"file","target":"/tmp/r.log","matched":{"default":"true"},"payload":"READY"}
{"event":"done","ts":"2026-12-11T03:50:41.314781Z","exit_code":0,"reason":"matched"}
```

The state file now holds `seq` 1 as unacknowledged:

```json
{"version":1,"run_id":"demo-1","last_seq":1,"acked":0,"unacked":[{"event":"match","ts":"2026-12-11T03:50:41.297905Z","seq":1,"condition":"default","source":"file","target":"/tmp/r.log","matched":{"default":"true"},"payload":"READY"}],"updated_at":"2026-12-11T03:50:41.29793Z"}
```

Pretend the consumer died before reading that line. The next run with the same
id replays it, before observing anything new:

```console
$ monitaur wait file --path /tmp/r.log --regex 'NEVER' --resumable --run-id demo-1 --timeout 2s
{"event":"open","ts":"2026-12-11T03:50:41.340634Z","condition":"default"}
{"event":"match","ts":"2026-12-11T03:50:41.297905Z","seq":1,"replay":true,"condition":"default","source":"file","target":"/tmp/r.log","matched":{"default":"true"},"payload":"READY"}
{"event":"done","ts":"2026-12-11T03:50:43.342629Z","exit_code":75,"reason":"timeout (state kept, resumable)"}
```

Note that `ts` on a replayed event is the *original* timestamp, not the time of
the replay. Now acknowledge it, and the replay stops for good:

```console
$ monitaur wait file --path /tmp/r.log --regex 'NEVER' --resumable --run-id demo-1 --ack 1 --timeout 2s
{"event":"open","ts":"2026-12-11T03:50:43.355861Z","condition":"default"}
{"event":"done","ts":"2026-12-11T03:50:45.372154Z","exit_code":75,"reason":"timeout (state kept, resumable)"}
```

Rules worth knowing:

- `--ack N` acknowledges *everything* up to and including `N`. Acking at or
  below the current cursor is a no-op, so retrying an ack is safe.
- A run that is **not** `--resumable` and ends in exit 0 deletes its state
  file. A `--resumable` run keeps it even after a match, which is why the
  example above still replays — acknowledge what you consumed.
- A non-resumable run that times out also deletes its state file, which is
  what makes 124 and 75 genuinely different codes.
- Sequence numbers are per run id. A run with no state store numbers its
  matches in memory from 1 and forgets them on exit.

## Across-run dedupe

When a run keeps state, every observation whose source gave it an identifier —
a message id, an ETag, a commit SHA — is remembered permanently in the state
file's `seen` list. A resumed run never re-delivers one. Observations without
an identifier are not deduped this way: a source that cannot name what it saw
has opted out.

## Debounce

`--debounce <duration>` turns on throttle-collect batching. The model is
watchexec's:

1. The first observation from a condition opens a window.
2. Everything that condition produces inside the window is collected, not
   evaluated.
3. When the window closes, the whole batch is matched and delivered as a unit.

A file written in two chunks therefore fires once rather than twice. Every
match event in a delivered batch carries `batch_size`, `batch_index` and
`batch_id` in `extracted`, so a consumer can reassemble the unit.

A batch is delivered whole: the run's satisfaction (`--count`, `--any`/`--all`)
is re-checked only after every event in the batch has been written, so
`--count` can be overshot by at most one batch. Debounce windows are measured
on the engine's clock; it never sleeps outside them.

## New-only delivery

A source that **polls** re-reads a snapshot every tick: a chat tool returns the
last fifty messages, `gh run list` returns the last runs. Four flags turn that
snapshot into a stream of items and report only the ones not seen before. They
apply to every polled source — `mcp`, `exec`, `http`, `grpc` — and are refused
on a discrete source, whose observation is already the event.

| Flag | Meaning | Default |
| --- | --- | --- |
| `--items JQ` | split one payload into items, e.g. `.messages[]` | the whole payload is one item |
| `--key JQ` | an item's identity, e.g. `.id` | a digest of the item's own content |
| `--cursor JQ` | an item's orderable position, e.g. `.createdAt` | none; identity alone decides |
| `--emit all\|new` | report everything, or only the unseen | `all` — exactly the behaviour of every earlier release |

`--emit all` is the default and nothing about it changed, so every existing
invocation behaves identically. With `--emit new`:

1. **The first successful poll establishes a baseline and emits nothing.** It
   records the highest cursor value and the keys *at* that value, and says so
   on stderr with a `log` line carrying `baseline_items`. Starting a watch
   therefore never replays history.
2. **Every later poll emits one `match` per new item**, in ascending cursor
   order, each carrying `item_key` and `cursor`. When `--items` is set the
   matchers run per item, and the item — not the page — is the `payload`.
3. **An item is new unless it is known.** Two rules decide, and the first wins:
   an item whose key is in the boundary set has been delivered already and is
   never delivered again, *whatever cursor it now carries* (a tool that
   restates an item with a drifting or even later timestamp is common, and "I
   already sent this" is the more trustworthy statement); otherwise anything at
   or above the high-water mark is new, and anything below it is history.
4. **Same-cursor ties are handled exactly.** Only the keys at the cursor
   boundary are remembered, so two messages sharing a timestamp are told apart
   without the state growing with the length of the stream. Items below the
   mark need no bookkeeping at all.
5. **Within one poll, items sharing a key collapse to one** — the newest —
   carrying `dups_collapsed`. With `--key .id` this never triggers; with a
   content key such as `--key .text` it is the point, and ten identical
   messages in one poll become one `match` saying so.

### What the state holds

The cursor lives in the `--run-id` state file beside the delivery cursor, so a
restart resumes rather than re-baselining:

```json
{"version":1,"run_id":"chat-C0123ABCD","last_seq":3,"acked":3,
 "cursors":{"default":{"baselined":true,"value":"1797003766.000400","keys":["1797003766.000400"]}},
 "updated_at":"2026-12-12T05:06:11.204Z"}
```

**Without `--run-id` the cursor is in memory for the life of the process.** A
watch that is never restarted is unaffected; a run that means to be resumed
needs `--run-id`, and `--resumable` if it may time out first — a non-resumable
run deletes its state on timeout, cursor included.

### The ordering guarantee

The cursor advances *behind* each item as its `match` line is written, never
ahead of one. Two consequences, both deliberate:

- `wait --emit new` emits **every** currently-new item — all of them, in cursor
  order — and only then exits 0. One wake-up reports the whole batch, never
  just the first of it.
- A `watch` killed halfway through a batch resumes at the first item it did not
  deliver. Combined with the checkpoint-before-print rule above, the guarantee
  is the same at-least-once: a crash costs a duplicate, never a lost item.

An item the matchers *decline* is accounted for too, so a narrow filter does
not hold the stream back, and a declined item is not offered again.

### Recurrence counting

`--fingerprint JQ` (or `--fingerprint auto`, which counts by the item's key)
turns on recurrence counting. Every reported item then carries `fingerprint`,
`seen_count` and `first_seen` in `extracted` — *and* as fields inside the item
payload, which is what lets a matcher select on them:

```sh
--jq '.seen_count == 1'   # once ever
--jq '.seen_count >= 5'   # wake me when it has happened five times
```

Counting **never** suppresses anything; it annotates. Occurrences a matcher
rejects are still counted, which is what makes a `>= 5` threshold arrive on the
fifth occurrence rather than never. The counter is bounded at
`--fingerprint-cap` distinct fingerprints (10,000 by default), evicting the
least recently seen; an evicted fingerprint that recurs restarts at
`seen_count` 1, so a count is a lower bound and never an overstatement.
Emission is unaffected either way. A baselined item is not a counted
occurrence: the first *reported* occurrence is 1.

A payload that already had a field called `fingerprint`, `seen_count` or
`first_seen` has it overwritten. That is the documented price of asking for the
annotation, which is why it is opt-in.

## Absence and rate windows

Two engine primitives answer a question about a stretch of time rather than
about one observation. They share `--window`, and are mutually exclusive: a run
passing both exits 2, because "nothing arrived" and "five things arrived" are
opposite readings of one window.

### `--absent --window D`

The condition fires when **nothing matched for a whole window**; any match
resets it. The resulting `match` event carries `absence`, `window` and
`last_match`, no `source`, `target` or `payload`, and a `matched` map whose
value is `"absent"` rather than `"true"`:

```json
{"event":"match","ts":"2026-12-12T09:14:02.11Z","seq":1,"condition":"heartbeat",
 "matched":{"heartbeat":"absent"},
 "extracted":{"absence":"true","window":"1m30s","last_match":"2026-12-12T09:12:30.004Z"}}
```

The rules:

- The silence **is** the awaited event, so `wait` exits **0** on it and the
  `done` event's reason is `absent`.
- `watch` re-arms the window and reports every silence.
- Observed matches are still reported while the run waits, and each one resets
  the window, but **only the window expiring ends a `wait`**.
- The event is sequenced, checkpointed and acknowledged exactly like an
  observed match, so `--ack` and a resumed run treat it no differently.
- With `--emit new` it is the absence of **new items**: a source restating the
  same page forever is silent by this measure, which is the reading that makes
  "nobody has said anything new in an hour" expressible.

### `--min-count N --window D`

The condition fires when **N matches land inside one sliding window**. Every
match is still reported; the one that completes the count additionally carries
`count` and `window`, and is the one that satisfies the run:

```json
{"event":"match","ts":"2026-12-12T09:14:02.11Z","seq":5,"condition":"alerts",
 "source":"file","target":"app.log","matched":{"alerts":"true"},
 "extracted":{"count":"5","window":"10m0s"},"payload":"ERROR disk full"}
```

The rules:

- The window slides: a match that has aged past `D` stops counting.
- The boundary is inclusive, so "5 in 10m" is true of five matches spanning
  exactly ten minutes.
- A fired window is **cleared**, so a `watch` reports one event per burst of N
  rather than one per match from the Nth onward.
- It counts **total** matches, not distinct fingerprints: `--fingerprint`
  still annotates `seen_count`, but changes none of the arithmetic.
- With `--emit new`, only new items feed the window.

## Within-run dedupe

Independently of the state store, the engine can suppress an observation it
already emitted recently. The key is `(source, id)`, or `(source,
sha256(body))` when the source did not identify the observation; entries expire
once the window passes, so a genuinely recurring event is still reported.

This is a sliding in-memory window, complementary to the permanent across-run
dedupe above: the store is consulted first. It is engine-level machinery with
no `wait`/`watch` flag of its own in this build — the state store's permanent
dedupe is what a CLI run gets.

## Refusing to start: `--prove`

A wrong matcher does not produce an error — it produces silence for the whole
`--timeout`, which is indistinguishable from the event never happening. `--prove
FILE` makes the rehearsal part of arming the run: the matcher set is evaluated
against the sample *before* any source is constructed or any credential
resolved, and a set that does not match refuses to start with **exit 2**.

The sample may be a whole payload or a single item; with `--items` set the
matchers are tried against the sample and against each item it splits into, and
matching either is enough. The evaluation is the same one `monitaur match`
performs, so a filter that proves here behaves identically at run time.

## Conditions, counts and modes

- `--count N` requires N matches before `wait` exits 0.
- `--any` ends the run as soon as one condition matches; `--all` requires every
  declared condition to have matched at least once. They are mutually
  exclusive, and a config document's `defaults.mode` says the same thing.
- A config file with no explicit mode defaults to `all`.
- `watch` never satisfies itself by counting: it streams every match and ends
  only on a signal or a timeout.

## `keepalive`

`--keepalive <duration>` emits `{"event":"keepalive","ts":...}` whenever that
long passes with nothing written to the event stream. Any real event resets the
cadence, so the interval measures silence rather than wall time. It is how a
consumer tells a live wait from a hung one. Diagnostics on stderr do not reset
it.
