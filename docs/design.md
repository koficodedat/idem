# idem — design (v0)

> Same commit, same result, on any machine.

Status: **draft for review**. Decisions referenced as D-n are in the Trigger decisions log (to be copied into this
repo as `docs/decisions.md`). Anything marked **Proposed** is a choice this document makes that has not been
confirmed yet; comment on it.

## 1. What idem is

idem makes each developer's machine the CI for their own repos. Before a push leaves the machine, idem runs the
repo's gates inside a container image pinned by digest, records what produced the result, and posts a GitHub
commit status. A small verify step in GitHub Actions accepts that status only when it names exactly the commit's
tree and was posted by a trusted login. Expensive checks (e2e, audit, secrets) stop costing Actions minutes, and
the result is reproducible: anyone with the same commit and image can re-run it and compare.

It replaces the three drifted copies of `local-ci` in addo, duly and puhls (D-8), and Trigger uses it from day
one.

### Goals (v0)

1. One binary (`idem`, Go, D-12) driven by one config file (`.idem.yml`, D-14).
2. Gates run in an OCI image pinned by digest; arm64 and amd64 both accepted (D-11, D-16).
3. A pass record keyed by what produced it: tree, per-platform image digest, idem version.
4. A merge-unlocking commit status, posted only from a container run, accepted only from trusted logins (D-19).
5. A friendly CLI: `init`, live run view, `doctor` (D-13).
6. Feature parity with today's T1 in addo/duly/puhls, so those copies can be deleted.

### Non-goals (v0)

