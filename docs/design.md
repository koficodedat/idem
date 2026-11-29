# idem — design (v0)

> Same commit, same result, on any machine.

Status: **draft for review, revision 2** (after CodeRabbit's review and an independent review pass; see
§14). Decisions referenced as D-n are in the Trigger decisions log (to be copied into this repo as
`docs/decisions.md`). Anything marked **Proposed** is a choice this document makes that has not been confirmed
yet; comment on it.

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
4. A merge-unlocking commit status, posted by idem only for container-mode runs, accepted only from trusted
   logins (D-19). §7.4 says what this does and does not guarantee.
5. A friendly CLI: `init`, live run view, `doctor` (D-13).
6. Parity with today's T1 in addo/duly/puhls, so those T1 copies can be deleted.

### Non-goals (v0)

- Running `.github/workflows` files (D-14; that is nektos/act's job, and it cannot be reproducible).
- T2/T3 (e2e against preview/production). Very close follow-up as post-deploy jobs (D-18); until then each
  repo keeps its own T2/T3 scripts (§11).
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
  │        └─ trusted pass record with this key? → reuse: run live jobs + the jobs they need (§6.3)
  │     3. export the commit's tree into a fresh container volume (§4.3)
  │     4. run jobs (DAG from `needs`; live jobs last), live view on the terminal
  │     5. write a run record; all green → also a pass record; any red → push aborted, log tail shown
  │
  ├─ git sends the refs
  │
  └─ .githooks/reference-transaction ─► idem hook posted   (never fails; exit 0)
        refs/remotes/<remote>/<branch> updated to a sha that may be attested (§6.4)
        → post status `idem` = success to the GitHub repo of <remote>'s URL
        then rerun any failed `pull_request` ci run on that sha

GitHub Actions (ci.yml, the required `ci` check)
  └─ uses: koficodedat/idem/verify@<commit sha>
        polls for the `idem` status (default 4 min), checks poster ∈ trusted, tree, platform, version
```

The push itself is blocked while the gates run, as today. A run that fails or is interrupted never posts success.

**Remotes.** Any named remote whose URL is a `github.com` repo gets a status, posted to that repo. A push to a
non-GitHub remote, or to a bare URL (`git push https://…`, which updates no remote-tracking ref, so the
reference-transaction hook never fires), still runs the gates, and the pre-push output ends with
"no status posted: run `idem attest` after the push". `idem doctor` lists the remotes and which ones get a status.

