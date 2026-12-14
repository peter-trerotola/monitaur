# montitaur for Claude Code

A Claude Code plugin that wires montitaur into the agent loop, so an agent
waits for the outside world instead of polling it.

It installs two hooks:

| Hook | Command | What it does |
| --- | --- | --- |
| `PreToolUse` (matcher `Bash`) | `montitaur hook pretooluse` | Denies a Bash command that hand-rolls a polling loop, and explains how to express the same wait as `montitaur wait`. |
| `Stop` | `montitaur hook stop` | Keeps the agent from ending its turn while a wait it registered is still outstanding. |

Both hooks fail open. A request that will not parse, a missing or corrupt wait
registry, or any other internal problem exits 0 and prints nothing, so a
broken hook can never break a session.

## Install

1. Put `montitaur` on `PATH`:

   ```sh
   go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest
   montitaur version
   ```

   The hook commands shell out to the binary by name, so if you keep it
   somewhere unusual, edit `hooks/hooks.json` to use an absolute path.

2. Install the plugin. This directory is the plugin: `plugin.json` is its
   manifest and `hooks/hooks.json` is the hook wiring. Install it with
   `/plugin install montitaur` from a marketplace that serves this
   directory, or copy the directory into your own plugin location.

   To skip plugins entirely, copy the `hooks` block out of
   `hooks/hooks.json` into `~/.claude/settings.json` (user-wide) or
   `.claude/settings.json` (one project). That is all the plugin does.

3. Confirm the hooks are live with `/hooks`, which should list `montitaur
   hook stop` under `Stop` and `montitaur hook pretooluse` under
   `PreToolUse`.

## The background-Bash pattern

The point of the plugin is this shape of work. Waiting happens in a background
process, and the harness wakes the agent when that process exits — so no
tokens are spent while nothing is happening.

1. **Start the wait in the background.** Run it as a Bash tool call with
   `run_in_background` set, giving it a run id you can refer to later:

   ```sh
   montitaur wait exec --cmd 'gh pr checks 1234 --json state' \
     --jq '.[] | select(.state == "SUCCESS")' \
     --run-id pr-1234 --timeout 30m
   ```

2. **Register it**, so the `Stop` hook knows not to let the turn end early:

   ```sh
   montitaur hook register --run-id pr-1234 --note "pr 1234 checks" --deadline 30m
   ```

3. **Keep working.** The wait is a separate process; the agent is free.

4. **Collect the result** when the background task exits. Its exit code is the
   answer: 0 matched, 124 timed out, 3 the source gave up, 2 the invocation
   was wrong. The matching event is one NDJSON line on stdout.

5. **Acknowledge it**, which releases the `Stop` hook:

   ```sh
   montitaur hook ack --run-id pr-1234
   ```

`montitaur hook list` shows what is currently outstanding.

If the agent forgets step 5, the wait's `--deadline` expires and the `Stop`
hook stops blocking on it. And a `Stop` block never repeats: the runtime sets
`stop_hook_active` once it has already made the agent continue, and the hook
always allows the stop in that case, so a block cannot loop.

## Sessions

`montitaur hook register|ack|list` run in the agent's shell, where the
runtime's session id is not available, so they share one registry named
`default` under `$XDG_STATE_HOME/montitaur/hooks/`. The `Stop` hook reads
both that shared registry and the one named after the session id it is handed.
To keep concurrent agents apart, set `MONTITAUR_HOOK_SESSION` (or pass
`--session-id`) to a per-agent value and the registries separate.

## What the Bash guard refuses

Denied — a loop that sleeps and re-probes:

```sh
while true; do sleep 5; curl -s http://localhost:8080/ready; done
until gh pr checks; do sleep 10; done
for i in $(seq 1 60); do kubectl get pods; sleep 10; done
sleep 10 && gh pr checks; sleep 10 && gh pr checks
```

Allowed — the guard is conservative on purpose, since a wrong deny costs a
tool call the agent meant to make:

```sh
sleep 5                                   # a bare sleep is fine
go test ./...
while read -r line; do echo "$line"; done < input
kubectl wait --for=condition=ready pod/api --timeout=300s
montitaur wait http --url https://api.example.com/health --status 200 --timeout 10m
```