- Running `.github/workflows` files (D-14; that is nektos/act's job, and it cannot be reproducible).
- T2/T3 (e2e against preview/production). Very close follow-up as post-deploy jobs (D-18).
- Web UI (near-term roadmap, D-13), terminal dashboard (dropped), GitHub App (D-19).
- Building gate images locally (D-16). Apple's `container` runtime (D-15).
- Windows hosts, git submodules, git LFS. idem refuses clearly rather than half-working.

## 2. How a push flows

```
git push
  │
  ├─ .githooks/pre-push ─► idem hook pre-push
  │     1. select: branch pushes only; each must be HEAD (else refuse, say why)
  │     2. key = (tree, image platform digest, idem version)
  │        └─ pass record with this key exists? → reuse: run only live jobs
  │     3. export the commit (git archive) into a fresh container volume
  │     4. run jobs (DAG from `needs`), live view on the terminal
  │     5. all green → write pass record; any red → push aborted, log tail shown
  │
  ├─ git sends the refs
  │
  └─ .githooks/reference-transaction ─► idem hook posted   (never fails; exit 0)
        origin/<branch> updated to a sha with a pass record → post status `idem` = success
        then rerun any failed `pull_request` ci run on that sha

GitHub Actions (ci.yml, the required `ci` check)
  └─ uses: koficodedat/idem/verify@v0
        polls for the `idem` status (90 s), checks poster ∈ IDEM_TRUSTED, tree, image → pass/fail
```

The push itself is blocked while the gates run, as today. A run that fails or is interrupted never posts success.

## 3. The config file: `.idem.yml`

GitHub Actions vocabulary, strict subset (D-14). Unknown keys are an error, not a warning.

```yaml
version: 1
image: ghcr.io/koficodedat/duly-ci@sha256:3f1c…   # multi-arch index digest (D-16)

env:                       # the only environment the jobs see (plus the fixed set in §4.4)
  CI: "1"

jobs:
  install:
    network: true          # default false
    steps:
      - run: pnpm install --frozen-lockfile
  check:
    needs: [install]
    steps:
      - run: pnpm run check
  typecheck:
    needs: [install]
    steps:
      - run: pnpm run typecheck
  unit:
    needs: [install]
    steps:
      - run: pnpm test
  build:
    needs: [check, typecheck, unit]
    steps:
      - run: pnpm build
    outputs: [dist/]       # hashed into the pass record (§6.2)
  e2e:
    needs: [build]
    exclusive: e2e         # one at a time on this machine, across repos and worktrees
    timeout: 7m
    steps:
      - run: pnpm e2e
  audit:
    live: true             # runs on every push, even on reuse; outside the reproducibility claim
    network: true
    needs: [install]
    steps:
      - run: pnpm audit --audit-level high
  secrets:
    live: true
    uses: idem/secrets     # built-in: gitleaks over the pushed range (§4.6)

limits:
  run: 9m                  # whole run; default 10m
  job: 5m                  # default per job; a job's `timeout` overrides
```

Rules:

- `needs` forms a DAG; cycles and unknown names are config errors. Jobs whose needs are met run in parallel,
  up to `--parallel` (default: number of CPUs / 2, **Proposed**).
- A job fails at its first failing step; dependents are skipped; independent jobs still finish, so every
  failure is reported in one run (today's group B behaviour).
- Steps: `run` (a shell line, `sh -c` in the image) or `uses` (an idem built-in; v0 has only `idem/secrets`).
  Marketplace actions are not supported.
- `env` at top level, job or step level, as in Actions. No `${{ }}` expressions. No secrets: values are plain
  text committed to the repo.
- **Different from Actions, on purpose:** all jobs of a run share one workspace (the exported commit), so
  `install`'s `node_modules` is there for `check`. The docs say this in the first paragraph.

`idem init` drafts this file from the repo (package manager, `.nvmrc`, `package.json` scripts) and, if present,
from `.github/workflows/ci.yml`'s plain `run:` steps — a starting point, not a promise of identical behaviour.

## 4. Running jobs

### 4.1 Runtime

Any Docker-API runtime: Docker Desktop, OrbStack, Colima, Podman's compatible socket (D-15). idem shells out to
the `docker` CLI (honours `docker context`), rather than linking the Docker SDK: one code path, fewer
dependencies, and the user's existing context and credentials just work. `doctor` reports which runtime and
context are active.

### 4.2 Image resolution

The config pins a multi-arch **index** digest. At run time idem resolves the manifest for the host platform
(`linux/arm64` on Apple Silicon, `linux/amd64` elsewhere) and records that **platform digest**. An image without a
manifest for the host platform is an error naming the platforms it has. Images are pulled by digest only;
`image:` without `@sha256:` is a config error.

### 4.3 Workspace

The gates never touch the developer's checkout.

1. `git archive <sha>` is streamed into a fresh named volume (`idem-<repo>-<short sha>-<n>`).
2. Every job runs in its own container from the pinned image, with that volume at `/work`.
3. The volume is deleted after the run (kept with `--keep` for debugging).

Why: the checkout's `node_modules` holds macOS binaries that a Linux container must not overwrite; file sharing
from macOS into the VM is slow for many small files; and the developer can keep editing, switch branches or run
another push in another worktree while gates run. This also removes today's "HEAD moved during the run" abort
and the dirty-tree refusal for the run itself. **Proposed:** keep refusing a dirty tree anyway, because the push
would send the commit while the developer believes they pushed what is on screen.

Caches: a per-image named volume for the package store (pnpm store, npm cache), mounted at the paths the config
names (`cache: [/root/.local/share/pnpm/store]`, **Proposed** key). A cache only speeds up `--frozen-lockfile`
installs; it can't change what is installed.

### 4.4 Environment and network

- A container gets only the config's `env` plus a fixed set: `IDEM=1`, `CI=1`, `HOME=/root` (or the image's),
  `TZ=UTC`, `LANG=C.UTF-8`, `SOURCE_DATE_EPOCH=<commit time>`, `FORCE_COLOR=0`. No host variable crosses over:
  this is stronger than today's allowlist, and a compromised dependency finds no token, SSH agent or cloud
  credential to take.
- `network: false` (the default) runs the container with `--network none` (loopback still works, so a local
  `vite preview` + Playwright e2e is fine). Only jobs that must download (install, audit) opt in.
- No host sockets, no Docker socket, no privileged mode, read-only bind mounts only (the `.git` dir for
  `idem/secrets`).

### 4.5 Exclusive jobs and timeouts

- `exclusive: <name>` takes a machine-wide lock at `~/.local/state/idem/locks/<name>` (atomic create, holder PID,
  stale when the PID is gone) — today's duly e2e lock, generalised. The waiting job shows "waiting for e2e
  (duly @ 3f1c2ab, 40 s)".
- Per-job `timeout`, run-wide `limits.run`. On timeout, Ctrl-C or a closed terminal, idem stops every container it
  started (`docker kill`, then remove) and records nothing.

### 4.6 Live jobs and the secrets scan

`live: true` jobs depend on things that change without a commit (the advisory database, the pushed range,
downloads). They run on every push, also when the reproducible part is reused, and their results are listed in
the pass record separately from the reproducible key.

`idem/secrets` runs gitleaks from an image pinned inside idem's release, over `<remote sha>..<sha>` per pushed
branch (or `origin/<default>..<sha>` for a new branch or unknown remote sha), with the repo's `.git` mounted
read-only. Config: `with: { config: .gitleaks.toml }` optional.

### 4.7 Native mode

`idem run --native` runs the same jobs directly on the host, in the checkout, for speed while coding. It shares
the live view and logs, writes no pass record, and cannot post the status (D-11). It says so on its last line.

## 5. UX

```
$ git push
idem · duly @ 3f1c2ab · linux/arm64 · ghcr.io/koficodedat/duly-ci@sha256:9ab0…
  ✓ install      14.2s
  ✓ check         3.1s
  ✓ typecheck     6.8s
  ✓ unit         11.0s
  ✓ build         9.4s   dist/ sha256:51e2…
  ⠼ e2e          41.3s
  ✓ audit         4.0s   live
  ✓ secrets       1.2s   live
```

On failure: the failing job's last 40 log lines, the log path, and one line saying what to do next. In a
non-terminal (hooks without a TTY, pipes, CI) output is plain lines, no spinners or colour.

Commands (v0):

| Command | What it does |
|---|---|
| `idem init` | Detects the repo, writes `.idem.yml`, `.githooks/*`, the image workflow + `Dockerfile` (§8), and the verify step; prints what it wrote and the one manual step (set `IDEM_TRUSTED` if needed). Never overwrites without asking. |
| `idem run [--native] [--keep] [job…]` | Runs jobs on HEAD. Without job names and in container mode, a full pass also writes the pass record. |
| `idem attest [sha]` | Posts the status from an existing pass record (idempotent). |
| `idem status [sha]` | Shows the local record and the GitHub status for a commit. |
| `idem doctor` | Checks runtime, image reachability, `gh` login, hooks installed, `IDEM_TRUSTED`, platform; one fix per problem. |
| `idem image bump` | Resolves the latest image built for the default branch and updates the pinned digest in `.idem.yml`. |
| `idem hook <name>` | Entry points for the git hooks. |
| `idem verify` | The GitHub Actions side (§7.3). |

Exit codes: 0 pass, 1 gate failure, 2 usage/config/precondition error, 3 refused (record can't vouch for this
commit).

## 6. The pass record

### 6.1 Storage

`<git-common-dir>/idem/pass/<sha>.json` (shared by worktrees, never committed), written via temp file + rename.
Logs at `<git-common-dir>/idem/logs/<sha>/<job>.log`. A global index `~/.local/state/idem/repos.json` lists repos
idem has run in, for the web UI later.

### 6.2 Format

```json
{
  "version": 1,
  "sha": "3f1c2ab…",
  "tree": "a91e…",
  "image": { "index": "sha256:3f1c…", "platform": "linux/arm64", "digest": "sha256:9ab0…" },
  "idem": "0.1.0",
  "startedAt": "2026-12-02T18:04:11Z",
  "durationMs": 93120,
  "jobs": [{ "name": "build", "ms": 9400, "outputs": { "dist/": "sha256:51e2…" } }],
  "live": [{ "name": "audit", "ms": 4000, "ok": true }],
  "reusedFrom": "77de01c…"
}
```

`outputs` hashes are a content hash over the listed paths (sorted relative paths + file bytes + mode bits),
computed inside the container. They are how "same checksums on any machine" is checked: compare two records.
They are reported, not enforced, because idem can't make a project's build deterministic (D-11).

### 6.3 Reuse

Key = `(tree, image platform digest, idem version)`. A record for the same sha, or another sha with the same key,
is reused: only live jobs run. The record is trusted only if its file name matches its sha and that commit's real
tree equals the record's tree (today's `trustedRecords`).

