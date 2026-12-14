# Awesome-list submission checklist

Each entry below is ready to paste in that list's own format. Before any PR,
re-read the target list's CONTRIBUTING.md — these lists change their rules —
and check the list isn't archived.

Universal preconditions (all of these gate every PR here):

- [ ] `github.com/peter-trerotola/montitaur` exists, is public, and `main` is pushed
- [ ] `v1.0.0` tagged and the release has downloadable binaries
- [ ] README's "Under construction / subcommands are stubs" banner removed
- [ ] LICENSE present (MIT — already in the repo)
- [ ] Repo description and topics set on GitHub (several lists require a description)
- [ ] CI badge green on `main`

Submit these one at a time, a few days apart. A burst of awesome-list PRs from
a brand-new account reads as spam to maintainers who all watch each other.

---

## 1. awesome-go

- Repo: https://github.com/avelino/awesome-go
- Section: **Utilities** (alphabetical). If a reviewer prefers it, **DevOps
  Tools** is the fallback.
- Format: `- [name](link) - Description, capitalized, ending with a period.`
- Hard requirements to check first: awesome-go gates on repo age (typically
  ~3 weeks minimum), stars, test coverage, `golangci-lint` clean, and a
  `pkg.go.dev` entry. **Do not submit on day one — this one will be closed.**
  Queue it for ~1 month after the tag.

Entry:

```markdown
- [montitaur](https://github.com/peter-trerotola/montitaur) - Block until an external condition holds, then exit with a code that says why and one NDJSON event that says what.
```

- [ ] Repo at least 3 weeks old
- [ ] `golangci-lint run` clean (`.golangci.yml` is in the repo)
- [ ] pkg.go.dev page rendered for `github.com/peter-trerotola/montitaur`
- [ ] Inserted in correct alphabetical position within the section
- [ ] One entry per PR, no other changes

PR title:

```
Add montitaur
```

PR body (awesome-go's template asks these questions; answer them inline):

```markdown
Adding montitaur to Utilities.

**Link:** https://github.com/peter-trerotola/montitaur

**What it does:** A single-binary CLI that blocks until an external condition
is satisfied — an HTTP endpoint answers with the right body, a file or glob
gets new content, a command's output matches, an SSE stream delivers a frame —
then exits with a code that distinguishes matched / timeout / resumable timeout
/ source failure, and emits one NDJSON event describing the match. Built so a
calling process (a CI step, a Makefile, an AI agent) can wait for something
instead of polling for it.

**Checklist**

- [x] The repo documentation has a pkg.go.dev link and a coverage/CI badge
- [x] The repo has a clear description and topics set
- [x] `go test ./...` passes; tests run on Linux, macOS and Windows in CI
- [x] `golangci-lint run` is clean and the config is committed
- [x] MIT licensed
- [x] Added in alphabetical order, one item, no other edits
```

---

## 2. awesome-claude-code

- Repo: https://github.com/hesreallyhim/awesome-claude-code
- Section: **Hooks** is the primary fit. If the list's current structure has a
  **Tooling** / **CLI Tools** section, that is the second choice; the plugin
  and the MCP server both also fit **MCP Servers** but pick one section only.
- Format: this list has historically used a submission form or a CSV/script
  (`make add` or an issue template) rather than hand-edited Markdown. **Check
  CONTRIBUTING.md and use the form if one exists** — hand-edited PRs get
  closed. The Markdown shape is a bolded link, an author line, and a
  description.

Entry (Markdown form):

```markdown
### [montitaur](https://github.com/peter-trerotola/montitaur)

&nbsp;&nbsp;&nbsp;&nbsp;Author: [Peter Trerotola](https://github.com/peter-trerotola) &nbsp;&nbsp;|&nbsp;&nbsp; License: MIT

A `Stop` hook that will not let the agent end its turn while a wait it started
is still outstanding, and a `PreToolUse` hook that denies hand-rolled Bash
polling loops and replies with the equivalent `montitaur wait` command. Both
fail open. Backed by a CLI that blocks on HTTP, file, exec and SSE conditions
and exits with a code saying what happened, so waiting costs no tokens.
```

Single-line form, if the section uses a flat list:

```markdown
- [montitaur](https://github.com/peter-trerotola/montitaur) - Stop hook that holds the turn open until a registered wait is acked, plus a PreToolUse guard against sleep-loops; backed by a CLI that blocks on external conditions so waiting costs no tokens.
```

- [ ] CONTRIBUTING.md read; used the form/script if required
- [ ] Section chosen (Hooks), only one section
- [ ] Links point to the repo, not to `contrib/claude-code` (lists prefer repo roots)

PR title:

```
Add montitaur (hooks: Stop + PreToolUse for event-waiting)
```

PR body:

```markdown
**Resource:** montitaur
**Link:** https://github.com/peter-trerotola/montitaur
**Section:** Hooks
**Author:** @peter-trerotola
**License:** MIT

A Claude Code plugin (in `contrib/claude-code`, installable as-is) plus the CLI
behind it.

Two hooks:

- `Stop` → `montitaur hook stop`. Blocks the agent from ending its turn while
  a wait it registered is unacknowledged and its deadline hasn't passed. This
  fixes the common failure where the agent starts a background wait, announces
  it, and ends the turn. It cannot loop: `stop_hook_active` always allows.
- `PreToolUse` (matcher `Bash`) → `montitaur hook pretooluse`. Denies commands
  that hand-roll a polling loop (`while true; do sleep 5; curl ...; done`) and
  returns the equivalent `montitaur wait` invocation as the deny reason.
  Conservative by design — bare `sleep`, `kubectl wait` and `while read` are
  allowed.

Both hooks fail open: anything unparseable exits 0 and prints nothing, so a
broken hook can never break a session.

Also ships `montitaur serve`, an MCP server over stdio with `watch_start`,
`watch_result`, `watch_cancel` and `watch_list`.

Install is `go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest`
plus the plugin directory, or copying one `hooks` block into settings.json.
Tested on Linux, macOS and Windows. MIT.
```

---

## 3. awesome-mcp-servers

- Repo: https://github.com/punkpeye/awesome-mcp-servers (the most-trafficked
  one). Also consider https://github.com/modelcontextprotocol/servers under its
  community-servers section — check whether it still accepts additions, as it
  has periodically frozen that list in favour of the registry.
