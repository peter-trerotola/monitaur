# Launch sequence

Ordering principle: **nothing is announced before it is installable.** Every
post links to the repo, so the repo, the tag, and the install paths come first;
registries second, because they take days to review and you want them landing
*while* attention arrives; posts last, one channel per day so you can actually
answer comments.

One channel per day is not politeness, it's bandwidth. A Show HN that goes well
needs you present for six hours. Two posts in one day means both get half an
author.

---

## Day 0 — Infrastructure (no announcements)

Work domain-and-remote.md top to bottom.

- [ ] README's source table re-checked against `montitaur sources` (**blocker**
      — the compiled-in set has been moving, and every post states it)
- [ ] `docs/` landed by the docs agent and reviewed (`cookbook.md`,
      `schema.md`, `security.md`)
- [ ] Remote created, `main` pushed, topics set
- [ ] `homebrew-montitaur` and `scoop-montitaur` created, tokens set
- [ ] ghcr enabled, workflow permissions set
- [ ] `v1.0.0` tagged, release workflow green, artifacts present
- [ ] All three install paths verified on a clean machine
- [ ] `montitaur.dev` registered and resolving over HTTPS

Gate: if any install path fails, stop. The whole sequence waits.

---

## Day 1-2 — Registries and listings (still no announcements)

These have review latency, so they go in before the posts and surface during
them.

- [ ] Official MCP registry: `server.json` committed, `mcp-publisher publish`
      run (mcp-registry.md §1)
- [ ] PulseMCP / mcp.so listings submitted (mcp-registry.md §3, §4)
- [ ] Glama: repo made legible; claim/submit if a flow exists (§2)
- [ ] awesome-mcp-servers PR opened (awesome-lists.md §3)
- [ ] awesome-claude-code PR opened — via its form/script, not a hand-edited PR
      (awesome-lists.md §2)

