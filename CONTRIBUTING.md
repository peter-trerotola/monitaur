# Contributing to monitaurus

Thanks for looking. monitaurus is a small, deliberately narrow tool, and the
bar for a change is that it makes the tool better at one thing: waiting for an
external event and reporting it as one NDJSON line.

## Development setup

You need Go 1.25 or newer and nothing else. The race-detector target needs a C
toolchain (whatever `cgo` already uses on your machine).

```sh
git clone https://github.com/peter-trerotola/monitaurus
cd monitaurus
make build
./monitaurus version
```

Everything CI runs is a make target, so a green `make ci` locally means a green
pipeline:

| Target | What it does |
| --- | --- |
| `make build` | compile the binary into the repository root |
| `make test` | run the test suite |
| `make race` | run the suite under the race detector (needs cgo) |
| `make vet` | `go vet ./...` |
| `make lint` | `golangci-lint run` |
| `make tidy` | check that `go.mod`/`go.sum` are tidy |
| `make ci` | build, vet, race, lint, tidy — the whole gate |
| `make release-dry` | build a full snapshot release without publishing |
| `make check-release` | validate `.goreleaser.yaml` against the v2 schema |

`make help` lists them all.

## Release publishing: the Homebrew tap and Scoop bucket

Tagged releases publish the Homebrew cask to
[`peter-trerotola/homebrew-monitaurus`](https://github.com/peter-trerotola/homebrew-monitaurus)
(`Casks/monitaurus.rb` on `master`) and the Scoop manifest to
[`peter-trerotola/scoop-monitaurus`](https://github.com/peter-trerotola/scoop-monitaurus)
(`bucket/monitaurus.json` on `master`). The workflow's default `GITHUB_TOKEN`
cannot push cross-repo, so this requires the `TAP_GITHUB_TOKEN` repository
secret. When the secret is unset, goreleaser's `skip_upload` template resolves
to `true` and the release completes without touching the tap or bucket —
harmless, but the tap goes stale.

One-time setup (repo admin):

1. Create a fine-grained GitHub PAT scoped to the `homebrew-monitaurus` and
   `scoop-monitaurus` repositories with **Contents: read and write**
   permission (no other permissions needed).
2. `gh secret set TAP_GITHUB_TOKEN --repo peter-trerotola/monitaurus`

That is the only manual step; every release thereafter updates both channels
automatically.

## Architecture: one package, one job, frozen contracts

monitaurus is built so that a change can be reasoned about — and reviewed — one
package at a time. The rule is **one owner per package, and the contracts
between packages are frozen**:

- A package's exported types and interfaces are a contract its neighbours
  depend on. Changing one is a deliberate, separate, discussed change — not a
  side effect of implementing a feature.
- Work inside a package freely; work *across* package boundaries only when the
  boundary itself is the point of the change.
- **Sources stay policy-free.** A source observes the outside world and emits
  observations. It does not decide what matches, how often to retry, when to
  debounce, what the exit code should be, or what gets redacted. Those are
  decided by the matcher, the engine and the event layer respectively. If you
  find yourself adding an `if` about *meaning* inside a source, it belongs
  somewhere else.
- The event envelope is **additive-only**. A release may add a field. It may
  never remove or repurpose one. See [docs/schema.md](docs/schema.md).

## Tests are required

Every change ships with tests. Specifically:

- A new source needs tests against a local fake — a real server, file or
  process on a temp path, not a mocked interface.
- A new or changed flag needs a CLI-level test.
- A documented example has to actually run. `docs/cookbook_test.go` extracts
  every command fence in `docs/cookbook.md` marked `<!-- test: name [mode] -->`
  and executes it, and the same test file checks every long flag mentioned
  anywhere in the docs against the binary's own help. Prose that drifts from
  the binary fails the build.
- Run `CGO_ENABLED=1 go test -race ./...` before you push. Waiting on events is
  concurrent by nature and the race detector earns its keep here.

## Commits and pull requests

- **Conventional commits.** `feat:`, `fix:`, `docs:`, `test:`, `chore:`, `ci:`,
  `refactor:`, `style:`, with an optional scope: `feat(source/ws): …`. The
  release notes are generated from these, so `feat:` and `fix:` are the two
  that will be read by users — get those subjects right.
- A breaking change gets a `!` (`feat(event)!: …`) and an explanation in the
  body. Given the additive-only envelope, expect to be asked why.
- Keep a pull request to one logical change. Fill in the template: what, why,
  which packages, what tests.
- `gofmt` is not negotiable; `make lint` must be clean.

## Documentation

Prose lives in [`docs/`](docs/) and is part of the product:

- [docs/cookbook.md](docs/cookbook.md) — a runnable recipe per source/matcher
  pairing.
- [docs/schema.md](docs/schema.md) — the event envelope, exit codes, `--ack`
  replay, debounce and dedup.
- [docs/security.md](docs/security.md) — the threat model, why no credential is
  ever an argv element, and what redaction covers.

If your change makes any of those three wrong, fixing them is part of your
change.

## Reporting bugs and vulnerabilities

Bugs: open an issue with the bug report template. Vulnerabilities: do **not**
open an issue — see [SECURITY.md](SECURITY.md).

## Conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md).