- Section: **🛠️ Developer Tools** (or **Monitoring** if the current structure
  has one — montitaur fits either; pick Developer Tools).
- Format: `- [name](link) 🏷️ emoji-legend-marks - Description.` The legend marks
  matter: this list uses 🐍/📇/🏎️/#️⃣/☕ for language and 🏠/☁️ for local/cloud.
  For Go the mark is **🏎️** and for a local-only server **🏠**. Re-read the
  legend at the top of the README before submitting — the marks get revised.

Entry:

```markdown
- [peter-trerotola/montitaur](https://github.com/peter-trerotola/montitaur) 🏎️ 🏠 - Wait for external events instead of polling them. Start a watch on an HTTP endpoint, file, command or SSE stream and collect its result as a tool call, so an agent spends no tokens while blocked.
```

- [ ] Legend marks verified against the current README legend
- [ ] Alphabetical position within the section correct (`peter-trerotola/...`)
- [ ] Only one line changed

PR title:

```
Add montitaur - wait for external events without polling
```

PR body:

```markdown
Adding montitaur under Developer Tools.

**Repo:** https://github.com/peter-trerotola/montitaur
**Install:** `go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest`
**Run:** `montitaur serve` (stdio transport; no network listener)
**Language:** Go (🏎️), local-only (🏠), MIT

Tools:

| Tool | Description |
| --- | --- |
| `watch_start` | Start waiting for something to happen; returns a watch id immediately. |
| `watch_result` | Report a watch's status, exit code, reason and match events; `wait=true` blocks until it finishes. |
| `watch_cancel` | Cancel a running watch and report how it ended. |
| `watch_list` | List every watch this session started, with its status. |

A client disconnect cancels every watch the session started. Conditions are
expressed over four sources (HTTP polling, file/glob via filesystem
notifications, a command run on an interval, and server-sent events) with
`regex`, `jq`, `jsonpath`, `css`, `glob` and HTTP status matchers.
```

---

## 4. awesome-selfhosted — candidate, probably **not** a fit

- Repo: https://github.com/awesome-selfhosted/awesome-selfhosted
- **Assessment: skip for now.** That list's stated scope is network services
  and web applications you host for yourself. Montitaur is a CLI with no
  server, no web UI, and (by design) no network listener — `montitaur serve`
  is stdio-only. A submission would most likely be closed as out of scope, and
  a closed PR there is worth less than no PR.
- Revisit only if montitaur ever grows a long-running daemon with an HTTP
  interface. Note it in the issue tracker rather than submitting speculatively.

Entry, held in reserve if the scope ever fits (**Monitoring** section;
awesome-selfhosted requires a demo/docs link, a language tag and an SPDX
licence tag, and requires the project to be at least a few weeks old):

```markdown
- [montitaur](https://github.com/peter-trerotola/montitaur) - Waits until an external condition holds — an HTTP endpoint answers, a file changes, an SSE stream delivers — then exits with a status code and one NDJSON event. `MIT` `Go`
```

- [ ] (blocked) project exposes a hosted service, not just a CLI

---

## 5. Secondary targets, lower priority

- [ ] **awesome-cli-apps** (https://github.com/agarrharr/awesome-cli-apps) —
      section *Development → Other*. Format
      `- [name](link) - Description.`

      ```markdown
      - [montitaur](https://github.com/peter-trerotola/montitaur) - Block until an external condition holds, then exit with a code that says why.
      ```

- [ ] **Claude Code plugin marketplaces** — once a marketplace manifest serving
      `contrib/claude-code` exists, list there too. This is a release-agent /
      owner task, not an awesome-list PR; tracked in domain-and-remote.md.
- [ ] **MCP registries** — see mcp-registry.md; those are submissions, not
      awesome-list PRs, and they come before these.

---

## Order and etiquette

1. awesome-mcp-servers and awesome-claude-code first — newest lists, fastest
   review, lowest age requirements.
2. awesome-cli-apps next.
3. awesome-go last, roughly a month after the tag, once it clears the age and
   pkg.go.dev requirements.
4. awesome-selfhosted: don't.

Rules that get PRs closed, in every one of these lists: more than one entry per
PR, an entry out of alphabetical order, a description that doesn't start with a
capital or doesn't end with a period, a description that reads as marketing
("blazing fast", "the best way to"), editing the table of contents by hand when
a script generates it, and any claim the repo can't back. Keep each description
to one sentence that says what the thing does.