**Hooks stay safe** (today's `hooks.test.ts` guarantees, kept as tests): if `idem` is not on `PATH`, pre-push
refuses with the install command and reference-transaction exits 0 silently, so ordinary git never breaks; an
inherited `GIT_DIR`/`GIT_WORK_TREE` (git sets these for hooks in linked worktrees) is resolved, never passed on.

## 3. The config file: `.idem.yml`

GitHub Actions vocabulary, strict subset (D-14). Unknown keys are an error, not a warning.

```yaml
version: 1
idem: ">=0.1.0 <0.2.0"          # idem versions allowed for this repo (§6.3, §7.3)

image:                          # written by `idem image bump`, never by hand (§8)
  ref: ghcr.io/koficodedat/duly-ci
  index: sha256:3f1c…
  platforms:
    linux/arm64: sha256:9ab0…
    linux/amd64: sha256:c47d…

env:                            # the jobs' whole environment, besides IDEM=1 and HOME (§4.4)
  CI: "1"
  TZ: America/Chicago           # `init` writes the host's values; what the tests were written against
  LANG: en_US.UTF-8

jobs:
  install:
    network: true               # default false
    cache: [/root/.local/share/pnpm/store]   # only network jobs may mount a cache (§4.3)
    steps:
      - run: pnpm install --frozen-lockfile
  check:
    needs: [install]
    steps:
      - run: pnpm run check
  typecheck:
    needs: [check]
    steps:
      - run: pnpm run typecheck
  unit:
    needs: [typecheck]
    steps:
      - run: pnpm test
  build:
    needs: [unit]
    steps:
      - run: pnpm build
  e2e:
    needs: [build]
    exclusive: e2e              # one at a time on this machine, across repos and worktrees (§4.5)
    timeout: 7m
    shm: 1g                     # /dev/shm for Chromium (§4.4); default 1g
    artifacts: [test-results/, playwright-report/]   # copied out after the job (§4.3)
    steps:
      - run: pnpm exec playwright test
  audit:
    live: true                  # every push, even on reuse; outside the reproducibility claim
    network: true
    needs: [install]
    steps:
      - run: pnpm audit --audit-level high
  secrets:
    live: true
    uses: idem/secrets          # built-in: gitleaks over the pushed range (§4.6)

limits:
  run: 9m                       # whole run, excluding the image pull; default 9m
  job: 5m                       # default per job; a job's `timeout` overrides
```

Rules:

- `needs` forms a DAG; cycles and unknown names are config errors. Non-live jobs whose needs are met run in
  parallel, up to `--parallel` (default 2, **Proposed**, to be measured on the three repos). `init` writes
  today's order: install → check → typecheck → unit → build in sequence, then e2e.
- **Live jobs run after every non-live job has finished**, each alone. They are quick (seconds) and some write to
  the workspace (`pnpm audit --ignore` rewrites `pnpm-workspace.yaml`), so they must not interleave with the
  reproducible jobs.
- A live job may `need` non-live jobs (audit needs install). On reuse those needed jobs run again so the live
  job has its inputs (§6.3). A non-live job may not need a live one (config error): the reproducible result must
  not depend on inputs that change without a commit.
- A job fails at its first failing step; dependents are skipped; independent jobs still finish, so every
  failure is reported in one run (today's group B behaviour).
- Steps: `run` (a shell line, `sh -c` in the image) or `uses` (an idem built-in; v0 has only `idem/secrets`).
  Marketplace actions are not supported.
- `env` at top level, job or step level, as in Actions. No `${{ }}` expressions. No secrets: values are plain
  text committed to the repo.
- **Different from Actions, on purpose:** all jobs of a run share one workspace (the exported tree), so
  `install`'s `node_modules` is there for `check`. Jobs that run in parallel can see each other's writes; the
  config author orders jobs that write the same paths. The docs say this in the first paragraph.

`idem init` drafts this file from the repo (package manager, `.nvmrc`, `package.json` scripts) and, if present,
from `.github/workflows/ci.yml`'s plain `run:` steps — a starting point, not a promise of identical behaviour.

## 4. Running jobs

### 4.1 Runtime

Any Docker-API runtime: Docker Desktop, OrbStack, Colima, Podman's compatible socket (D-15). idem shells out to
the `docker` CLI (honours `docker context`), rather than linking the Docker SDK: one code path, fewer
dependencies, and the user's existing context and credentials just work. `doctor` reports which runtime and
context are active.

### 4.2 Image resolution and pull

`.idem.yml` lists the index digest and one digest per platform (written by `idem image bump`, which reads the
index once). idem runs the digest for the host platform (`linux/arm64` on Apple Silicon, `linux/amd64`
elsewhere) and records it. A host platform not listed is an error naming the platforms that are. Pulls are by
digest only.

The pull happens before the run clock starts and shows its own progress line; a first pull of a multi-GB image
does not eat the 9-minute cap. `idem image pull` (also offered by `doctor`) pre-pulls.

### 4.3 Workspace

The gates never touch the developer's checkout.

1. The commit's tree is streamed into a fresh named volume as a tar idem writes itself from
   `git ls-tree -r -z` + `git cat-file --batch` (file modes and symlinks kept). Not `git archive`: it honours
   `.gitattributes` `export-ignore` (committed tests could vanish) and `export-subst` (content would depend on the
   commit, not the tree). The workspace is exactly the tree. Gitlinks (submodules) are refused (non-goal).
2. Every job runs in its own container from the pinned image, with that volume at `/work`.
3. After each job, its `artifacts:` paths are copied out (`docker cp`) to `<git-common-dir>/idem/logs/<sha>/<run>/`
   — Playwright traces and reports survive the volume.
4. The volume is deleted after the run (kept with `--keep` for debugging).

Every container and volume carries the labels `idem.run=<run id>` and `idem.pid=<idem's pid>`. At startup idem
removes labelled containers and volumes whose pid is gone. This covers an idem killed outright (an agent's tool
timeout sends SIGKILL; containers are not idem's child processes and would otherwise keep running).

Why a volume: the checkout's `node_modules` holds macOS binaries that a Linux container must not overwrite; file
sharing from macOS into the VM is slow for many small files; and the developer can keep editing, switch branches
or push from another worktree while gates run. This also removes today's "HEAD moved during the run" abort.

**Dirty trees** are no longer refused, because the gates read only the commit. Instead every run prints, when
true, "testing commit 3f1c2ab; 3 uncommitted files are not included", so nobody believes they tested edits on
screen. (`--native` tests the working tree, edits included, and says so.)

**Caches:** a named volume per (image platform digest, cache path), mounted only into network jobs (install).
It is a speed-up, not an input: pnpm checks package integrity against the lockfile's hashes when it installs.
It is still writable state shared between runs of different branches, so `idem cache clear` exists, and the
security note in §7.4 covers it.

### 4.4 Environment and network

- A container gets only the config's `env` plus `IDEM=1` and `HOME` (the image's). No host variable crosses
  over: a compromised dependency finds no token, SSH agent or cloud credential to take. idem passes every proxy
  variable explicitly (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and lower-case forms), empty unless the config sets
  them, because the docker CLI otherwise injects the proxies from `~/.docker/config.json`. A proxy URL with
  credentials in it is refused, as today. A private CA is a config entry (`ca: <host path>`), mounted read-only
  and exposed as `NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`.
- Nothing commit-specific (sha, commit time, branch) is passed, and `.git` is not in the workspace: jobs see only
  the tree, which is what makes reuse by tree sound (§6.3). Consequence: a build that stamps the commit sha (duly's
  `vite.config.ts`) stamps its fallback in idem runs; deployed builds still get the sha from Actions. A repo that
  wants `SOURCE_DATE_EPOCH` sets a constant in `.idem.yml`.
- `TZ`, `LANG`, `CI` are not forced by idem; they are ordinary config `env`, written by `init` with the values the
  tests were written against (the host's TZ, `en_US.UTF-8`; `C.UTF-8` makes Node's ICU fall back to POSIX number
  formatting). Migration notes list what changes for each repo (`CI=1` switches Playwright's reporter and
  `forbidOnly`).
- `network: false` (the default) runs the container with `--network none` (loopback still works, so a local
  `vite preview` + Playwright e2e is fine). Only jobs that must download (install, audit) opt in.
- `shm:` sets `--shm-size` (default `1g`): Docker's 64 MB default crashes Chromium under parallel workers.
- No host sockets, no Docker socket, no privileged mode, no `--ipc=host`; bind mounts are read-only and limited
  to `idem/secrets` (§4.6) and `ca:`.

### 4.5 Exclusive jobs and timeouts

- `exclusive: <name>` takes a machine-wide lock at `~/.local/state/idem/locks/<name>` — today's duly e2e lock
  (atomic hard-link create, holder record), generalised. A lock is stale only when its holder pid is gone **and**
  no running container carries its run label. The waiting job shows "waiting for e2e (duly @ 3f1c2ab, 40 s)".
- `--native` runs take the same locks, so a native e2e and a container e2e never overlap. `idem run e2e --native`
  replaces the habit of running `pnpm e2e` by hand on the host.
- Per-job `timeout`, run-wide `limits.run`. On timeout, Ctrl-C or a closed terminal, idem kills and removes
  every container it started and records the run as failed (never a pass).

### 4.6 Live jobs and the secrets scan

`live: true` jobs depend on things that change without a commit (the advisory database, the pushed range,
downloads). They run on every push, also when the reproducible part is reused; their results go in the run record
(§6.4), not in the reproducible key.

`idem/secrets` runs gitleaks from an image pinned inside idem's release, over `<remote sha>..<sha>` per pushed
branch (or `<remote>/<default branch>..<sha>` for a new branch or a remote sha this clone lacks). It mounts the
repo's git common dir, and for a linked worktree its per-worktree git dir too, read-only at their host absolute
paths, sets `GIT_DIR` and passes `-c safe.directory=*`, so worktrees and uid differences work. Optional
`with: { config: .gitleaks.toml }`.

### 4.7 Native mode

`idem run --native` runs the same jobs directly on the host, in the checkout, for speed while coding. It shares
the live view, logs and locks, writes a run record marked native, never a pass record, and cannot post the status
(D-11). It says so on its last line.

## 5. UX

```
$ git push
idem 0.1.0 · duly @ 3f1c2ab · linux/arm64 · duly-ci@sha256:9ab0…
  ✓ install      14.2s
  ✓ check         3.1s
  ✓ typecheck     6.8s
  ✓ unit         11.0s
  ✓ build         9.4s
  ⠼ e2e          41.3s
  · audit                live, after the rest
  · secrets              live, after the rest
```

On failure: the failing job's last 40 log lines, the log and artifacts paths, and one line saying what to do
next. In a non-terminal (hooks without a TTY, pipes, CI) output is plain lines, no spinners or colour.

Commands (v0):

| Command | What it does |
|---|---|
| `idem init` | Detects the repo, writes `.idem.yml`, `.githooks/*`, the image workflow + `Dockerfile` (§8), and the verify step; prints what it wrote and the repo settings to add by hand (§7.4). Never overwrites without asking. Changes no GitHub settings. |
| `idem run [--native] [--keep] [job…]` | Runs jobs on HEAD. A full container-mode run writes a run record and, if green, a pass record. If HEAD is already on a GitHub remote, it posts the status — success or failure — and reruns a failed `pull_request` ci run (today's `pnpm local-ci`). |
| `idem attest [sha]` | Posts success from records, if §6.4 allows (idempotent). |
| `idem status [sha]` | Shows the local records and the GitHub status for a commit. |
| `idem doctor [--pull]` | Checks runtime, image pulled, `gh` login and scopes, hooks, trusted posters, ruleset settings, remotes, platform, idem version against `.idem.yml`; one fix per problem. |
| `idem image bump` | Reads the image built for the current image inputs (§8) and writes its index and platform digests into `.idem.yml`. |
| `idem image pull` · `idem cache clear` | Pre-pull the image · drop the cache volumes. |
| `idem hook <name>` | Entry points for the git hooks. |
| `idem verify` | The GitHub Actions side (§7.3). |

Exit codes: 0 pass, 1 gate failure, 2 usage/config/precondition error, 3 refused (records can't vouch for this
commit). An idem outside the `.idem.yml` `idem:` range refuses with exit 2 and the upgrade command.

## 6. Records

### 6.1 Storage

Under `<git-common-dir>/idem/` (shared by worktrees, never committed), each written via temp file + rename:
`pass/<sha>.json`, `runs/<sha>/<run id>.json`, `logs/<sha>/<run id>/`. Old runs and logs are pruned after 30 days
(**Proposed**).

### 6.2 Pass record

```json
{
  "version": 1,
  "sha": "3f1c2ab…",
  "tree": "a91e…",
  "image": { "index": "sha256:3f1c…", "platform": "linux/arm64", "digest": "sha256:9ab0…" },
  "idem": "0.1.0",
  "startedAt": "2026-12-02T18:04:11Z",
  "durationMs": 93120,
  "jobs": [{ "name": "build", "ms": 9400 }],
  "reusedFrom": "77de01c…"
}
```

### 6.3 Reuse

Key = `(tree, image platform digest, idem version)`. Jobs receive only the tree (§4.3, §4.4), so two commits with
the same key give the jobs identical inputs. A record for the same sha, or another sha with the same key, is
reused: the workspace is still exported, then only live jobs and the jobs they `need` run (§3). The record is
trusted only if its file name matches its sha and that commit's real tree equals the record's tree (today's
`trustedRecords`). The `idem:` range in `.idem.yml` keeps everyone on a repo on compatible versions, so reuse and
verify see the same version set.

**Amendment to D-11 (Proposed): drop the separate gate-config hash.** `.idem.yml` lives in the tree, so the tree
hash already covers it. What the tree does not cover is idem's own version and the resolved platform digest; those
are in the key instead.

### 6.4 Run records and what may be attested

Every run (pass or fail, full or reuse, container or native) writes a run record with its mode, outcome,
live-job results and time. The hook and `idem attest <sha>` post success only when:

1. the **latest** container-mode run for that sha passed — a later failed audit or secrets scan blocks
   attestation even though an older pass record exists;
2. its live jobs finished less than 24 h ago (**Proposed** window); and
3. a trusted pass record covers the key.

Otherwise attest refuses (exit 3) and says to run `idem run`.

## 7. Status, verify and trust

### 7.1 Status

Context `idem`. Description, version 1, ≤ 140 characters:

```
success: idem/1 tree=<40 hex> img=linux/arm64 v=0.1.0 93s[ reused=<7 hex>]
failure: idem/1 tree=<40 hex> failed: e2e,audit
```

`img` names the platform; its digest is the one `.idem.yml` lists for it at that commit, and the full digest is in
the pass record. Success is posted by the hook or `idem attest`; failure only by `idem run` on a sha already on
GitHub (§5). Posted with the user's GitHub token (`GH_TOKEN`, else `gh auth token`).

### 7.2 After posting

Rerun failed `pull_request` runs of the workflow containing the verify step on that sha. Never rerun a `push`
run (it may deploy); name it with the exact `gh run rerun` command instead (today's behaviour).

### 7.3 Verify (GitHub Actions)

A composite action in this repo, pinned by commit sha like every other action in these repos
(`koficodedat/idem/verify@<sha> # v0.1.0`). It downloads the matching idem release binary, checks its SHA-256
against the value in the action, and runs `idem verify`. Inputs via `env` only.

```yaml
permissions:
  contents: read
  statuses: read
  pull-requests: read          # main: find the PR merged as this commit
steps:
  - uses: actions/checkout@<sha>
  - uses: koficodedat/idem/verify@<sha>   # v0.1.0
    env:
      GH_TOKEN: ${{ github.token }}
      IDEM_TRUSTED: ${{ vars.IDEM_TRUSTED }}
```

"The commit" is the PR head (`github.event.pull_request.head.sha`) on `pull_request` runs, never GitHub's
synthetic merge commit: the status is posted on the head, and a head status can't vouch for a merge result it
never ran. What reaches `main` is covered by the ruleset's "require branches to be up to date" (squash-merging an
up-to-date head keeps its tree) plus the `main` route below; `idem doctor` warns when that option is off.

It passes when the newest `idem` status on the commit:

1. was posted by a trusted login: `IDEM_TRUSTED` (comma-separated). Unset: the repo owner if the owner is a
   user; on an org-owned repo, unset fails with "set IDEM_TRUSTED" (an org never posts statuses);
2. names the commit's real tree;
3. names a platform listed under `image.platforms` in `.idem.yml` at that commit;
4. names an idem version inside that commit's `idem:` range; and
5. is `success`.

No registry call: verify never depends on GHCR being up or on old images being kept. On `main` it also accepts the
status on the head of the PR merged as this commit when that head names main's new tree. It polls for 4 min by
default (`IDEM_WAIT`; puhls needed this long, the status lands shortly after the push), then fails with the one
command that fixes it. The decision logic is a pure function ported with its tests from duly's `decide.ts`.

### 7.4 What the trust model does and does not give

The status is a claim by a trusted person's machine, not a proof. The recorded tree, image and idem version let
anyone re-run the commit and compare; they do not stop a trusted login from posting a false pass.

"Posted only for container-mode runs" is idem's own behaviour, not an enforcement: records are files in `.git`,
and any process running as the user (a dependency's install script run on the host, outside idem) could write
one, just as it could call `gh` with the user's token directly. Containers reduce that exposure for the gates
themselves; they do not make the host trustworthy. The shared install cache (§4.3) is writable by install jobs of
any branch the user runs; `idem cache clear` resets it.

Requiring the posting login to be in a repo variable means a PR can't make its own author trusted. But the verify
step runs from the PR's own `ci.yml`, so a PR can delete it and `ci` would still pass. Controls a PR branch can't
change, in layers:

1. **Ruleset requires the `idem` status context itself**, next to `ci`. Posting a commit status needs write
   access, so fork PRs and outside contributors can't satisfy it; deleting the verify step no longer helps them.
2. **Ruleset + CODEOWNERS:** changes under `.github/workflows/` and `.idem.yml` require a code-owner review.
3. Residual: a collaborator with write access who is not trusted could both post an `idem` status and edit
   `ci.yml`; layer 2 catches the edit. On a solo repo (addo, duly, puhls today) every writer is trusted, so this
   reduces to "the owner can bypass their own CI", which no tool prevents.

`idem init` prints these settings; `idem doctor` checks them. idem changes no repo settings itself.

## 8. Gate images

`idem init` writes `.idem/Dockerfile` (base `node:<.nvmrc>-bookworm` pinned by digest, pnpm via corepack at the
`packageManager` version, the Playwright browsers and OS packages for the repo's Playwright version) and
`.github/workflows/idem-image.yml`.

**Image inputs** are only what the Dockerfile uses: the Dockerfile, `.nvmrc`, `packageManager` and the Playwright
version from the lockfile. The workflow computes a hash of those, and builds `linux/amd64,linux/arm64` with buildx
only when no image tagged with that hash exists in `ghcr.io/<owner>/<repo>-ci`. Ordinary dependency bumps don't
rebuild.

**A PR that changes image inputs** (a Playwright or Node bump) can't wait for main: the workflow also runs on
same-repo PRs, builds the image for the PR's inputs, and pushes it under its input-hash tag. `idem image bump` on
the PR branch pins it, and the PR's own push runs on it. Merging keeps the pin; main never rebuilds the same
inputs. Fork PRs can't push images: a maintainer runs the workflow on a branch. Pinned digests must not be
deleted from GHCR (`idem doctor` warns if a pinned digest is gone).

Cost: public GHCR images are free; private repos' images count against the account's package storage. Builds use
Actions minutes only when image inputs change. arm64 is built under QEMU emulation unless an arm64 runner is
available; that is slow (minutes, not seconds) but rare. Free arm64 runners for public repos are to be checked
before implementation.

## 9. Implementation

- Go (latest stable), module `github.com/koficodedat/idem`. A move to the Tuulbelt org later changes the module
  path; for a CLI that means a new `go install` path and tap, handled with a release note. No vanity domain in v0
  (paid resource).
- Dependencies, kept few: `spf13/cobra` (commands, help), `charmbracelet/lipgloss` + `bubbles/spinner` (live view),
  `gopkg.in/yaml.v3` with strict decoding. Docker and git via their CLIs; GitHub via `net/http`.
- Layout: `cmd/idem`, `internal/{config,plan,runner,docker,git,tarball,record,status,verify,github,ui,lock}`. Pure
  logic (`plan`, `record`, `status`, `verify.Decide`, attest rules) has no I/O and carries most tests.
- Releases: GoReleaser on tag → GitHub Releases (darwin/linux × arm64/amd64), checksums, Homebrew tap
  `koficodedat/tap/idem` (D-17).

## 10. Testing

- **Unit, table-driven:** config parsing and errors, DAG planning and live-last ordering, reuse key, attest rules,
  status format/parse, the verify decision, push selection and secrets ranges, lock staleness, the tree tar
  (modes, symlinks, export-ignore ignored). Every case in addo/duly's TypeScript tests gets a Go counterpart.
- **Integration (`go test -tags docker`):** a temp git repo and worktree, a tiny public image pinned by digest,
  real hooks, and an `httptest` fake of the GitHub API; covers push → run → record → post → verify, reuse with a
  live job's needs, a failed later audit blocking attest, timeout, Ctrl-C and SIGKILL cleanup (orphan reaping),
  `--network none`, proxy variables not leaking, hooks with idem missing.
- **CI for idem itself:** idem dogfoods idem once v0 can (bootstrap: plain Actions until then).

## 11. Migration of addo, duly, puhls

One PR per repo, branched from `main`, open PRs untouched (D-8: addo #27, #31):

1. Add `.idem/Dockerfile` + `idem-image.yml` (the image builds on that PR, §8); pin it with `idem image bump`.
2. Add `.idem.yml` reproducing today's T1: install → check → typecheck → unit → build → e2e, then audit and
   secrets; addo adds `sim` and its webkit project. The e2e job calls Playwright directly: duly's `pnpm e2e` is
   `scripts/local-ci/e2e.ts` (lock, port, process groups), which needs `.git` and is replaced by idem's lock and
   the container.
3. Replace the verify step in `ci.yml` with idem's action and its permissions; the quick Linux checks already in
   `ci.yml` stay as they are.
4. Replace `.githooks/*` with idem's. Delete only the T1 code: `scripts/local-ci/` files used by T1 (puhls:
   `scripts/local-ci.ts`). **Keep `tiers.ts` and what it imports** (T2/T3, `pnpm local-ci pr|release`, the
   `<repo>/preview` and `<repo>/production` statuses) until the post-deploy jobs replace them. Point `pnpm e2e`
   at `idem run e2e --native`. Update RUNBOOK "Local CI".
5. Status context changes from `<repo>/local-ci` to `idem`. Ruleset: add the `idem` context as required next to
   `ci` (§7.4); the owner makes this change by hand.
6. Expected behaviour changes, triaged in each PR: e2e now runs on Linux Chromium and Linux WebKit (addo's
   `webkit-ipad` project passes on macOS WebKit today; Linux WebKit may differ), `CI=1` reporter/`forbidOnly`,
   the build stamps no sha, TZ/locale now explicit.
7. Run on this Mac, merge only on green CI.

`audit-ignore.json` moves into the audit job's command (`--ignore <ghsa>`), still requiring the repo's approval
record; the job no longer needs to restore `pnpm-workspace.yaml` because the workspace is thrown away.

## 12. Roadmap after v0

1. **Post-deploy jobs (T2/T3)** — very close follow-up (D-18): jobs that wait for a deploy and a URL, then run
   against it; replaces `tiers.ts` in the three repos.
2. **Local web UI** — near-term (D-13): `idem ui` on localhost, run history across repos, logs, artifacts, re-run.
   Adds the cross-repo index it needs.
3. **Output checksums:** `outputs:` paths hashed into the pass record so two machines can compare build outputs
   (the "same checksums" check, D-11). Deferred from v0: no repo needs it to replace local-ci, and it is only
   informative.
4. Scale with the machine: measured parallelism and resource limits.
5. More built-ins (`uses: idem/…`) only when a repo needs one.

## 13. Open questions

- **License:** MIT or Apache-2.0? (Apache adds a patent grant; both are standard for Go CLIs.)
- **Amendment to D-11:** drop the separate config hash (§6.3).
- **Proposed defaults to confirm:** parallelism 2, attest window 24 h, run/log retention 30 days.
- Free arm64 Actions runners for public repos (affects image build time, §8): check before implementing.

## 14. Review log

Revision 2 addressed every finding below; items marked *declined* were not adopted, with the reason.

| Source | Finding | Change |
|---|---|---|
| CodeRabbit | Pushes to non-origin remotes get no status | §2 Remotes |
| CodeRabbit | `git archive` drops `export-ignore` files, substitutes `export-subst` | §4.3: idem writes the tar from the tree |
| CodeRabbit | Attest could post from a stale pass after a later failed live job | §6.4 run records |
| CodeRabbit | Live jobs' `needs` on reuse undefined | §3, §6.3 |
| CodeRabbit | `SOURCE_DATE_EPOCH` from commit time breaks reuse by tree | §4.4: nothing commit-specific reaches jobs |
| CodeRabbit | PR runs use the merge commit | §7.3: verifies the PR head; up-to-date ruleset covers main |
| CodeRabbit | A PR can delete the verify step | §7.4 layered controls |
| Review pass 1 | PR needing a new image can't pass | §8 PR image builds |
| Review pass 1 | Migration broke `pnpm e2e` and T2/T3 | §11 keeps `tiers.ts`, e2e calls Playwright |
| Review pass 1 | SIGKILLed idem leaves containers; lock goes stale | §4.3 labels + reaping, §4.5 |
| Review pass 1 | Chromium `/dev/shm`; Linux WebKit differs | §4.4 `shm`, §11 step 6 |
| Review pass 1 | "Container-only posting" overstated | Goal 4, §7.4 |
| Review pass 1 | Cache claim overstated | §4.3, §7.4 |
| Review pass 1 | Docker CLI injects host proxies; proxy/CA support lost | §4.4 |
| Review pass 1 | `.git` mount breaks in worktrees | §4.6 |
| Review pass 1 | Playwright artifacts deleted with the volume | §4.3 `artifacts` |
| Review pass 1 | Parallel jobs race on the workspace | §3 live jobs last, default parallelism 2 |
| Review pass 1 | idem version not pinned per repo | §3 `idem:`, §7.3 |
| Review pass 1 | Manual run no longer posts failure | §5 `idem run`, §7.1 |
| Review pass 1 | Image rebuilt on every lockfile change | §8 image inputs hash |
| Review pass 1 | Owner fallback fails for org repos | §7.3 |
| Review pass 1 | Build gets no sha | §4.4 *declined*: a sha input would break reuse by tree; documented instead |
| Review pass 1 | Forced `LANG=C.UTF-8`/`TZ=UTC`/`CI` change test behaviour | §4.4: explicit config, written by `init` |
| Review pass 1 | Dirty tree silently ignored | §4.3 warning line |
| Review pass 1 | 10 min cap equals agents' timeout; pull time | §3 9 min, §4.2 |
| Review pass 1 | Mutable `@v0`, permissions, private GHCR, hook guarantees, 90 s wait | §7.3, §2, §5 doctor |
| Review pass 1 | Over-engineering | `outputs` hashing and the global index moved to §12; verify's registry check removed; `init` drafting from `ci.yml` kept (D-15) |