**Proposed amendment to D-11 — drop the separate gate-config hash.** `.idem.yml` lives in the tree, so the tree
hash already covers it. What the tree does not cover is idem's own version (it changes how jobs run) and the
resolved platform digest; those are in the key instead.

## 7. Status, verify and trust

### 7.1 Status

Context `idem` (one per repo; `strict` required checks keep working because the verify step, not the status, is
the required check). Description, version 1, ≤ 140 characters:

```
success: idem/1 tree=<40 hex> img=<12 hex> v=0.1.0 93s[ reused=<7 hex>]
failure: idem/1 tree=<40 hex> failed: e2e,audit
```

`img` is the first 12 hex characters of the platform digest; the full digest is in the pass record and the
status `target_url` is left empty in v0 (**Proposed**: point it at the web UI later).

Posted with the user's GitHub token (from `GH_TOKEN`, else `gh auth token`). Only `idem attest`/the hook post,
and only from a container-mode pass record.

### 7.2 After posting

Rerun failed `pull_request` runs of the workflow containing the verify step on that sha. Never rerun a `push`
run (it may deploy); name it with the exact `gh run rerun` command instead (today's behaviour).

### 7.3 Verify (GitHub Actions)

Shipped as a composite action in this repo, `koficodedat/idem/verify@v0`, which downloads the pinned idem release
binary, checks its SHA-256 against the value in the action, and runs `idem verify`. Inputs via `env` only.

```yaml
- uses: koficodedat/idem/verify@v0
  env:
    GH_TOKEN: ${{ github.token }}
    IDEM_TRUSTED: ${{ vars.IDEM_TRUSTED }}
```

It passes when the newest `idem` status on the commit:

1. was posted by a login in `IDEM_TRUSTED` (comma-separated; unset → the repo owner, D-19);
2. names the commit's real tree;
3. names an image platform digest that belongs to the index pinned in `.idem.yml` at that commit (registry API,
   `packages: read`), and
4. is `success`.

On `main` it also accepts the status on the head of the PR merged as this commit when that head names main's new
tree (squash merge of an up-to-date branch). It polls for 90 s, then fails with the one command that fixes it.
The decision logic is a pure function ported with its tests from duly's `decide.ts`.

### 7.4 What the trust model does and does not give

The status is a claim by a trusted person's machine, not a proof. The recorded tree, image and idem version let
anyone re-run the commit and compare results and output hashes; they do not stop a trusted login from posting a
false pass. Requiring the posting login to be in a repo variable means a PR can't make its own author trusted.

## 8. Gate images

`idem init` writes `.idem/Dockerfile` (base `node:<.nvmrc>-bookworm` pinned by digest, pnpm via corepack at the
`packageManager` version, Playwright browsers at the lockfile's version, gitleaks not needed — it's built in) and
`.github/workflows/idem-image.yml`, which builds `linux/amd64,linux/arm64` with buildx and pushes to
`ghcr.io/<owner>/<repo>-ci` when the Dockerfile, lockfile or `.nvmrc` change on the default branch. The workflow
prints the index digest; `idem image bump` writes it into `.idem.yml` in a normal PR.

Cost: public GHCR images are free; private repos' images count against the account's package storage. Builds use
Actions minutes only when the image inputs change.

## 9. Implementation

- Go (latest stable), module `github.com/koficodedat/idem`. A move to the Tuulbelt org later changes the module
  path; for a CLI that means a new `go install` path and tap, handled with a release note. No vanity domain in v0
  (paid resource).
- Dependencies, kept few: `spf13/cobra` (commands, help), `charmbracelet/lipgloss` + `bubbles/spinner` (live view),
  `gopkg.in/yaml.v3` with strict decoding. Docker and git via their CLIs; GitHub via `net/http`.
- Layout: `cmd/idem`, `internal/{config,plan,runner,docker,git,record,status,verify,github,ui,lock}`. Pure logic
  (`plan`, `record`, `status`, `verify.Decide`) has no I/O and carries most tests.
- Releases: GoReleaser on tag → GitHub Releases (darwin/linux × arm64/amd64), checksums, Homebrew tap
  `koficodedat/tap/idem` (D-17).

## 10. Testing

- **Unit, table-driven:** config parsing and errors, DAG planning, reuse key, status format/parse, the verify
  decision, push selection and secrets ranges, lock staleness. The TypeScript tests in addo/duly are the
  behavioural spec: every case there gets a Go counterpart.
- **Integration (`go test -tags docker`):** a temp git repo, a tiny public image (busybox pinned by digest), real
  hooks, and an `httptest` fake of the GitHub API; covers push → run → record → post → verify, reuse, timeout,
  Ctrl-C cleanup, `--network none`.
- **CI for idem itself:** idem dogfoods idem once v0 can (bootstrap: plain Actions until then).

## 11. Migration of addo, duly, puhls

One PR per repo, branched from `main`, open PRs untouched (D-8: addo #27, #31):

1. Add `.idem.yml` reproducing today's T1 jobs (duly: install → check/typecheck/unit → build → e2e, audit,
   secrets; addo adds `sim`; puhls the same set as duly).
2. Add `.idem/Dockerfile` + `idem-image.yml`; merge the image first, then pin its digest.
3. Replace `node scripts/local-ci/verify.ts` in `ci.yml` with `koficodedat/idem/verify@v0`; the quick Linux
   checks already in `ci.yml` stay as they are.
4. Replace `.githooks/*` with idem's; delete `scripts/local-ci/` (and puhls' `scripts/local-ci.ts`) and the
   `local-ci` package scripts; update RUNBOOK "Local CI".
5. The status context changes from `<repo>/local-ci` to `idem`; the required check (`ci`) does not change, so
   the ruleset needs no edit.
6. Run on this Mac, merge only on green CI.

`audit-ignore.json` becomes `with:`-style config on the audit job: **Proposed** `pnpm audit --ignore` ids listed in
`.idem.yml`, still requiring the repo's approval record.

## 12. Roadmap after v0

1. **Post-deploy jobs (T2/T3)** — very close follow-up (D-18): `on: deployed` jobs that wait for a URL and a
   condition, then run against it.
2. **Local web UI** — near-term (D-13): `idem ui` on localhost, run history across repos, logs, outputs, re-run.
3. Scale with the machine: smarter parallelism and resource limits.
4. More built-ins (`uses: idem/…`) only when a repo needs one.

## 13. Open questions

- **License:** MIT or Apache-2.0? (Apache adds a patent grant; both are standard for Go CLIs.)
- **Proposed amendment to D-11:** drop the separate config hash (§6.3).
- **Default parallelism** (§3): CPUs / 2 is a guess; measure on the three repos.
- **Dirty tree** (§4.3): keep refusing even though gates no longer read the checkout?
