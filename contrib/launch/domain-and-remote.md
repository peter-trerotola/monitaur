# Owner checklist: remote, taps, ghcr, domain, tag

Every step here is **yours to run** — these create public resources and spend
money, so nothing in this repo does them automatically. Work top to bottom; the
later steps depend on the earlier ones.

Assumes `gh auth status` is already authenticated as `peter-trerotola` with the
`repo`, `write:packages` and `workflow` scopes. Check with:

```sh
gh auth status
```

---

## 0. Pre-flight

- [ ] `go test -race ./...` green locally
- [ ] README reviewed against the binary one last time — in particular the
      source table, since the compiled-in set has been changing. `montitaur
      sources` is the authority
- [ ] `docs/cookbook.md`, `docs/schema.md`, `docs/security.md` landed and
      reviewed (docs agent's deliverable)
- [ ] `git log --oneline` reviewed; no secrets in history
      (`git log -p | grep -iE 'ghp_|xox|AKIA|sk-'` returns nothing)
- [ ] `.github/workflows/release.yml` exists and is correct (release agent's
      deliverable — confirm before tagging, since the tag is what fires it)

---

## 1. Create the remote and push

```sh
cd /Users/petros/code/montitaur

gh repo create peter-trerotola/montitaur \
  --public \
  --source=. \
  --remote=origin \
  --description "Block until an external condition holds, then exit with a code that says why. A wait primitive for CI, scripts and AI agents." \
  --push
```

That creates the repo, adds `origin`, and pushes the current branch in one go.
Then verify and push tags (there are none yet, but make the habit explicit):

```sh
git remote -v
git push origin main
git push origin --tags
```

Set topics, which several awesome-lists and Glama read:

```sh
gh repo edit peter-trerotola/montitaur --add-topic \
  cli,golang,devops,ci,mcp,mcp-server,claude-code,agents,monitoring,wait
```

Turn on the things a public repo should have:

```sh
gh repo edit peter-trerotola/montitaur \
  --enable-issues \
  --enable-discussions \
  --delete-branch-on-merge
```

- [ ] Repo visible at https://github.com/peter-trerotola/montitaur
- [ ] CI run triggered by the push is green on all three OSes
- [ ] Description and topics set

---

## 2. Create the Homebrew tap

The tap must exist **before** the release workflow runs, or the workflow's
formula push fails.

```sh
gh repo create peter-trerotola/homebrew-montitaur \
  --public \
  --description "Homebrew tap for montitaur" \
  --add-readme \
  --clone=false
```

The release workflow needs a token that can push to that repo. A default
`GITHUB_TOKEN` cannot push cross-repo, so create a fine-grained PAT with
**Contents: read and write** on `homebrew-montitaur` only, then:

```sh
gh secret set HOMEBREW_TAP_TOKEN --repo peter-trerotola/montitaur
# paste the PAT when prompted
```

- [ ] Tap repo exists
- [ ] `HOMEBREW_TAP_TOKEN` secret set (name must match what release.yml expects
      — check the workflow and reconcile)

Post-release, the install path users get is:

```sh
brew install peter-trerotola/montitaur/montitaur
```

---

## 3. Create the Scoop bucket

```sh
gh repo create peter-trerotola/scoop-montitaur \
  --public \
  --description "Scoop bucket for montitaur" \
  --add-readme \
  --clone=false
```

Same token question: if the workflow pushes the manifest, reuse the PAT (grant
it Contents write on this repo too) and set it:

```sh
gh secret set SCOOP_BUCKET_TOKEN --repo peter-trerotola/montitaur
```

- [ ] Bucket repo exists
- [ ] Token secret set and the name matches release.yml

Post-release install path:

```sh
scoop bucket add montitaur https://github.com/peter-trerotola/scoop-montitaur
scoop install montitaur
```

---

## 4. Enable GitHub Container Registry (ghcr)

The official MCP registry submission anchors on an OCI image, so this is a
prerequisite for mcp-registry.md, not an optional extra.

1. Grant the workflow permission to publish packages. In the repo's
   **Settings → Actions → General → Workflow permissions**, ensure
   *Read and write permissions* is selected:

   ```sh
   gh api -X PUT repos/peter-trerotola/montitaur/actions/permissions/workflow \
     -f default_workflow_permissions=write \
     -F can_approve_pull_request_reviews=false
   ```

2. The release workflow must declare `packages: write` in its `permissions`
   block and log in with the built-in token:

   ```yaml
   permissions:
     contents: write
     packages: write
   # ...
   - uses: docker/login-action@v3
     with:
       registry: ghcr.io
       username: ${{ github.actor }}
       password: ${{ secrets.GITHUB_TOKEN }}
   ```

   Confirm that's present before tagging; if the release agent didn't include
   it, the image step will fail.

3. The first push creates the package as **private**. After the release, make
   it public and link it to the repo — do this in
   **github.com/users/peter-trerotola/packages → montitaur → Package settings**,
   since there is no stable CLI for package visibility.

- [ ] Workflow permissions set to read/write
- [ ] `packages: write` present in release.yml
- [ ] (after release) package visibility set to public
- [ ] `docker pull ghcr.io/peter-trerotola/montitaur:1.0.0` works from a clean
      machine with no auth

---

## 5. Register montitaur.dev

Registrar-agnostic. `.dev` is on the HSTS preload list, so it is **HTTPS-only
by force** — there is no http:// fallback, and a misconfigured cert is a hard
failure rather than a warning. GitHub Pages issues a Let's Encrypt cert
automatically, so this is fine, but expect a window where the domain is
unreachable until the cert is issued.

1. **Check availability and register.** Any registrar that sells `.dev`
   (Cloudflare Registrar sells at cost and includes WHOIS privacy; Namecheap,
   Porkbun, Google Domains' successor Squarespace all work). Expect roughly
   $12-15/year.
   - Enable WHOIS privacy.
   - Enable auto-renew. A lapsed domain after a launch is worse than never
     having had one.
   - Enable registrar lock / transfer lock.

2. **Decide the host.** Recommended: GitHub Pages serving `docs/` from `main`,
   because the docs agent is already producing `docs/`, so the site and the
   documentation stay the same artifact. No build step, no second repo.

3. **Point DNS at GitHub Pages.** For the apex `montitaur.dev`, four A records
   and four AAAA records:

   ```
   A     @   185.199.108.153
   A     @   185.199.109.153
   A     @   185.199.110.153
   A     @   185.199.111.153
   AAAA  @   2606:50c0:8000::153
   AAAA  @   2606:50c0:8001::153
   AAAA  @   2606:50c0:8002::153
   AAAA  @   2606:50c0:8003::153
   ```

   And a CNAME for `www`:

   ```
   CNAME www  peter-trerotola.github.io.
   ```

   Verify GitHub's current Pages IPs before trusting the list above — they do
   change, and the authority is GitHub's "Managing a custom domain for your
   GitHub Pages site" docs page.

   If using Cloudflare DNS, set those records to **DNS-only (grey cloud)**
   initially. Cloudflare's proxy in front of Pages causes certificate issuance
   to fail until Pages has its own cert.

4. **Verify the domain** so nobody else can claim it on Pages. In
   **github.com/settings/pages → Verified domains**, add `montitaur.dev`; it
   gives you a `_github-pages-challenge-peter-trerotola` TXT record to add.
   Do this before step 5.

5. **Enable Pages with `docs/` as the source.**

   ```sh
   gh api -X POST repos/peter-trerotola/montitaur/pages \
     -f 'source[branch]=main' \
     -f 'source[path]=/docs'
   ```

   Then set the custom domain and force HTTPS:

   ```sh
   gh api -X PUT repos/peter-trerotola/montitaur/pages \
     -f cname=montitaur.dev \
     -F https_enforced=true
   ```

   Setting a custom domain through the API/UI commits a `docs/CNAME` file. **The
   docs agent owns `docs/`** — coordinate so that file isn't deleted by a later
   docs commit, or the domain detaches silently.

6. **Wait for the cert**, then check:

   ```sh
   curl -sSI https://montitaur.dev | head -1
   curl -sSI https://www.montitaur.dev | head -1
   ```

   Both should be 200 or a redirect to the apex. DNS propagation plus cert
   issuance is typically minutes but can be an hour.

- [ ] Domain registered, auto-renew and privacy on
- [ ] A/AAAA + www CNAME records in place
- [ ] Domain verified in GitHub settings
- [ ] Pages enabled from `main` + `/docs`
- [ ] `docs/CNAME` present and coordinated with the docs agent
- [ ] HTTPS enforced and `https://montitaur.dev` returns 200
- [ ] README links to https://montitaur.dev

Landing page content: keep it to the token math, the ten-second demo, the exit
code table, and install lines. `docs/index.md` with a Jekyll theme is enough; a
hand-written `docs/index.html` is also fine. Do not build a marketing site —
every launch post links to the repo anyway, and the domain's job is to be
memorable, not to convert.

---

## 6. Tag v1.0.0 and fire the release

Only once steps 1-4 are done. The tag is the trigger; an incomplete setup means
a failed release you have to delete and re-tag, which looks worse than waiting.

```sh
cd /Users/petros/code/montitaur
git switch main
git pull --ff-only
go test -race ./...            # last check

git tag -a v1.0.0 -m "montitaur v1.0.0"
git push origin v1.0.0
```

Watch it:

```sh
gh run watch --repo peter-trerotola/montitaur
gh release view v1.0.0 --repo peter-trerotola/montitaur
```

- [ ] Release workflow green
- [ ] Release has binaries for linux/darwin/windows on amd64 and arm64
- [ ] Checksums file attached
- [ ] `.deb` and `.rpm` assets attached — the README advertises both, so a
      missing one is a broken promise on the front page
- [ ] Formula pushed to `homebrew-montitaur`
- [ ] Manifest pushed to `scoop-montitaur`
- [ ] ghcr image pushed and made public

Then verify the install paths a stranger will actually use, each on a clean
machine or container:

```sh
go install github.com/peter-trerotola/montitaur/cmd/montitaur@latest && montitaur version
brew install peter-trerotola/montitaur/montitaur && montitaur version
docker run --rm ghcr.io/peter-trerotola/montitaur:1.0.0 version
```

**Do not post anything anywhere until all three of those succeed.** A broken
install line is the single most expensive launch mistake — it converts the
entire burst of attention into nothing.

If a release is broken, delete and re-tag rather than shipping a patch over it:

```sh
gh release delete v1.0.0 --repo peter-trerotola/montitaur --yes
git push origin :refs/tags/v1.0.0
git tag -d v1.0.0
# fix, then re-tag
```

---

## 7. Hand-off

Once this checklist is complete, launch-sequence.md takes over: registries
first, posts last, one channel per day.
