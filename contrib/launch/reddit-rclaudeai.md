# r/ClaudeAI post

## Title

```
I got tired of Claude Code polling in a loop, so I built a wait primitive + a plugin with a Stop hook that holds the turn open
```

Alternate: `A Claude Code plugin that refuses sleep-loops and won't let the agent end its turn while a wait is still running`

## Flair

`Productivity` (or `Coding` — whichever the sub currently uses for tooling)

## Body

If you've watched Claude Code wait for CI, you've seen this:

```
Bash: gh pr checks 1234     -> "still running"
Bash: sleep 30 && gh pr checks 1234  -> "still running"
Bash: sleep 30 && gh pr checks 1234  -> "still running"
```

Each of those is a tool call, and each result stays in the context window and
gets re-read every turn after. At a ~2k-token round trip and a 30-second
cadence that's about 240k tokens an hour to learn one bit of information. On a
long deploy the waiting eats the context the actual work needed.

So I wrote [montitaur](https://github.com/peter-trerotola/montitaur), a Go
CLI that blocks until a condition is true and exits with a code saying what
happened, plus a Claude Code plugin that wires it into the agent loop. MIT,
single static binary.

### The pattern it enables

Waiting happens in a background process. The harness wakes the agent when that
process exits, so zero tokens are spent while nothing is happening.

1. Start the wait as a Bash tool call with `run_in_background` set, with a run
   id you can refer to later:

   ```sh
   montitaur wait exec --cmd 'gh pr checks 1234 --json state' \
     --jq '.[] | select(.state == "SUCCESS")' \
     --run-id pr-1234 --timeout 30m
   ```

2. Register it, so the `Stop` hook knows not to let the turn end early:

   ```sh
   montitaur hook register --run-id pr-1234 --note "pr 1234 checks" --deadline 30m
   ```

3. Keep working. The wait is a separate process; the agent is free.

4. Collect the result when the background task exits. The exit code is the
   answer: 0 matched, 124 timed out, 3 the source gave up, 2 the invocation was
   wrong. The matching event is one NDJSON line on stdout.

5. Acknowledge it, which releases the `Stop` hook:

   ```sh
   montitaur hook ack --run-id pr-1234
   ```

`montitaur hook list` shows what's outstanding.

### The two hooks, which are the actual point

**`Stop` hook — keeps the turn open until the wait is acked.** This is the
failure mode that made me write the plugin. The agent starts a background wait,
then announces "I've kicked off the CI check!" and ends the turn, and the wait
dies unobserved. With the hook installed:

```
$ montitaur hook register --run-id demo1 --note "demo wait" --deadline 10m
registered wait demo1

$ echo '{"session_id":"s1","stop_hook_active":false}' | montitaur hook stop
{"decision":"block","reason":"montitaur: 1 wait is still outstanding — do not
end the turn yet.\n  - run-id demo1: demo wait (deadline in 10m0s)\nCollect the
result of the background `montitaur wait` run, then record it with\n`montitaur
hook ack --run-id demo1` before stopping."}

$ montitaur hook ack --run-id demo1
acked wait demo1

$ echo '{"session_id":"s1","stop_hook_active":false}' | montitaur hook stop
$ echo $?
0
```

It can't loop: the runtime sets `stop_hook_active` once it has already made the
agent continue, and the hook always allows the stop in that case. If the agent
forgets to ack, the wait's `--deadline` expires and the hook stops blocking on
it.

**`PreToolUse` hook on Bash — guard against sleep-loops.** Denies a Bash
command that hand-rolls polling, and explains the replacement:

```
$ echo '{"session_id":"s1","tool_name":"Bash","tool_input":{"command":
  "while true; do sleep 5; curl -s http://localhost:8080/ready; done"}}' \
  | montitaur hook pretooluse
{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
"permissionDecisionReason":"montitaur: this `while` loop sleeps and re-probes,
which burns tokens and wall-clock time waiting for something the shell could be
told to wait for.\nUse `montitaur wait` instead — it blocks until the condition
holds and exits 0 (124 on timeout), reporting what happened as one NDJSON
event. ..."}}
```

It's deliberately conservative, because a wrong deny costs a tool call the
agent meant to make. Denied: `while true; do sleep 5; curl ...; done`,
`until gh pr checks; do sleep 10; done`, `for i in $(seq 1 60); do kubectl get
pods; sleep 10; done`. Allowed: bare `sleep 5`, `go test ./...`,
`while read -r line; do ...; done < input`, `kubectl wait --for=condition=ready
pod/api --timeout=300s`, and of course `montitaur wait ...`.

Both hooks **fail open**. A request that won't parse, a missing or corrupt
registry, any other internal problem — exit 0, print nothing. A broken hook can
never break your session.

### Install

```sh
go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest
montitaur version
```

The hook commands shell out to the binary by name, so if you keep it somewhere
unusual, edit `hooks/hooks.json` to use an absolute path.

Then install the plugin. `contrib/claude-code` **is** the plugin —
`plugin.json` is its manifest and `hooks/hooks.json` is the hook wiring.
Install it with `/plugin install montitaur` from a marketplace serving that
directory, or copy the directory into your own plugin location.

To skip plugins entirely, copy the `hooks` block out of
`contrib/claude-code/hooks/hooks.json` into `~/.claude/settings.json`
(user-wide) or `.claude/settings.json` (one project). That is all the plugin
does:

```json
{
  "hooks": {
    "Stop": [
      { "hooks": [ { "type": "command", "command": "montitaur hook stop", "timeout": 10 } ] }
    ],
    "PreToolUse": [
      { "matcher": "Bash",
        "hooks": [ { "type": "command", "command": "montitaur hook pretooluse", "timeout": 10 } ] }
    ]
  }
}
```

Confirm with `/hooks`, which should list `montitaur hook stop` under `Stop`
and `montitaur hook pretooluse` under `PreToolUse`.

**Concurrent agents:** `hook register|ack|list` run in the agent's shell, where
the runtime's session id isn't available, so they share one registry named
`default` under `$XDG_STATE_HOME/montitaur/hooks/`. The `Stop` hook reads both
that shared registry and the one named after the session id it's handed. If you
run several agents on one machine, set `MONTITAUR_HOOK_SESSION` (or pass
`--session-id`) per agent and the registries separate.

### If you'd rather have a tool call than a subprocess

```sh
montitaur serve            # MCP over stdio; --transport stdio is the default
```

Four tools: `watch_start` (returns a watch id immediately), `watch_result`
(status, or `wait=true` to block until it finishes), `watch_cancel`,
`watch_list`. No network listener — stdio only. A client disconnect cancels
every wait the session started.

### What you can wait on

Eight compiled-in sources (`montitaur sources` prints them and their flags as
JSON): `file` (a path, directory or doublestar glob, via fsnotify),
`exec` (run a command on an interval, match its output), `http` (poll an
endpoint, match status and/or body), `sse` (hold a server-sent-events stream
open), `ws` (a websocket, with liveness pings and the subscribe frame re-sent
on reconnect), `grpc` (follow a server stream or poll a unary method, with the
method described at run time from reflection or a descriptor file), `mcp`
(watch a channel or thread over socket mode), and `github` (checks, reviews,
comments, workflow runs or releases, over `gh` or the REST API). Matchers are
`--regex`, `--jq`, `--jsonpath`, `--css`, `--glob`, and `--status` for HTTP;
`--extract name=expr` pulls fields onto the event.

Honest caveat: half of those poll. `http`, `exec`, `github` and `grpc` in
`--mode poll` don't make polling disappear — they move the loop out of your
context window into one process. `file`, `sse`, `ws`
and `grpc` in `--mode stream` are genuinely event-driven. And credentials are
passed as references, not values: `--token env:GITHUB_TOKEN` (or `file:`,
`cmd:`, `keychain:`, `stdin:`), and resolved values get redacted out of events
and logs, so a token echoed in a response body prints as
`Bearer [redacted:GITHUB_TOKEN]`.

Happy to take requests for sources. Curious whether anyone else has hit the
Stop-hook problem and solved it a different way.