Hold back: awesome-go (needs ~3 weeks repo age — queue for Day 30),
awesome-cli-apps (Day 10), awesome-selfhosted (don't).

---

## Day 3 — r/ClaudeAI

Post `reddit-rclaudeai.md`. Tuesday-Thursday, 09:00-11:00 ET.

Why first: the warmest audience, the lowest stakes, and the comments surface
the install friction and objections you'd rather not meet for the first time on
HN. Treat it as a rehearsal that happens to be real.

- [ ] Posted; flair set
- [ ] Watch for two hours, answer everything
- [ ] Log every install problem reported — fix before Day 5
- [ ] Note which objections recur; fold the best answers into the HN post

Reddit specifics: don't crosspost to r/LocalLLaMA or r/programming the same
day. Don't reply to criticism with a feature list. If the top comment is "why
not just use X", answer it with the trade-off, not the rebuttal.

---

## Day 5 — Show HN

Post `show-hn.md`. Tuesday-Thursday, 08:00-10:00 ET. Submit the GitHub URL, then
immediately add the body as your own first comment.

- [ ] Any Day-3 install bugs fixed and re-released first
- [ ] Posted
- [ ] **Clear the next six hours.** Answer every comment, including hostile
      ones, in your own voice and short
- [ ] Do not ask anyone to upvote; do not post the link anywhere while it's on
      the front page

HN specifics: never argue with a downvote; never say "great question"; concede
real points immediately and say what you'll change. If someone finds a bug,
thank them, open an issue in front of them, and link it. The single highest-value
outcome of a Show HN is not stars, it's the three comments that tell you what
the tool is actually for.

---

## Day 7 — Lobste.rs

Post `lobsters.md` with tags `go`, `devops`, `ai`.

- [ ] Submitter standing / rate limit checked
- [ ] Posted with the author box ticked
- [ ] Comment posted leading with the contract, not the token math

---

## Day 10+ — Long tail

- [ ] awesome-cli-apps PR
- [ ] A short write-up if the HN comments produced a genuinely new idea — a
      blog post about *what people wanted* is more interesting than a second
      launch post
- [ ] Day 30: awesome-go PR, once the age and pkg.go.dev requirements clear

---

## Success metrics to watch

Not vanity numbers — signals that tell you whether to keep building.

| Signal | Where | What it means |
| --- | --- | --- |
| `go install` / `brew install` counts | release asset download counts, `gh api repos/.../releases` | The only number that means someone ran it |
| Issues filed asking for a **specific source** | GitHub issues | The clearest roadmap signal available. Three requests for the same source is a decision |
| Issues about the **event/exit-code contract** | GitHub issues | Highest-value feedback. The contract is frozen-ish; now is when changing it is cheap |
| Plugin/MCP install reports | r/ClaudeAI comments, issues | Whether the integration story lands or just the CLI does |
| Ratio of "what is this for" to "I need this for X" comments | HN/Reddit threads | If the first dominates, the positioning is wrong, not the tool |
| Registry listing approvals | MCP registry, awesome-list PRs | Slow but compounding; the long-tail traffic source |
| Stars | GitHub | Weakest signal. Watch the trajectory's *shape* only, and never quote a number in a post |

Explicitly **not** a goal: front page placement. A Show HN that reaches 40
points and produces five thoughtful issues beat one that reaches 400 and
produces none.

Review at Day 14: if the dominant request is a source that doesn't exist, build
it. If the dominant complaint is the contract, fix it before anyone depends on
it. If the dominant reaction is indifference, the token-math framing failed and
the honest move is to ask why rather than to post again louder.

---

## Reply guidance for predictable questions

Short, specific, and concede what's true. The answers below are the honest
ones; don't improve them into marketing.

### "How is this different from wait4x?"

> wait4x is good and I'd recommend it for what it does: readiness checks
> against a known catalogue of services — is Postgres accepting connections,
> is this port open. It answers "is it up".
>
> montitaur is aimed one step past readiness: an arbitrary condition over a
> stream, and a structured answer about *what* matched rather than just that
> something did. The parts that aren't in wait4x's scope are the exit-code
> contract (124 vs 75 vs 3 tell a caller different things), the NDJSON event
> with extracted fields, and at-least-once replay via `--run-id`/`--ack` so a
> consumer can be idempotent across a crash.
>
> If your question is "block until my database is ready", use wait4x. It's
> smaller and more direct, and ~1.4k people agree.

### "Why not just `curl` in a loop?"

> For a shell script, do that — it's free and you already know how to write it.
>
> The loop stops being free when the thing running it is an LLM agent. Every
> iteration is a tool call whose output goes into the context window and gets
> re-read on every later turn. At a ~2k-token round trip and 30-second cadence
> that's ~240k tokens an hour to learn one bit. montitaur runs one process
> that blocks, so the agent spends tokens starting the wait and collecting the
> result and nothing in between.
>
> The second reason, which applies to scripts too: a hand-rolled loop gets the
> edge cases wrong. Distinguishing "timed out" from "the source died" from "my
> flags were wrong", not re-reporting a match after a restart, not printing the
> token when the server echoes it back. That's what the contract is for.
>
> And to be straight about it: for the `http`, `exec`, `github` and
> `grpc --mode poll` sources montitaur *is* polling. It doesn't abolish the
> loop, it moves it out of the caller's context and gets the edges right.
> `file`, `sse`, `ws` and `grpc --mode stream` are
> genuinely event-driven.

### "Why Go?"

> One static binary with no runtime, cross-compiled for Linux/macOS/Windows on
> amd64 and arm64, which matters a lot when the install instruction has to work
> inside someone else's CI container or on an agent's machine you don't control.
> `go install` is also a credible install path before any packaging exists.
>
> Good concurrency primitives for the actual shape of the problem — several
> sources, contexts, timeouts, signal handling — and good libraries for the
> matchers (gojq, goquery, fsnotify, doublestar).
>
> Rust would have worked. Python or Node would have meant shipping a runtime,
> which for a tool whose whole pitch is "drop this one file in" is the wrong
> trade.

### "Isn't `cmd:` for secrets a shell-injection footgun?"

Concede the shape of the concern, then be precise about the threat model.

> Fair question, and worth being precise. `cmd:SOMETHING` runs
> `sh -c SOMETHING` — it exists so you can say
> `--token 'cmd:op read op://vault/gh/token'` or `cmd:gcloud auth print-access-token`
> instead of putting the secret on disk, which is the pattern every secret
> manager expects.
>
> The threat model: the string comes from the config file or the command line,
> which is to say from whoever is already running the process. If an attacker
> controls your montitaur flags they can run commands directly; `cmd:` grants
> nothing new. It is not a place untrusted input flows into — nothing from an
> HTTP response or a watched file is ever interpolated into it.
>
> What `cmd:` is actually there to *avoid* is worse: the secret never appears
> in argv, so it isn't in `ps` output, your shell history, or an agent's
> transcript of the command it ran. There are five other schemes if you'd
> rather not shell out at all — `env:`, `file:`, `keychain:`, `stdin:`, and
> `literal:` for throwaway runs.
>
> Resolved values are registered with a redactor that every emitted line goes
> through, so a token reflected in a response body prints as
> `Bearer [redacted:GITHUB_TOKEN]` in events, stderr and the on-disk state
> file. The config linter refuses a credential pasted in literally and names
> the scheme to move it to, and a world-readable credential file gets a
> warning.
>
> If you think the redactor or the linter has a hole, that's the issue I most
> want filed.

### "Does the Claude Code Stop hook mean the agent can never stop?"

> No, and that was the first thing I made sure of. It cannot loop: once the
> runtime has already made the agent continue it sets `stop_hook_active`, and
> the hook always allows the stop in that case. Registered waits also carry a
> `--deadline`, so a wait the agent forgets to ack stops blocking on its own.
> And every hook fails open — anything it can't parse exits 0 and prints
> nothing, because a broken hook is worse than no hook.

### "The PreToolUse guard will block things I meant to run."

> It's a heuristic over shell shape, so it can be wrong, and it's tuned
> conservative because a wrong deny costs a tool call the agent meant to make.
> Bare `sleep 5`, `go test ./...`, `while read -r line; ...` and
> `kubectl wait --for=condition=ready` are all allowed; what it refuses is the
> sleep-and-re-probe shape. If it denies something it shouldn't, that's a bug
> with a failing test case attached — please file it. It's also one hook: if
> you want the `Stop` hook and not the guard, install one block instead of two.

### "Why only eight sources? / Do you support <X>?"

> Eight are compiled in and tested: `file`, `exec`, `http`, `sse`, `ws`,
> `grpc`, `mcp` and `github`. Four of those can be event-driven — `file`,
> `sse`, `ws` and `grpc` in `--mode stream`; the rest
> poll, and I'd rather say so than call relocating a loop an abolition of it.
>
> Beyond them, `exec` plus `--jq` covers a surprising amount — anything with
> a CLI becomes a source, including `gh`, `kubectl` and `aws`. And `sse` means
> ntfy works as a source today, so anything that can POST to an ntfy topic can
> wake an agent.
>
> Note the source list is the one thing in these posts that moves; `montitaur
> sources` prints the current set as JSON and is the authority.
>
> Tell me which source you actually need; that's the most useful thing I could
> hear right now.

### "Why would I want NDJSON instead of just an exit code?"

> You often don't — exit code alone is the common case and `--quiet` suppresses
> the diagnostics. The event exists for when "it matched" isn't enough: which
> of several conditions matched, what the payload was, what fields you asked to
> extract, and whether this is a replay of something you've already seen. Six
> event types, golden-file tested, so it's a parse target rather than output to
> scrape.

### "This is just a cron/systemd/Kubernetes problem."

> For scheduled work, yes, use those. This isn't scheduling — it's a single
> blocking wait inside a process that has something to do next and can't
> proceed until the world changes. `kubectl wait` is the closest thing in
> spirit and I'd use it over this for pod conditions; it just only knows about
> Kubernetes objects.

---

## Things not to do

- Don't post to more than one channel per day.
- Don't post before every install path is verified from a clean machine.
- Don't quote star counts or adoption numbers for montitaur. There aren't any
  and inventing momentum is the fastest way to lose a technical audience.
- Don't claim a source without checking. All eight — including `ws`, `grpc`
  and `github` — are compiled in as of this writing, but the source list is the
  one thing in these posts that moves: re-run `montitaur sources` before each
  post and state whatever it prints.
- Don't describe `montitaur serve` as having a network listener or a remote
  transport. It's stdio only.
- Don't argue positioning in comment threads. Note the objection, answer the
  trade-off once, move on.
- Don't ship a feature mid-launch to satisfy one commenter. Write it down.
