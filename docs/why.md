---
layout: default
title: Why
---

# Why montitaur

**Agents pay for waiting.** When a coding agent needs to know "is CI green
yet?" or "did the deploy come up?", the naive answer is a polling loop — and a
polling loop run from inside an agent is not a cheap shell command. Every probe
is a tool call whose output re-enters the context window; every probe is a turn
the model reads and reasons about. The agent pays full price to learn, forty
times in a row, that nothing has happened yet.

montitaur inverts that: one process blocks until the event happens, costs zero
tokens while nothing is happening, then wakes the agent with one NDJSON line.
The agent spends its budget on the answer, not the waiting.

## Measured impact

All numbers below are from real runs (montitaur v1.2.1, macOS/arm64,
2026-12-11). Nothing is simulated except where explicitly labeled *computed*.

### Two real agents, same job, head to head

Two identical Claude sessions (Haiku) were given the same task: wait for a
local fake deploy that becomes healthy after 45 seconds, then report its
version. One was told to poll; one used `montitaur wait http`.

| | Polling agent | montitaur agent | Delta |
| --- | --- | --- | --- |
| Turns | 10 | 2 | 5× |
| Input tokens | 345,116 | 67,886 | **5.1×** |
| Output tokens | 1,083 | 424 | 2.6× |
| Cost | $0.0717 | $0.0305 | **2.4×** |
| Answer | "1.4.2" ✓ | "1.4.2" ✓ | same |

Both agents got the right answer. One paid five times the tokens for it — on a
**45-second** wait. The gap grows linearly with wait time: a 30-minute wait at
a 30-second poll cadence is ≈2.1M input tokens polled vs ≈68k with montitaur,
**≈30×** (*computed* from the measured per-poll cost, not run).

### The event itself is nearly free

Waiting for a line to appear in a log file: **26 ms** from append to match,
one process, **436 bytes** of total NDJSON output (the `match` line itself is
292 bytes). That is the entire context cost of the answer.

### It returns the answer, not just "done"

Waiting for a deploy endpoint: the endpoint flipped healthy at t=6.00s;
montitaur returned at **t=6.05s** with the version string already extracted
via `--extract` — where the naive `curl` loop needed 7 probes and still had to
parse the response afterwards.

## Methodology, honestly

- The token benchmark is two real `claude -p` sessions on the same prompt
  scaffold, same model, same fake deploy; token and cost figures are read from
  the CLI's own usage reporting.
- Polling overhead depends on the harness and the poll cadence the model
  chooses; 10 turns for a 45s wait is what the polling agent actually did, not
  a worst case.
- The 30-minute figure is arithmetic, not a run, and is labeled computed.
- One benchmark, one machine, one day. Treat it as an existence proof of the
  shape of the saving, not a universal constant.

## When *not* to use it

- The condition is already true (just check it once — no wait needed).
- You need the full stream, not a verdict (`montitaur watch` exists, but a
  dedicated consumer may fit better).
- Sub-second trading-style latency: montitaur is fast, but it is a CLI
  process, not a message bus.

## Try it

```sh
go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest
montitaur wait file --path /tmp/app.log --regex 'ERROR' --timeout 10m
```

Then read the [cookbook]({{ "/cookbook.html" | relative_url }}) — one recipe
per event source, each with the output it produces.
