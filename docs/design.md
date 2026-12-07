# idem — design (v0)

> Same commit, same result, on any machine.

Status: **draft for review, revision 5** (after three CodeRabbit reviews and two independent review passes; see
§14). Decisions referenced as D-n are in the project decisions log (to be copied into this repo as
`docs/decisions.md`). Anything marked **Proposed** is a choice this document makes that has not been confirmed
yet; comment on it.

## 1. What idem is

idem makes each developer's machine the CI for their own repos. Before a push leaves the machine, idem runs the
repo's gates inside a container image pinned by digest, records what produced the result, and posts a GitHub
commit status. A small verify step in GitHub Actions accepts that status only when it names exactly the commit's
tree and was posted by a trusted login. Expensive checks (e2e, audit, secrets) stop costing Actions minutes, and
the result is reproducible: anyone with the same commit and image can re-run it and compare.

It replaces the three drifted copies of `local-ci` in alpha, beta and gamma (D-8), and a first adopter uses it from day
one.

### Goals (v0)

1. One binary (`idem`, Go, D-12) driven by one config file (`.idem.yml`, D-14).
2. Gates run in an OCI image pinned by digest; arm64 and amd64 both accepted (D-11, D-16).
3. A pass record keyed by what produced it: tree, per-platform image digest, idem version.
4. A merge-unlocking commit status, posted by idem only for container-mode runs, accepted only from trusted
   logins (D-19). §7.4 says what this does and does not guarantee.
5. A friendly CLI: `init`, live run view, `doctor` (D-13).
6. Parity with today's T1 in alpha/beta/gamma, so the T1 runner, hooks and verify step can be retired. Most of
   the shared modules stay until the T2/T3 follow-up, because `tiers.ts` imports them (§11).

### Non-goals (v0)

- Running `.github/workflows` files (D-14; that is nektos/act's job, and it cannot be reproducible).
- T2/T3 (e2e against preview/production): designed as post-deploy targets (§4.9, D-18); until they ship each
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
idem: 0.1.0                     # minimum idem version for this repo (§6.3, §7.3)

image:                          # written by `idem image bump`, never by hand (§8)
  ref: ghcr.io/koficodedat/beta-ci
  inputs:                       # what the image is built from (§8)
    files: [.idem/Dockerfile, .nvmrc]
    package-json: [packageManager]
    lockfile-packages: ["@playwright/test"]
  inputs-hash: sha256:77e0…     # of the above at bump time; must match the tree
  index: sha256:3f1c…
  platforms:
    linux/arm64: sha256:9ab0…
    linux/amd64: sha256:c47d…

env:                            # the jobs' environment, besides IDEM=1, IDEM_TREE and the image's ENV (§4.4)
  CI: "1"
  TZ: America/Chicago           # `init` writes the host's values; what the tests were written against
  LANG: en_US.UTF-8

jobs:
  install:
    network: true               # default false
    cache: [/home/node/.local/share/pnpm/store]   # only network jobs may mount a cache (§4.3)
    env:
      npm_config_side_effects_cache: "false"  # written by init; see §4.3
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
    outputs: [dist/]            # checksummed into the pass record (§6.2)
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
  run: 9m                       # enforce: time in which a job of the run is working, queue and lock waits left out; off, observe: from the run's start (§4.8.5); the image pull is never in it; default 9m
  job: 5m                       # default per job; a job's `timeout` overrides (lock waits excluded)
  queue: 15m                    # optional: this repo's longest wait for the machine (§4.8.5), then exit 3; unset means the user config's queue (default 15m)
```

These defaults are placeholders until measured (§13): today beta's T1 takes 220–361 s on warm `node_modules`,
and in a container every run installs from the cache.

Rules:

- `needs` forms a DAG; cycles and unknown names are config errors. Non-live jobs whose needs are met run in
  parallel, up to `--parallel` (default 2, **Proposed**, to be measured on the three repos). `init` writes
  today's order (install → check → typecheck → unit → build in sequence, then e2e), so parallelism only helps once
  a repo relaxes that chain; the measurements decide whether `init` should.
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

An optional top-level `post-deploy:` block declares targets that run against a deployed copy (§4.9). A job may carry `post-deploy: true`, which keeps it out of ordinary runs.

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

The git hooks never pull: a missing image makes pre-push refuse with "run `idem image pull` (≈ size), then push
again", so a multi-GB first pull can't push a hook past an agent's 10-minute tool timeout. Interactive
`idem run` pulls with a progress line before the run clock starts.

**Image inputs check.** Before a container run, idem computes the image inputs hash from the tree (§8). If it
differs from `image.inputs-hash`, the pinned image was built from other inputs (a `.nvmrc` or Playwright bump not
yet rebuilt), so a pass would vouch for the wrong toolchain. idem then runs nothing, records nothing, and lets the
push through with: "image inputs changed: the image for them builds on this PR; then `idem image bump` and push
again". No status is posted, so `ci` stays red until that second push.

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

Every container and volume carries the labels `idem.run=<run id>`, `idem.pid=<idem's pid>` and `idem.host=<hostname
+ machine id>`. At startup idem removes run-scoped containers and volumes (those with an `idem.run` label) of **this host**
whose pid is gone; a shared Docker context's objects from other hosts are never touched. Persistent volumes (the
install caches) carry `idem.cache=<key>` and no `idem.run`/`idem.pid`, so reaping never removes them; only
`idem cache clear` does. This covers an idem killed outright (an agent's tool
timeout sends SIGKILL; containers are not idem's child processes and would otherwise keep running).

Why a volume: the checkout's `node_modules` holds macOS binaries that a Linux container must not overwrite; file
sharing from macOS into the VM is slow for many small files; and the developer can keep editing, switch branches
or push from another worktree while gates run. This also removes today's "HEAD moved during the run" abort.

**Dirty trees** are no longer refused, because the gates read only the commit. Instead every run prints, when
true, "testing commit 3f1c2ab; 3 uncommitted files are not included", so nobody believes they tested edits on
screen. (`--native` tests the working tree, edits included, and says so.)

**Caches:** a named volume per (image platform digest, cache path), mounted only into network jobs (install).
Downloaded packages are checked against the lockfile's integrity hashes, but pnpm's side-effects cache stores
packages *after* their install scripts ran, which those hashes don't cover; `init` turns it off
(`npm_config_side_effects_cache=false`) so one branch's install scripts can't change what another branch gets.
The cache is still writable state shared between runs of different branches; `idem cache clear` resets it (§7.4).

**Install time (measured, Task 0).** Every container run installs into a fresh workspace from the store cache:
4.7–9.7 s for alpha, beta and gamma . That is small next to e2e, so there is no
`node_modules` seed or other reuse of installed output: install always starts from the lockfile.

### 4.4 Environment and network

- A container gets the image's own `ENV` (`PATH`, `PLAYWRIGHT_BROWSERS_PATH`, …), the config's `env`, `IDEM=1`
  and `IDEM_TREE=<tree sha>`; `HOME` is the image user's. No host variable crosses over: a compromised dependency finds no token, SSH agent or cloud credential to take. idem passes every proxy
  variable explicitly (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and lower-case forms), empty unless the config sets
  them, because the docker CLI otherwise injects the proxies from `~/.docker/config.json`. A proxy URL with
  credentials in it is refused, as today. A private CA is a machine setting, the host's `IDEM_CA` (a file path), mounted read-only
  and exposed as `NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`.
- Nothing commit-specific (sha, commit time, branch) is passed, and `.git` is not in the workspace: jobs see only
  the tree, which is what makes reuse by tree sound (§6.3). `IDEM_TREE` is the one identity jobs get, and it is
  tree-derived: a build that stamps a marker (alpha's 12-hex `data-build`, beta's sha) uses it in idem runs, while
  deployed builds still get the commit sha from Actions. A repo that
  wants `SOURCE_DATE_EPOCH` sets a constant in `.idem.yml`.
- `TZ`, `LANG`, `CI` are not forced by idem; they are ordinary config `env`, written by `init` with the values the
  tests were written against (the host's TZ, `en_US.UTF-8`; `C.UTF-8` makes Node's ICU fall back to POSIX number
  formatting). Migration notes list what changes for each repo (`CI=1` switches Playwright's reporter and
  `forbidOnly`).
- `network: false` (the default) joins the run's **network holder**: a small container (idem's pinned busybox)
  started with `--network none --dns 127.0.0.1` that gives its own empty namespace one dummy interface and a
  default route into it. Jobs join it with `--network container:<holder>` and no extra capabilities. Browsers see
  a connection (Chromium and WebKit report `navigator.onLine === true`), every packet to anything but loopback is
  dropped, and DNS fails at once. Measured alternatives: `--network none` makes browsers report offline (78 of
  gamma' e2e tests failed); a Docker `--internal` network still lets jobs reach services in the Docker host's
  network through the bridge gateway (Docker 29.8, also with `gateway_mode_ipv4=isolated`). Jobs of one run share
  the holder's loopback, so parallel jobs must not listen on the same port. Only jobs that must download (install,
  audit) set `network: true` and use the default bridge.
- `shm:` sets `--shm-size` (default `1g`): Docker's 64 MB default crashes Chromium under parallel workers.
- No host sockets, no Docker socket, no privileged mode, no `--ipc=host`; bind mounts are read-only and limited
  to `idem/secrets` (§4.6) and the `IDEM_CA` file. No mount source ever comes from `.idem.yml`: a PR must not choose
  host files to expose to jobs.

### 4.5 Exclusive jobs and timeouts

- `exclusive: <name>` takes a machine-wide lock at `~/.local/state/idem/locks/<name>` — today's beta e2e lock
  (atomic hard-link create, holder record), generalised. A lock is stale only when its holder pid is gone **and**
  no running container carries its run label. The waiting job shows "waiting for e2e (beta @ 3f1c2ab, 40 s)".
- `--native` runs take the same locks, so a native e2e and a container e2e never overlap. `idem run e2e --native`
  replaces the habit of running `pnpm e2e` by hand on the host.
- With the scheduler on (§4.8), an exclusive lock is one kind of lease: it keeps its name, path and staleness rule.
- Per-job `timeout`, run-wide `limits.run`. On timeout, Ctrl-C or a closed terminal, idem kills and removes
  every container it started, and the run is never a pass. With the scheduler on (`observe` or `enforce`, §4.8.8)
  a job stopped by its `timeout` or by `limits.run` is **not tested** (exit 3, §7.1), and so is a run a signal
  ended (no record, nothing posted). With the scheduler `off` a clock stop is a failure, as before.

### 4.6 Live jobs and the secrets scan

`live: true` jobs check something that changes without a commit (the advisory database, the pushed range).
Install also downloads, but what it downloads is pinned by the lockfile's integrity hashes, so it stays non-live.
Live jobs run on every push, also when the reproducible part is reused; their results go in the run record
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

### 4.8 Machine scheduler

> Added after v0.1.1. A minor update: nothing in §12 changes. Items marked **Proposed** are choices not yet
> measured; section 4.8.10 says how they are decided.
>
> **Amended 2026-12-05 (grants).** Reported by an adopting repo in `enforce` on a 12-core host (ceiling 10.2
> cores): a unit-test job had a learned weight of 9.0 cores, the p90 of its uncapped peaks, because its test runner
> starts a worker per visible core. Other load was 1.9–3.2 cores, so `used + weight ≤ ceiling` never held; the job
> was not oversized, so it waited. The run clock had started at the run's first admission, `limits.run` (9m) is
> shorter than `limits.queue` (15m), and the run deadline cancelled the queued job: a failure was posted for a job
> that never started, which 4.8.5 says must be exit 3. Changed: a job that does not fit whole may start with a
> smaller CPU **grant** (4.8.3); the learned weight no longer comes from uncapped burst peaks (4.8.4); in `enforce` the
> run clock counts only time in which a job of the run is working, a job still queued after `limits.queue` ends the run as
> `machine-busy`, and a job that never started is never reported as failed (4.8.5). Unchanged: the 85% ceiling,
> FIFO without backfill, the memory rules, the config keys. No `.idem.yml` change: a repo gets this by upgrading
> idem.

Pushes from several repos and worktrees run on one machine that also runs everything else. Observed 2026-12-02
(reported by two adopting repos, not yet checked against logs): at 1-minute load 20–40, gamma runs were
cancelled at the 9m limit (5 of 7 pushes) and unrelated e2e tests timed out at about 35 s against 3–10 s on a quiet
machine; one repo's phone e2e failed on timing and also failed on unchanged `origin/main`; two idem runs at once
both lost. Part of that load was not idem's (agents running Playwright on the host). Before §4.8, `exclusive`
serialised one named job, `--parallel` applied per run, jobs had no CPU or memory limits, and time spent waiting
for a lock counted against `limits.run`.

**Decisions** (owner, 2026-12-03): daemonless first, measure before enforcing; the machine is shared, so load
that is not idem's is measured and treated as "other"; ceiling 85% of each pool; a run that cannot get the machine
in time blocks the push; stay inside Docker's current VM allocation (idem never resizes it); no retry, no reuse of
passed jobs after a cancelled run, and no flaky-test flag in this update (decided from the first report).

#### 4.8.1 State

Under `~/.local/state/idem/sched/` (the existing locks stay in `locks/`), written via temp file + rename:

```
admit.lock              the admission critical section (atomic hard-link create, as §4.5)
tickets/<seq>-<id>      one per waiting job; seq is a counter taken under admit.lock
leases/<id>.json        one per running job, native run, or `idem lock` holder
samples.json            the last machine sample, written by whoever sampled last
```

A **lease** records id, repo name, sha, job, pid, run label, ask (cpu, mem), grant (cpu, mem; 4.8.3), admitted-at,
heartbeat-at and the job's measured cpu and mem. A lease written by an idem older than the grants amendment has
only a weight; it is read as both ask and grant. The holder rewrites heartbeat and measurements every 5 s. A lease
is stale only when its pid is gone **and** no running container carries its run label (the §4.5 rule). Tickets of
dead waiters are removed the same way.

#### 4.8.2 Pools and "other" load

Two pools, both measured on every admission attempt and every 5 s while a lease is held:

| Pool | Capacity | Used |
|---|---|---|
| Docker VM | `docker info`: CPUs and memory of the VM | container stats, summed over all containers in the VM |
| Host | cores and RAM of the machine | macOS: `sysctl`, `vm_stat` (page size read from its header; it is 16 KiB on Apple Silicon), `memory_pressure`'s free percentage and the swap-out rate. Linux: `/proc/stat`, `/proc/meminfo`, PSI when present |

**other = used − the part of used that idem's leases account for.** It covers dev servers, browsers, simulators,
agent sessions and anything else. Free capacity is derived from measurement each time, never from a stored
budget. idem does not signal or limit processes it did not start; it only waits for room.

CPU "used" is utilisation over an interval of at least 1 s, never the load average (which is recorded, not
decided on). On macOS, memory "used" is `100 − free%` from `memory_pressure`, plus the swap-out rate over the
last interval; the kernel's pressure level only blocks admission at critical (4). A Mac that has run for days sits
at level 2 (warning) even when idle: the owner's Mac, near idle on 2026-12-03, had 12 cores, 32 GiB, 76 MB unused,
16 GB in the compressor and level 2. Using level 2 as a gate would admit nothing. **Proposed.**

Limits of this: other load can rise after a job is admitted. Container limits (4.8.4) and the failure classes
(4.8.6) bound the damage; they cannot prevent it.

#### 4.8.3 Admission

A job's **ask** is its weight (4.8.4): the CPU and memory it would like. Its **grant** is what it is admitted for:
the ask when the ask fits, otherwise, for a container job's CPU only, the part of it that fits. Native runs and
`idem lock` get no grants: they wait for their whole ask (4.8.7).

1. A job takes a ticket and waits. Order is FIFO by ticket across repos and worktrees. **Proposed:** no backfill
   of smaller jobs past the head until the report shows a need.
2. Under `admit.lock`, the head ticket's container job is given a grant for both pools, with
   `headroom = ceiling × capacity − used` (ceiling 85%):
   - **Memory is all or nothing**, as before: the memory grant is the memory ask, and it must fit,
     `used + ask ≤ ceiling × capacity`, in every pool. Memory cannot be throttled: a container over its memory limit
     is killed, not slowed.
   - **CPU may be reduced**: let `fit = min(ask, headroom of each pool)`. The job is admitted when `fit` is at
     least its **floor**: `max(25% of the ask, 2 cores)`, never more than the ask, and never more than
     `ceiling × capacity` of the smaller pool it loads. Its grant is then `fit` rounded down to 0.1 core, but never
     below the floor; a grant equal to the ask is not rounded. The admission test uses the unrounded `fit`, so
     rounding can never keep out a job that fits: the grant lies between the floor and `fit`, and so never above
     the headroom. On a pool with no other load every job's floor fits. Examples: a 1-core ask on an idle 1-core VM
     (ceiling 0.85) has floor 0.85 and `fit` 0.85, and is granted 0.85 cores; a learned 0.55-core ask on an idle
     host has floor and `fit` 0.55, and is granted its whole ask. **Proposed:** 25% and 2 cores. An ask of 2 cores
     or less is therefore all or nothing, as before (unless the pool's ceiling is smaller than the ask).
   - Below the floor in any pool, or with memory not fitting, the job waits.

   A grant below the ask is a **reduced grant**. The live view says so when the job starts: "unit: started with 4.2
   of 9.0 cores (other load 3.1 cores)".
3. A job whose **memory** ask alone exceeds the ceiling is admitted only when no other lease is held, and says so,
   as before. A container job's **CPU** ask above the ceiling is no longer special: it is granted what fits, which
   is at most the ceiling, like any other ask. Before, such a job waited for an empty machine and then ran above
   the ceiling. (Native runs and `idem lock` keep the old rule for both, 4.8.7.)
4. A lease counts at its grant. A job admitted a moment ago has not shown its load in the samples, so for its
   first 30 s its lease counts as `max(measured, grant)`; after that it counts as measured, which the CPU quota
   (4.8.4) keeps at or under the grant. Admissions are at least 3 s apart. **Proposed:** 30 s and 3 s.
5. Waiters poll with backoff (1 s up to 5 s), and re-check when a lease disappears.

The run clock and the queue limit are in 4.8.5.

**Edge cases.**

- **Two waiters.** Order stays FIFO. The head may take all the headroom (its grant is `min(ask, headroom)`); the
  second waits at least the 3 s spacing and is admitted once what is left reaches its own floor. A head below its
  floor holds back a smaller job behind it that would fit, as before (no backfill). Two waiters from the same run
  (`--parallel`) are two waiters like any others; the run's own leases count as used.
- **A young lease.** A lease in its 30 s ramp counts at its whole grant even if it has not used it yet, so a job
  admitted just after it may get a smaller grant than it would 30 s later. A grant is fixed for the job's life
  (idem does not resize a running container), so this errs toward leaving room. The report shows how often it
  happens (grant against ask, 4.8.9).
- **The Docker VM has less room than the host.** The CPU grant is the smaller headroom of the two pools, and the
  container's `--cpus` is the grant, never more than the VM's CPUs (as today). The floor is capped by the smaller
  pool's ceiling, so a small VM does not make a job impossible to admit; it only makes its grant small.
- **A guessed weight** (no `weight:` and no history): the ask is the default (1 core), so its floor is its ask and it
  is all or nothing; its container stays uncapped, as before.
- **A retry after a memory kill** (4.8.6) asks for 1.5 times the memory and is granted CPU afresh.
- **Native runs and `idem lock`**: no grants, all or nothing (4.8.7).
- **Post-deploy targets** (§4.9): a target's `run` steps and the jobs of its `jobs` steps are admitted and granted
  the same way.

#### 4.8.4 Weights, grants and container limits

- A job may declare `weight: {cpu: 4, mem: 4g}`. Optional; the file stays `version: 1`, and a repo that uses it
  raises its `idem:` minimum (§5), because older idem rejects unknown keys. A declared weight pins the **ask**, not
  the grant: its CPU part may be reduced like a learned one.
- Otherwise the memory ask is the p90 of the job's peak container memory over its last 10 runs (from the metrics
  log, 4.8.9), as before. The CPU ask is learned from the runs' CPU **use**, not their peak, and from what each run
  was granted (below). With no history, a default per job type applies. **Proposed.**
- The container gets `--cpus=<grant>` and `--memory` at 125% of the memory ask (memory is never reduced).
  **Proposed.** A container with a guessed weight stays uncapped. The `--cpus` value is rounded down to 0.01 core
  (at least 0.01) at the Docker boundary, whatever the grant, since Docker refuses more than nine decimals and a
  grant equal to a learned ask is a raw float.
- `init` ties Playwright's worker count to the CPU weight rather than a fixed number: the generated e2e step passes
  `--workers "${IDEM_CPUS:-2}"`, and idem sets `IDEM_CPUS` to the whole number of cores in a container job's
  **grant** (at least 1) in `enforce` only (in `observe` a job sees nothing new; native steps and `idem lock`
  commands do not get it, 4.8.7). A repo's own `--workers` is kept. A job
  that ignores `IDEM_CPUS` (a test runner that starts a worker per visible core) is still held to its grant by the
  CPU quota: it runs slower, not over.

**The learned CPU ask.** An uncapped run's peak is whatever the job could grab, not what it needs, and a capped
run's use is bounded by its grant, so neither is a good ask on its own. Each job's metrics line therefore records
the mean and p90 of its CPU samples (every 5 s) and its grant (none when the container had no CPU limit). A run
with a grant is **throttled** when its p90 is above 90% of the grant, and **mostly throttled** when more than half
its samples are above 90% of the grant (a sample at exactly 90% is not throttled). The CPU ask is the p90 (nearest rank, as before) over the job's last 10 runs of one value per run:

| Run | Value it contributes |
|---|---|
| No CPU limit (observe, an uncapped container), or not throttled | its p90 CPU |
| Throttled, not mostly | its grant: a throttled run never raises the ask above what it was granted |
| Mostly throttled | 1.25 × its grant, at most the ceiling of the smaller pool: a job that needs more climbs back slowly |

**Proposed:** 90%, more than half, 1.25. The ask is then floored at 0.5 cores, as before. Lines written by an
older idem have no p90 and no grant: they count as runs with no CPU limit, with their peak as the p90, and age out
after 10 runs. The report shows how many runs fell in each row and how long reduced-grant runs took against
unthrottled ones (4.8.9); 4.8.10 says how the three numbers are tuned.

#### 4.8.5 Waiting, refusing and the run clock

While queued the live view shows who holds the machine: "queued behind gamma e2e @ 3f1c2ab (2m10s), position 2;
1.4 cores free, needs at least 2.3"; `idem status` shows the same. When **other load alone** leaves less than the
job's floor in some pool (`ceiling × capacity − other < floor`, so no idem job ending would let it in), it says that
instead: "queued: other load on the host is 9.1 cores, the ceiling 10.2; this job needs at least 2.3 (asks
9.0)", and the memory equivalent in GiB. The line is printed when its kind or the holders change, not on every
poll; `idem load` shows the live figures. **Proposed.**

A job still queued after `limits.queue` (default 15m; each wait for the machine or for an exclusive lock has its
own) is **refused with exit 3** ("machine busy"): that covers a job that stayed below its floor for the whole
window. The run's working jobs are stopped, the push stays blocked, and the message names the holders, the other
load in each pool, the job's floor and ask, and an estimate from the holders' typical durations. It is never
recorded as a failed gate and never writes a pass record: no run record is written, nothing is posted for `idem`,
and only the metrics log hears of it (outcome `machine-busy`). That holds when other jobs of the run already
passed: a run with a job that never started is never a pass. The pre-push hook exits 3 and says so, distinct from
its exit 2 for a precondition (nothing ran, fix something); `idem run` exits 3 too. The `--no-verify` rule of §2
is unchanged.

`machine-busy` applies only when **no job of the run has failed**. If a job already failed when the queue limit
ends the wait, the run is an ordinary failed run: it writes its run record (so the failure blocks `idem attest`
for the sha, §6.4), posts the failure status §7.1 requires (superseding an earlier success, so verify and
`idem status` see it), and exits 1. The queued job is recorded as **not started** and is not named in `failed:`;
a job still working, which the run stops, is recorded as **cancelled** and is not named either.

**The run clock.** In `enforce`, `limits.run` counts only time in which at least one job of the run is **working**: from the
start of its first step's container (a native job's first step process) to the release of its lease. Time in
which every unfinished job of the run is queued, for the machine or for an exclusive lock, is not counted: the
clock pauses and resumes. Before this amendment the clock started at the run's first admission and kept running
while a later job queued, so `limits.run` (9m) could end a run whose last job was still in a 15m queue. In `enforce`
the run deadline can now fall only while a job is working, and a run's wall time is at most `limits.run` of work plus
`limits.queue` per wait. The deadline stops the working jobs; a job still queued at that moment is recorded as **not
started** and is never named in the failure status. **Proposed.** In `off` and `observe` the clock is unchanged: it
starts with the run, so a wait for an exclusive lock counts against `limits.run`, and the deadline can fall while no
job works (in such a wait, or while idem copies a finished job's artifacts). That is what bounds such a wait there:
`limits.queue` bounds lock waits in `enforce`, where a holder that never lets go would otherwise hold the push forever
(owner, 2026-12-05), and, in `observe`, only for a post-deploy target, whose clock leaves lock waits out (§4.9). The
image pull stays outside the clock in every mode (§4.2).

**A clock stop is not tested** (0.3.2). In `observe` and `enforce`, a job stopped by its own `timeout` or by the run
deadline is **not tested**, not a failure, and is never named in `failed:`. How long a job takes depends on the
machine (its other load, the CPU it got) as much as on the code, so the clock says how fast the machine was, not
whether the code works. With no job failing by itself, the run is refused like a machine-busy one: exit 3 from the
hook and `idem run`, no run or pass record, nothing posted (an earlier status stands), and only the metrics log
hears of it (outcome `not-tested`, with `stop: timeout` or `stop: run-deadline`). The message names each stopped job,
how long it ran and the CPU it used out of the machine's cores: "not tested: too slow on this machine: e2e ran 8m0s
with 5.9 of 12.0 cores" (it says "CPU use unknown" when no sample was taken). A job that fails by itself beside a
stopped one makes an ordinary failed run (exit 1, failure posted naming only that job); the last line lists the
stopped job as "too slow, not tested" and the run record lists it under `slow`. Until idem can tell a hang from a slow
job (a later release), **a job that hangs is not tested too**: its timeout still stops it, the push is still blocked
(exit 3) and no pass is recorded, so a hang never passes. The stopped job's log tail and path are shown, as for a
failed job, and the message ends "if it stops on a quiet machine too, it may be hung: see its log". When the run deadline falls while **no job works**, the
same rule holds: if every job had passed and idem was only finishing the last one (copying its artifacts), the run
**passes**; if the deadline kept jobs from starting (a lock wait in `observe`) and no job failed, the run is **not
tested** ("not tested: too slow on this machine: the run reached limits.run before e2e started", `stop:
run-deadline`). With the scheduler `off` a clock stop stays a failure, wherever it falls.

#### 4.8.6 Failure classes

- Container killed for memory (OOM, `docker inspect` says `OOMKilled`): a **resource failure**. In `enforce` the job
  is admitted again once, with its memory weight raised by 50% (its steps rerun from the first); a second kill ends
  the run with exit 3 and the job's peak figures. In `observe` nothing is retried; the job is classed `resource`.
- A run or job that fails while host load was above the ceiling is **load-affected**, not a plain
  gate failure. (One its timeout or the run deadline stopped is not tested since 0.3.2, 4.8.5; it is no failure.) Reports show the class, the load and the failing tests. It is still a failure: no pass record,
  and the failure status §7.1 requires is posted, superseding an earlier success. "Load-affected" is a label in the
  run record, the metrics log and the report only; it changes nothing that is posted. There is no automatic retry
  in this update.
- A job that fails while running with a reduced grant (4.8.3) is load-affected too, whatever the host
  load was: the grant kept the load under the ceiling, but the job had less than it asked for. It is a failure
  like any other and posts the same failure status. **Proposed.**
- Both are recorded in the run record (§6.4) and the metrics log.

#### 4.8.7 Native runs and `idem lock`

`idem run --native` and `idem lock <name> -- <cmd>` take leases too, so a repo's own scripts under `idem lock` are
counted and queued. A native run uses learned weights; `idem lock` takes `--cpu` and `--mem`, which are its ask.

Neither gets a grant (owner, 2026-12-05). There is no container to put a CPU quota on, so a reduced grant could
not be enforced, and a host process that ignored it would run over what was counted. Both are admitted, on the
host pool only, as before the grants amendment: CPU and memory all or nothing, `used + ask ≤ ceiling × capacity`,
and an ask that alone exceeds the ceiling (CPU or memory) is admitted only when no other lease is held. Their
lease's grant equals its ask, and `IDEM_CPUS` is not set for native steps or for the command under `idem lock`.
Their metrics lines have no grant, so they count as runs with no CPU limit in the learned ask (4.8.4). Like any
waiter, one still queued after `limits.queue` ends with exit 3.

#### 4.8.8 Modes

`scheduler:` in `~/.config/idem/config.yml`:

| Value | Behaviour |
|---|---|
| `off` | As before §4.8. |
| `observe` (default in the first release) | Takes tickets and leases, samples both pools, writes the metrics log and the run-record fields, and shows `idem load`. **Never delays or limits a run.** One exception: a post-deploy target's wait for an exclusive lock ends at `limits.queue` with exit 3, as in `enforce`, because the target's clock leaves it out and nothing else would end it (§4.9). |
| `enforce` | Admission with grants, container limits, `limits.queue` and failure classes as above. |

Other keys there: `ceiling: 85` (percent) and `queue: 15m`; a repo's `limits.queue` overrides the queue wait.

#### 4.8.9 Measurement

There is no telemetry and no central hub: nothing leaves the machine but the commit status. The hub is this
machine's own metrics log, `~/.local/state/idem/metrics/YYYY-MM.jsonl`, written by every repo's runs in observe and enforce (off writes nothing),
one line per job per run, kept 90 days with a size cap. **Proposed.** A line holds: time, repo name, sha, job, mode,
queue wait, run time, peak CPU and memory, the CPU ask and grant, the mean and p90 of the CPU samples and the share
of samples above 90% of the grant (4.8.4), the job's CPU work in core-seconds (`workCpu`: the mean of its samples
times its duration; absent with no samples), whether the job timed out (its timeout or the run deadline) and what
stopped it before a verdict (`stop`: `timeout`, `run-deadline` or `interrupt`, a signal), host
load (1 minute) at start and end, other load, pool
capacities, the number of other leases held, the outcome class (pass, gate failure, load-affected, resource
failure, machine-busy, not tested (§7.1; a job line a clock or a signal stopped is not tested too), cancelled at the deadline with
N of M jobs passed and K not started; `cancelled-deadline` is a class of a run in which a job also failed by itself,
§4.8.5), in `observe` the delay
and the grant `enforce` would have applied, the names of tests that failed in load-affected runs, and a `native`
mark on the line of a native run or `idem lock` (absent on older lines, which read as container lines). No source,
logs or paths.

`idem report [--since 7d] [--json]` prints per repo the runs that were not tested and why ("2 not tested: too
slow"; also "interrupted" and "could not start"), and per job (a job's runs leave out its machine-busy, not-started and
cancelled lines, which still count for its queue wait): p50 and p90 duration, the median CPU work of a run in
core-seconds (runs a clock or a signal stopped did only part of theirs and are left out, as are older lines marked
`timedOut`; a line older than `workCpu` uses its mean times its duration), queue wait, peak CPU and memory,
overlap rate, load-affected rate, cancelled-at-deadline rate (since 0.3.2 counting the runs not tested at
`run-deadline`), machine-busy rate (and how often other load alone
left less than the floor, `ceiling × capacity − other < floor`, as in 4.8.5), and how often the ceiling would have delayed a run. For grants it adds, per job: how many
runs had a reduced grant and how many of those timed out, their median grant against ask, their p50 duration against the p50 of the job's
unthrottled runs (no CPU limit, or not throttled; "none" when it has none), and how many runs fell in each row of the learned-ask table
(4.8.4). Native lines have no grant to compare (4.8.7): they count as runs, queue waits and learned-ask rows, but are
neither reduced nor unthrottled runs. `idem load [--json] [--watch]` shows the live view: capacity, used, idem's
share, other, the ceiling, the
leases with grant and ask ("4.2 of 9.0 cores"), and the queue with each waiter's floor.

#### 4.8.10 What the report decides

| Signal | Change it points to |
|---|---|
| Quiet-machine p90 above 80% of `limits.run` (gamma reported 508 s of 540 s) | Raise that repo's `limits.run`, or cut job time. Weigh the 10-minute agent tool timeout . |
| High load-affected rate with no idem overlap | The cause is not idem's. Look at "other" before changing idem. |
| Overlap with load-affected failures | Lower the ceiling or the e2e weight. |
| Many cancelled-at-deadline runs with most jobs green | Reuse of passed jobs after a cancel (a change to §6.3). |
| The same tests failing only under load | A flaky-test flag, then retry on timeout. |
| The ceiling rarely delays anything | Lower it or tighten weights. |
| Reduced-grant runs take at most 1.25 × the job's unthrottled p50 | The job's ask is larger than it needs (a test runner that fills every core it sees). Lower the 1.25 step, or pin a smaller `weight:` for that job. |
| Reduced-grant runs take more than 2 × the unthrottled p50 | The floor is too low for that job: raise the 25% (to 50%), so it waits for more rather than crawling. |
| A job's ask keeps rising with mostly-throttled runs and durations do not fall | The 1.25 step is too high, or the 90% threshold too low. |
| Many machine-busy refusals where `ceiling × capacity − other < floor` (4.8.5) | The load is not idem's. Look at "other" before lowering the floor. |
| Reduced grants are rare | Nothing to tune; leave the defaults. |

**Superseded (0.3.2):** "a reduced-grant run that timed out means the floor is too low" no longer holds. A run its
timeout or the run deadline stopped is not tested (4.8.5): it says the machine was slow, not that the job needs a
higher floor. The report still counts such runs ("N timed out"), but they no longer raise the floor signal; only the
durations do.

Grants are tuned only from `enforce` weeks (observe records the grant it would have given, but nothing was capped,
so durations say nothing about it), and only from container runs: a job's native runs never had a grant and stay
out of the duration signals above. Compare at least 10 reduced-grant runs of a job with at least 10 unthrottled
ones before changing a number, and change one number at a time. **Proposed.**

Switch to `enforce` after at least 7 days of `observe` that include normal multi-repo, multi-agent days; set weights
and the ceiling from the report; compare the following week.

#### 4.8.11 Not in this release

- Backfill: a smaller job behind a waiting head still waits (4.8.3).
- Resizing a grant while the job runs (raising `--cpus` when room frees up), or waiting out a young lease's ramp
  before taking a reduced grant.
- Reduced memory grants: memory stays all or nothing.
- A per-job floor key. The existing `weight:` pins the ask, and a pinned ask is reduced like a learned one; a job
  whose results depend on getting all its cores is a job to fix, and the report shows it (4.8.10).
- Scaling a job's `timeout` or `limits.run` with its grant.
- A config key for the floor, the throttle threshold or the step: they stay constants until the report sets them.

### 4.9 Post-deploy targets

Some checks only mean something against a deployed copy: the end-to-end specs run against a preview URL or against
production. A **post-deploy target** is a named, ordered list of steps that waits for a deploy, checks that the hosted
site is this commit's, runs ordinary jobs against it and posts a status. It replaces the per-repo scripts that do this
today (D-18), and names no particular host, deploy tool or framework.

```yaml
post-deploy:
  preview:                      # the target's name, at most 40 characters; the status context is idem/preview
    on: pull_request            # which ref it tests: pull_request = a PR head, push = the default branch's head
    url: https://pr-{pr}.example.dev
    env:
      E2E_BASE_URL: "{url}"     # added to every job the target runs; placeholders {url} {sha} {sha7} {pr}
    timeout: 8m                 # the whole target, see below; default 8m
    hint: See "Preview failures" in docs/runbook.md     # printed when the target fails
    steps:
      - wait: { workflow: ci.yml }                       # a GitHub Actions run of this workflow, on this sha
      - wait: { comment: "Preview (commit {sha7})", author: "github-actions[bot]" }  # a PR comment by this login containing this text
      - jobs: [build]                                    # runs build and what it needs, in the target's workspace
      - match: { entry: { file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)' }, health: { path: /api/health, expect: { ok: true } } }
      - jobs: [e2e-hosted]        # a job marked `post-deploy: true` (below)
  production:
    on: push
    url: https://example.dev
    env: { E2E_BASE_URL: "{url}" }
    steps:
      - wait: { workflow: deploy.yml }
      - jobs: [build]
      - match: { entry: { file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)' } }
      - jobs: [e2e-hosted]
```

`idem post-deploy <target>` runs one target on HEAD. `idem post-deploy` alone lists the targets. `--url <url>`
replaces `url`, still applies the guards, runs everything and posts nothing, for trying a target against a copy that isn't the PR's.

**Steps** run in the order written; none run in parallel (a later release may overlap a wait with a build). The first step that fails ends the attempt: later steps do not run.

| Step | Runs | What it does |
|---|---|---|
| `wait` | in idem, on the host | Waits until a condition holds, within the timeout. Kinds in this release: `workflow: <file>` (a GitHub Actions run of that workflow on this sha, with the target's `on` event, watched to success; any other end is a failure), `comment: <text>` with `author: <login>` or a list of logins (the PR has a comment by one of those logins containing the text; `on: pull_request` only; `author` is required, see "Comment authors" below), `url: <url>` (a GET answers 2xx), `run: <shell line>` (in the gate image with `network: true`, no token; exit 0 means ready, and it is retried every 5 s until the timeout). More kinds (a GitHub deployment, a check run) are additive. |
| `match` | in idem, on the host | Checks that the hosted site is this commit's, **to the extent its kinds can show it**. `entry`: a regex over `file`, taken from the workspace, and over the hosted `/` (which, like a `health` `path`, goes at the end of the target URL's path, before its query); the first capture group of each must be equal and non-empty. It shows that the hosted page names the same entry asset this commit's build produced; it does **not** show the page itself is the same, since an HTML-only change can leave the asset name unchanged. A `pattern` that captures more of the page (a build marker, the whole `<head>`) makes it stronger. `health`: GET `path`, which must answer 2xx with a JSON object; its `sha` field, or `field:` if set, must be a prefix of the commit sha, at least 7 characters. This names the commit itself. `expect:`, a mapping of top-level fields to values (`expect: { ok: true }`), adds that each field is present and equal to its value, with its JSON type: `true` is not `"true"`, and a number equals a number of the same value. A body that is not a JSON object, a field that is missing or a value that differs is a mismatch, and its message quotes at most 40 characters of what the site sent. A health endpoint that answers no JSON says nothing about the commit and is no `match`; `wait: { url }` checks its status. `run: <shell line>`: a custom check in the gate image with `network: true`, no token, exit 0 meaning it matches. Every kind listed must match. `match` polls (every 5 s, **Proposed**) until it holds or the target's `timeout` ends, because a deploy can finish before the edge serves the new build. Its failure message says what it last saw ("hosted serves index-ab12.js, this commit builds index-cd34.js"). **Every target needs at least one `match` step** (a config error otherwise), so a success is never posted with no identity check; the repo chooses how strong the check is, and a success claims exactly what its `match` kinds show. A repo whose build is a function of its tree and has a health endpoint should use both. |
| `jobs` | the job engine, in containers | Names top-level jobs. Each runs with its `needs` first, exactly as in a normal run: the same image, workspace volume, queue, exclusive locks, limits and logs. One workspace serves the whole target, so a later step sees an earlier job's output (`match` reads `dist/` from it). |
| `run` | in the gate image | `run: <shell line>`, a step of a synthetic job with `network: true`; the exit code decides. A test step for checks that aren't an ordinary job. (A custom wait or match is `wait: { run: … }` or `match: { run: … }`.) |

Why the `wait` and `match` kinds other than `run` are built into idem and `run` is not: `wait` and `match` need credentials or host access
(the GitHub token, the workspace's files) and so are fixed code taking typed inputs. **`.idem.yml` never causes a
host command to run**, because a PR's config would then run commands on the machine of whoever tests the PR; every `run`
runs in the container like every other step, with no token. The same reasoning bounds `url`: it must be `https`
(except under `--url`), idem sends no credentials to it, follows no redirect to another host, and only compares what
comes back. The GitHub token goes only to `api.github.com`.

**Comment authors.** Anyone who can comment on a pull request (on a public repository, anyone with an account) can
post a comment's text, and the comment releases the wait: a forged one would start the jobs before the deploy, or
let a weak `match` pass on the old site. So `wait: { comment }` needs `author:`, one login or a list (a config error
otherwise), and counts only comments by those logins. The author is checked first: another login's comment is
skipped before its text is compared. Logins compare exactly but without regard to case, as GitHub compares them.
An app keeps its `[bot]` suffix (a workflow's `GITHUB_TOKEN` comments as `github-actions[bot]`); no user can hold a
login with `[bot]`, so a bot login cannot be taken over by a person. In a flow mapping (`{ … }`) YAML needs the
login quoted: `author: "github-actions[bot]"`. idem does not read `author_association`: a bot's association is
not a role, and the login is the stronger check. Each poll reads every comment as it is now (oldest first, up to
1,000), so an edit counts; only the author, or someone with write access to the repository, can edit a comment,
and a bot that updates one comment per pull request keeps working. Nothing is taken from the comment: the target's
URL is its `url:`. When the target times out and a comment had the text but another author, idem prints that login
for the person; the status names no login.

**Jobs for a target.** A `jobs` step may name any top-level job. Each runs with its `needs` first, in the target's
workspace; within one target a job runs **at most once**, so `e2e-hosted` needing `build` after a `jobs: [build]`
step sees that step's `dist/` and does not rebuild. A job marked `post-deploy: true` (like `live: true`) is a
*post-deploy job*: the ordinary run (pre-push, `idem run`) leaves it out, and no ordinary job may `need` it (a
config error, as for live jobs in §3), nor may it be marked and left unnamed by every target. A config needs at least one job that is not marked `post-deploy: true`; otherwise an ordinary run would plan nothing. Unmarked jobs, such as
`install` and `build`, stay ordinary, so existing configs and pre-push are unchanged. The jobs a target runs get the
target's `env` on top of the top-level `env` and under their own (narrower wins: top level, target, job, step);
a target's `env` reaches only the target's jobs, never ordinary runs. A target's jobs set `network: true` when they reach the hosted site,
and `exclusive:` when they need a lock (`e2e`). With the scheduler on (§4.8), each `jobs` step is admitted like a
run; **`wait` steps hold no lease**, so waiting for a deploy never blocks a push.

**Stamped builds.** `match: entry` compares the entry name the target's own build produced with the hosted one, so
the two agree only if the build is a function of the tree. That includes not reading `.git`: idem builds the
committed tree with no `.git` (§4.4) and passes `IDEM_TREE`, so a build marker taken from git (for example
`git ls-tree`) differs from the deploy workflow's and the entries never agree. The build must give the same output
with no `.git`; it reads the files, not git. `match` polls every 5 seconds until the target's `timeout`, so a
mismatch that never changes costs the whole timeout: use a low one while trying a new target. A repo whose build embeds the commit can put `{sha}` in
the target's `env` for a push (a push deploys the pushed commit), but not for a PR: a preview is built from GitHub's
merge ref, whose sha idem can't know. Such a repo uses `match: health` instead, or none. `{pr}` under `on: push` is a
config error.

**Remote.** Targets use `origin` only: the GitHub repo is `origin`'s, for the API, the fetches and the status. The pull request is found through the GitHub API (`commits/{sha}/pulls` on `origin`'s repo). A clone whose `origin` is a fork finds no open pull request there, and the target refuses with "no open pull request … origin is a fork".

**Guards**, checked before the first step, each failing with a message that says what to do:

| `on:` | Required |
|---|---|
| `pull_request` | the working tree is clean; HEAD equals the PR head (found through the GitHub API, `commits/{sha}/pulls`: the PR must be open, have HEAD as its head and target the default branch of `origin`'s repo, and more than one such PR is refused); the branch contains `origin/main`, because a preview is built from the merge ref and agrees with this commit's build only then; and the `idem` status on HEAD is `success`, posted by a login verify trusts (§7.3). |
| `push` | the working tree is clean; HEAD is the default branch and equals `origin/<default>` after a fetch. |

After the last step and before posting, idem re-reads the ref (the PR head, or `origin/<default>` after a fetch). If it
moved, the attempt ends with `error` (below) and exit code 2. A hosted-site mismatch under `on: push` can mean a newer commit
deployed meanwhile, and the message says so.

**Outcome and exit codes.** Once the guards pass and the attempt begins, idem posts `pending` on `idem/<target>`
(description `running`), which supersedes any earlier `success` for the sha, so a ruleset requiring the context
never accepts a stale pass while a new attempt runs or after it ends without an answer. (Guards that fail post
nothing: they say nothing new about the site. A `--url` run posts nothing at all.) The attempt then ends in one
of these:

| Outcome | Status | Exit |
|---|---|---|
| every step passed | `success` | 0 |
| a job named by a `jobs` step or a `run` step after the gate point failed by itself (with the scheduler `off`, also one its own `timeout` stopped) | `failure`, listing the failed jobs (`run` steps as `run`) | 1 |
| a guard failed | nothing | 2 |
| anything else that ends the attempt: a `wait`, an `install` or `build` job (also one a later `jobs` step pulled in through `needs`), a job or `run` step idem could not run (no log file, Docker failing to start its container), a `match`, the target's `timeout`, a moved ref | `error`, description `not tested: <reason>` | 2 |
| the scheduler refused (§4.8.5) or a resource failure (§4.8.6) | `error`, description `not tested: machine busy` | 3 |
| in `observe` or `enforce`, a job's or a `run` step's own `timeout` stopped it, before the gate point or after it, and no job failed by itself | `error`, description `not tested: too slow on this machine` | 3 |

The *gate point* is the target's last `wait` or `match` step; a target always has one, as it has a `match`. What fails
before it says nothing about the site, hence `error` and not `failure`: `error` claims nothing but that this
attempt gave no answer. The target's `hint:` is printed on every non-zero exit. An idem killed outright leaves
`pending`, which is the safe state: the next attempt supersedes it. Before its final status, under the post
lock, an attempt checks that the newest status on `idem/<target>` is still its own `pending`; if a newer attempt
on the commit has posted `pending` since (or the statuses cannot be read), it posts nothing under either context
and exits 2, so a stale result never lands over a newer attempt. A `--url` run exits 0 when every step passes
(and 1, 2 or 3 as above), though it posts nothing.

**Time.** `timeout` bounds the whole target, waits and jobs together, excluding queue and lock waits in every
mode (as `limits.run` does in `enforce`, §4.8.5). Default 8m, today's value. Each job also keeps its own `timeout` and `limits.job`;
with the scheduler on, a job they stop is not tested, not a failure (§4.8.5).
`limits.run` does not apply to a target. Because the target's clock leaves a lock wait out, `limits.queue` bounds it
in `observe` as well as in `enforce`: a lock held past it ends the target as the scheduler's refusal (`error`,
`not tested: machine busy`, exit 3). In `off` nothing bounds it, as before.

**Status.** Context `idem/<target>`, with the target's URL, expanded, as `target_url`. Description, same grammar as §7.1:

```
success: idem/1 tree=<40 hex> post-deploy=<target> v=0.1.0 93s
failure: idem/1 tree=<40 hex> post-deploy=<target> failed: e2e-hosted
error:   idem/1 tree=<40 hex> post-deploy=<target> not tested: <reason>
pending: idem/1 tree=<40 hex> post-deploy=<target> running
```

Posted only by a container run (D-19), with the same token as §7.1. If the final status cannot be posted, the status stays `pending` and the command exits 2 whatever the steps gave (even when every step passed, a job failed or the machine was busy), so a trigger tries again. Verify (§7.3) reads only the context `idem`
and ignores these. Whether a repo requires `idem/production` in its ruleset is the repo's choice and not part of
this release. An optional `legacy-context: <name>` on a target makes idem post the same status under that old
name too, for the one release a repo needs to move its ruleset; it is then removed. The name must not be `idem` or start with `idem/` (any case), may use only letters, digits and `._/-`, is at most 100 characters, and no two targets may share one (compared without regard to case). Beyond that idem's own context, a legacy context may name any context. A pull request's `.idem.yml` is its author's, so a `pull_request` target posts its legacy context only when the config on `origin/<default>`, as the guards fetched it, declares the same one for the same target, run on the same trigger (compared without regard to case; the default branch's spelling is posted). Otherwise, also when that config cannot be read or parsed, idem posts only `idem/<target>` and prints why. A repo that adds `legacy-context` therefore merges it to its default branch first; pull requests get it from then on. A `push` target runs on `origin/<default>`, so its own config already is the default branch's. idem prints the contexts it will post at the start of the run.

**Records.** A run record (§6.4) with `kind: post-deploy`, the target, the steps with their times, and the logs
under `logs/<sha>/<run>/`; "the latest full run" of §6.1 and §6.4 considers ordinary runs only. A target **never writes a pass record, is never reused and never satisfies `attest`**:
it depends on a live site, so it sits outside the reproducibility claim like a live job (§4.6).

**Not in this release:** a trigger (a git hook, a watcher or a schedule that starts a target after a push; today a
person or an agent runs the command), `--native` targets, overlapping a wait with a build, targets on a host
other than GitHub, and other `wait` and `match` kinds. The command and its exit codes are the interface a trigger
would call.

## 5. UX

```
$ git push
idem 0.1.0 · beta @ 3f1c2ab · linux/arm64 · beta-ci@sha256:9ab0…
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
| `idem run [--native] [--keep] [job…]` | Runs jobs on HEAD. A **full** container-mode run writes a run record and, if green, a pass record; if HEAD is already on a GitHub remote it posts the status, success or failure, and reruns a failed `pull_request` ci run (today's `pnpm local-ci`). Partial runs (`idem run unit`) and native runs never post and don't count as the latest run for §6.4. The secrets scan of a run without a push covers `<remote>/<default branch>..HEAD`. |
| `idem attest [sha]` | Posts success from records, if §6.4 allows (idempotent). |
| `idem status [sha]` | Shows the local records and the GitHub status for a commit. |
| `idem doctor [--pull]` | Checks runtime, image pulled, `gh` login and scopes, hooks, trusted posters, ruleset settings, remotes, platform, idem version against `.idem.yml`; one fix per problem. |
| `idem image bump` | Reads the image built for the current image inputs (§8) and writes its index and platform digests into `.idem.yml`. |
| `idem image inputs` | Prints the image inputs hash of the tree; the image workflow calls it, so there is one implementation (§8). |
| `idem image pull` · `idem cache clear` | Pre-pull the image · drop the cache volumes. |
| `idem lock <name> -- <cmd>` | Runs a host command under an `exclusive` lock; lets a repo's own scripts (T2 until the follow-up) share idem's e2e lock. |
| `idem load [--json] [--watch]` · `idem report [--since 7d] [--json]` | Machine load and the queue now (§4.8.9) · what the metrics log says over a period. |
| `idem hook <name>` | Entry points for the git hooks. |
| `idem verify` | The GitHub Actions side (§7.3). |

Exit codes: 0 pass, 1 gate failure, 2 usage/config/precondition error or not tested (§7.1: Docker could not start a
container, or a signal interrupted the run), 3 refused (records can't vouch for this commit, the machine stayed busy past
`limits.queue`, or, with the scheduler on, a job's `timeout` or `limits.run` stopped a job and none failed by itself: too
slow on this machine, not tested, §4.8.5). A hang ends as exit 3 too until hang detection exists; it never passes. An idem older than the pushed commit's `idem:` minimum refuses with exit 2 and the upgrade command.
Newer versions are always allowed: within a status-format and record-format version idem stays compatible, and a
format change bumps the `idem/<n>` prefix with verify accepting both for one release cycle. Older releases stay
installable with `go install github.com/koficodedat/idem/cmd/idem@v0.1` (latest v0.1.z) or an exact
`@v0.1.0`.

**Server-made commits.** "Update branch" on GitHub and Dependabot rebases create commits without a push from
this machine, so no hook runs and `ci` waits for a status. The flow is: `git fetch`, check the branch out,
`idem run` (it posts, §5). With strict up-to-date required, every merge to `main` makes each open PR need this
once before it can merge; that is the price of testing exactly what merges, and it is the same today.

## 6. Records

### 6.1 Storage

Under `<git-common-dir>/idem/` (shared by worktrees, never committed), each written via temp file + rename:
`pass/<sha>.json`, `runs/<sha>/<run id>.json`, `logs/<sha>/<run id>/`. Run records and logs are pruned after 30 days (`retention:` in `.idem.yml`); pass records are kept
(accepted default). The latest full run record of a sha is never pruned, and a config whose `retention` is
shorter than its `attest-window` is a config error, so attestation evidence always outlives the window.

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
  "jobs": [{ "name": "build", "ms": 9400, "outputs": { "dist/": "sha256:51e2…" } }],
  "reusedFrom": "77de01c…"
}
```

**Output checksums.** A job may list `outputs:` paths (`build: outputs: [dist/]`). After the job, idem hashes each
path inside the container: SHA-256 over the sorted relative file paths, each file's mode bits and bytes (symlinks
by target; timestamps and owners ignored). The hashes go in the pass record, the run view (`✓ build 9.4s
dist/ sha256:51e2…`) and `idem status`, and `idem status --compare <record file>` diffs two records, e.g. from an
arm64 and an amd64 machine. They are **reported, not enforced**: idem can't make a build deterministic (D-11), and a
mismatch is information about the build (embedded paths, timestamps, platform-specific bundling), not a failure.
`init` adds `outputs` to the build job.

### 6.3 Reuse

Key = `(tree, image platform digest, idem version)`. Jobs receive only the tree (§4.3, §4.4), so two commits with
the same key give the jobs identical declared inputs. Not in the key, and so outside the claim: the clock (date-
dependent tests), scheduling between parallel jobs, the runtime's kernel, seccomp profile and CPU count, the
content of the `IDEM_CA` file, and network jobs' registry responses beyond the lockfile's hashes. "Same commit, same
result" means same declared inputs; flaky tests stay the repo's problem. Two contract rules follow, stated in the
config docs and flagged by `doctor` where it can: a job whose result depends on the date must be `live: true`;
and a non-live job with `network: true` may only download content pinned by hash (a lockfile install) —
anything else must be `live: true`, or reuse would vouch for content that has since changed.

Lookup: `pass/<sha>.json` for the sha itself, else `by-tree/<tree>` (a small index file pointing at the shas
with that tree), so reuse never scans every record. A record for the same sha, or another sha with the same key, is
reused: the workspace is still exported, then only live jobs and the jobs they `need` run (§3). The record is
trusted only if its file name matches its sha and that commit's real tree equals the record's tree (today's
`trustedRecords`). The `idem:` range in `.idem.yml` keeps everyone on a repo on compatible versions, so reuse and
verify see the same version set.

**Amendment to D-11 (accepted 2026-11-29): no separate gate-config hash.** `.idem.yml` lives in the tree, so the tree
hash already covers it. What the tree does not cover is idem's own version and the resolved platform digest; those
are in the key instead.

### 6.4 Run records and what may be attested

Every run (pass or fail, full or reuse, container or native) writes a run record with its mode, outcome,
live-job results and time. A run that tested nothing writes none (§7.1): one the machine refused (§4.8.5), one a clock
stopped with no job failing by itself, one Docker could not start, and one a signal interrupted. So an interrupted
run never blocks `attest` for its sha. The hook and `idem attest <sha>` post success only when:

1. the **latest full** container-mode run for that sha passed (partial and native runs don't count) — a later failed audit or secrets scan blocks
   attestation even though an older pass record exists;
2. its live jobs finished less than 24 h ago (default; `attest-window:` in `.idem.yml`); and
3. a trusted pass record covers the key.

Otherwise attest refuses (exit 3) and says to run `idem run`.

With the scheduler on (§4.8), a run record also carries the queue wait, each job's CPU ask and grant, its peak CPU
and memory, the host load and other load at admission, jobs that never started, and the outcome class (§4.8.6). A load-affected or resource-failed run is a failed run
for the rules above, and so is a run that a queue limit ended after one of its jobs had failed (§4.8.5).

## 7. Status, verify and trust

### 7.1 Status

Context `idem`. Description, version 1, ≤ 140 characters:

```
success: idem/1 tree=<40 hex> img=linux/arm64 v=0.1.0 93s[ reused=<7 hex>]
failure: idem/1 tree=<40 hex> failed: e2e,audit
```

`img` names the platform; its digest is the one `.idem.yml` lists for it at that commit, and the full digest is in
the pass record. Success is posted by the hook or `idem attest`. Failure is posted by any full container run (pre-push
or `idem run`) on a sha that already exists on the GitHub remote, so a later failure — a newer advisory, or
another machine on the other platform — supersedes an earlier success as the newest status, and verify sees it.
A job that never started because its run ended while it queued (§4.8.5) is not named in `failed:`, nor is one
cancelled because a queue limit ended its run after a job had failed.
A job whose container Docker could not start never started either, and is not named. That is Docker's own error
before the container existed (exit 125), a container left in `created`, or a run whose container state Docker cannot
report (a daemon that cannot be reached) after an exit 125 or an error in Docker's own format: idem cannot claim the
code failed. Only a container that inspect shows started and exited has the step's own exit code. idem's containers run with `--init`, so a
missing command exits 127 and a non-executable one 126 from a container that started: like any step's own 125, 126
or 127, that is the job's failure. An image without `sh` therefore fails the job, which fails closed. With no job
failing by itself, a run with such a job is **not tested**: like a precondition error it writes no run or pass
record, posts nothing, and exits 2, saying what Docker said. Beside a real failure the run is an ordinary failed run
that lists the job as not started. A memory-kill retry whose container cannot start is not tested too, and its
reason keeps the kill: one kill is never the verdict in `enforce` (§4.8.6).

**Clock stops and interrupts are not tested** (0.3.2). With the scheduler on (`observe` or `enforce`), a job stopped by
its own `timeout` or by `limits.run` is not named in `failed:`: the machine's speed is not the code's verdict. With no
job failing by itself, the run writes no run or pass record, posts nothing (an earlier status stands) and exits 3, as
a machine that stayed busy does; the message names the job, how long it ran and the CPU it used of the machine's
cores (§4.8.5). Beside a real failure the run is an ordinary failed run that lists the job as too slow. A job that
hangs is stopped by its timeout and so is not tested too, until idem can detect a hang; the push is still blocked and
no pass is recorded. A run that Ctrl-C, SIGTERM or SIGHUP (a closed terminal, an agent's tool timeout killing `git
push`) interrupts is not tested in every mode: no run or pass record, nothing posted, exit 2. With the scheduler
`off` a clock stop is a failure, as before. If `limits.run` falls while no job works, the run passes when every job
had passed (idem was copying artifacts) and is not tested when the deadline kept jobs from starting and none failed.

A failing pre-push of a sha GitHub doesn't have yet posts nothing (GitHub can't hold a status for it). Posted with the user's GitHub token (`GH_TOKEN`, else `gh auth token`). Post-deploy targets post their own contexts, `idem/<target>` (§4.9); this section's `idem` is unchanged.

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
    with:
      ref: ${{ github.event.pull_request.head.sha || github.sha }}   # .idem.yml at the head, not the merge commit
      persist-credentials: false
  - uses: koficodedat/idem/verify@<sha>   # v0.1.0
    env:
      GH_TOKEN: ${{ github.token }}
      IDEM_TRUSTED: ${{ vars.IDEM_TRUSTED }}
```

GitHub judges required checks on the PR's **head** commit unless something has posted a status on the test merge
commit, in which case it judges the merge commit
([docs](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/troubleshooting-required-status-checks)).
idem posts only on heads, and beta's required `ci` works this way today. `idem doctor` warns if any status
appears on a PR's test merge commit, because the required `idem` context would then never be satisfied.

"The commit" is the PR head (`github.event.pull_request.head.sha`) on `pull_request` runs, never GitHub's
synthetic merge commit: the status is posted on the head, and a head status can't vouch for a merge result it
never ran. What reaches `main` is covered by the ruleset's "require branches to be up to date" (squash-merging an
up-to-date head keeps its tree) plus the `main` route below; `idem doctor` warns when that option is off.

It passes when the newest `idem` status on the commit:

1. was posted by a trusted login: `IDEM_TRUSTED` (comma-separated). Unset: the repo owner if the owner is a
   user; on an org-owned repo, unset fails with "set IDEM_TRUSTED" (an org never posts statuses);
2. names the commit's real tree;
3. names a platform listed under `image.platforms` in `.idem.yml` at that commit;
4. names an idem version at or above that commit's `idem:` minimum, with a status format verify knows; and
5. is `success`.

No registry call: verify never depends on GHCR being up or on old images being kept. On `main` it also accepts the
status on the head of the PR merged as this commit when that head names main's new tree. It polls for 4 min by
default (`IDEM_WAIT`; gamma needed this long, the status lands shortly after the push), then fails with the one
command that fixes it. The decision logic is a pure function ported with its tests from beta's `decide.ts`.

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
2. **Ruleset + CODEOWNERS:** changes under `.github/workflows/`, `.github/CODEOWNERS` itself, `.idem/` and
   `.idem.yml` require a code-owner review (CODEOWNERS must own itself, or a writer could first remove the rule). This controls
   **merging** only: it doesn't stop a PR's own edited workflow from publishing an image. Image publishing has
   its own rules (§8).
3. Residual: a collaborator with write access who is not trusted could both post an `idem` status and edit
   `ci.yml`; layer 2 catches the edit. The ruleset accepts an `idem` status from any source with write access,
   including any installed GitHub App with `statuses: write`; only the verify step checks *who* posted it. On a solo repo (alpha, beta, gamma today) every writer is trusted, so this
   reduces to "the owner can bypass their own CI", which no tool prevents.

`idem init` prints these settings; `idem doctor` checks them. idem changes no repo settings itself.

## 8. Gate images

`idem init` writes `.idem/Dockerfile` (base `node:<.nvmrc>-bookworm` pinned by digest, pnpm via corepack at the
`packageManager` version, the Playwright browsers and OS packages for the repo's Playwright version) and
`.github/workflows/idem-image.yml`. Measured requirements : the Dockerfile runs pnpm once at
build time in a directory whose `packageManager` names the version, because pnpm 12 otherwise downloads its own
binary on first use, which fails without network. The warm-up runs as `node` (after `USER node`), so corepack's and
pnpm's own copies land in node's home, where jobs find them; jobs don't run as root (permission tests can't fail
as root). idem gives the extracted workspace to the image's user. The image workflow's last step checks
`pnpm --version` as `node` with `--network none` on both platforms, in a writable copy of the repo's
package.json and lockfile. `init` writes `timeout: 8m` on the e2e job (measured e2e: 207–375 s).

**Image inputs** are what the Dockerfile uses, declared in `.idem.yml` under `image.inputs`: whole files
(the Dockerfile, `.nvmrc`), `package.json` fields (`packageManager`), and package versions resolved from the
lockfile (`@playwright/test`). `idem image inputs` hashes them (canonical: sorted entries of name + content or
value); the workflow runs that same command, so there is one implementation. The workflow builds
`linux/amd64,linux/arm64` with buildx. Ordinary dependency bumps don't rebuild.

**The image names its inputs.** The workflow builds with the label `dev.idem.inputs=<hash>` (from
`idem image inputs`). The label is part of the image config, so the digest covers it. `idem image bump` reads it
from the attested image and refuses to pin when it differs from the tree's inputs hash, whatever the tag says;
the run-time check (§4.2) does the same against the pulled image. A retagged image therefore can't vouch for
other inputs.

**Tags and trust.** Only runs on the default branch (which use the default branch's own, reviewed workflow) push
the shared tag `inputs-<hash>`, and only those tags are reused to skip a build. PR runs push `pr-<n>-<hash>`,
which nothing else reuses. So a PR that edits `idem-image.yml` can publish an image for itself, but never under a
tag another PR or `main` would pick up, and its pin reaches `main` only through a reviewed merge (layer 2, §7.4). `.idem.yml` stores the hash it was bumped
for, and every run checks it against the tree (§4.2), so a pin can never silently vouch for other inputs.

**A PR that changes image inputs** (a Playwright or Node bump):

1. Push. idem sees the inputs hash differ, runs nothing, posts nothing, and lets the push through (§4.2).
2. `idem-image.yml` runs on that same-repo PR (`pull_request`, plus `workflow_dispatch` for any branch), builds
   the image for the PR's inputs and pushes it as `pr-<n>-<hash>`.
3. `idem image bump` on the branch pins it (it waits for the build if needed); push again; the gates run on the
   new image and post. Merging keeps the pin (a digest never changes). After the merge, main's workflow builds
   `inputs-<hash>` for later PRs; that is a second build of the same inputs, with a different digest, and
   `idem image bump` on main may move the pin to it in a normal PR.

Dependabot and forks can't do steps 1–3 themselves (Dependabot PR runs get a read-only token, forks get no
package write). The owner: run the image workflow on the branch (`workflow_dispatch`), check the branch out,
`idem image bump`, push. For Dependabot, tell it not to rebase that PR afterwards (`@dependabot` commands, or
`rebase-strategy` config), or the bump commit is lost. Two PRs that both bump the image conflict in `.idem.yml`;
whichever merges second is rebased and bumped again, and the inputs check catches a mis-merged pin.

`idem image bump` checks the image's build provenance (`gh attestation verify`, signer = this repo's
`idem-image.yml`) and prints which workflow revision and ref built it. Writing the pin requires that the workflow
file at that revision is byte-identical to the default branch's; otherwise bump refuses and names the
difference, and only `--accept-workflow <sha>` overrides it, recording the override in the commit message. On a
PR that itself changes `idem-image.yml`, that override is the reviewer's signal. Artifact attestation availability
on private repos is to be checked; without it, bump says provenance is unverified.
Pinned digests must stay in GHCR, including the per-platform manifests, which are untagged: no "delete
untagged versions" cleanup on these packages. `idem doctor` warns when a pinned digest is gone.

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
- Details an implementer would otherwise guess:
  - Push selection: every pushed branch must be HEAD. Gates read only the exported tree, but one run tests one
    commit, so a multi-branch push of different commits is refused with the command to push them one at a time.
  - `reference-transaction` also fires on `fetch` and `pull`: idem acts only on remote-tracking refs that moved to
    a sha with an attestable run and no `posted/<sha>` marker, does nothing else, and caps posting at 10 s
    (then it prints the `idem attest` command and exits 0).
  - Job containers run without `--rm` so `docker cp` can copy artifacts; idem removes them after the copy.
  - gitleaks gets `safe.directory=*` via `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_0`/`GIT_CONFIG_VALUE_0`, since it
    runs git itself.
  - A failure description lists failed jobs in config order and is cut at 140 characters with a trailing `…`.
- Releases: GoReleaser on tag → GitHub Releases (darwin/linux × arm64/amd64), checksums, Homebrew tap
  `koficodedat/tap/idem` (D-17).

## 10. Testing

- **Unit, table-driven:** config parsing and errors, DAG planning and live-last ordering, reuse key, attest rules,
  status format/parse, the verify decision, push selection and secrets ranges, lock staleness, the tree tar
  (modes, symlinks, export-ignore ignored). Every case in alpha/beta's TypeScript tests gets a Go counterpart.
- **Integration (`go test -tags docker`):** a temp git repo and worktree, a tiny public image pinned by digest,
  real hooks, and an `httptest` fake of the GitHub API; covers push → run → record → post → verify, reuse with a
  live job's needs, a failed later audit blocking attest, timeout, Ctrl-C and SIGKILL cleanup (orphan reaping),
  the network holder (online, no route out), proxy variables not leaking, hooks with idem missing.
- **Scheduler (§4.8):** pure and table-driven: the admission decision (both pools, ceiling, other load, ramp, grant
  and floor), FIFO across repos, lease and ticket staleness, weight learning (each row of the learned-ask table), the
  run clock pausing while every job queues, outcome classification, report aggregation. Integration
  (`-tags docker`): two concurrent runs from two temp repos queue in order, a SIGKILLed holder's lease is reclaimed,
  an OOM-killed job is a resource failure requeued once, and `observe` never delays a run.
- **CI for idem itself:** idem dogfoods idem once v0 can (bootstrap: plain Actions until then).

## 11. Migrating an existing local CI

Per-repository migration notes are kept outside this repository.

## 12. Roadmap after v0

1. **Post-deploy targets (T2/T3)** — next (D-18, designed in §4.9): steps that wait for a deploy, prove the hosted
   site is this commit and run jobs against it; replaces the repos' own `tiers.ts` scripts.
2. **Local web UI** — near-term (D-13): `idem ui` on localhost, run history across repos, logs, artifacts, re-run.
   Adds the cross-repo index it needs.
3. Scale with the machine: measured parallelism and resource limits.
4. More built-ins (`uses: idem/…`) only when a repo needs one.

## 13. Open questions

- ~~License~~: decided, Apache-2.0 (LICENSE).
- ~~Amendment to D-11~~: accepted, no separate config hash (§6.3).
- Defaults: attest window 24 h and retention 30 days accepted (configurable); parallelism decided by the measurements.
- **Measure first (implementation plan, step 1):** container run time for beta, alpha and gamma (export, install
  from cache, e2e on Linux Chromium/WebKit) against today's 220–361 s; decides the time limits, parallelism and
  whether the `node_modules` volume (§4.3) is needed.
- §4.8 defaults marked Proposed (30 s ramp, 3 s spacing, memory margin, per-type default weights, metrics retention,
  15m queue) are set from the first week of `observe` data (§4.8.10); the grant numbers (floor 25% and 2 cores,
  throttled above 90%, mostly throttled at more than half, step 1.25) from `enforce` weeks.
- To check before implementing: free arm64 Actions runners for public repos (§8); artifact attestations on
  private repos (§8); pnpm's side-effects-cache setting name and behaviour (§4.3).

## 14. Review log

Revisions 2–5 addressed every finding below; items marked *declined* were not adopted, with the reason.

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
| Review pass 1 | Over-engineering | the global index moved to §12 (`outputs` hashing too, then restored to v0 at the owner's request: it is the "same checksums" requirement); verify's registry check removed; `init` drafting from `ci.yml` kept (D-15) |
| Review pass 2 | Pin not tied to the tree's image inputs; PR could pass on the old image | §4.2 inputs check, §3 `inputs-hash`, §8 flow, `idem image inputs` |
| Review pass 2 | Two bumps, Dependabot, forks | §8 owner flow, `workflow_dispatch` |
| Review pass 2 | Migration broke T2 (context, lock); "delete T1" overstated | §11 step 4, Goal 6, `idem lock` |
| Review pass 2 | Time cap unrealistic; pull and lock waits | §3 limits, §4.2 hooks never pull, §4.3 install time, §13 measure first |
| Review pass 2 | pnpm side-effects cache not covered by integrity hashes | §4.3, `init` disables it |
| Review pass 2 | Verify checked out the merge commit's `.idem.yml` | §7.3 checkout `ref` |
| Review pass 2 | Server-made commits; partial runs overriding a success | §5 server-made commits; only full runs post |
| Review pass 2 | `idem:` range made brew upgrades block pushes | §3, §5: a minimum, newer always allowed |
| Review pass 2 | Image squatting via a PR's workflow | §7.4 layer 2 covers `.idem/`, §8 provenance check |
| Review pass 2 | Any app with `statuses: write` satisfies the ruleset | §7.4 stated |
| Review pass 2 | "Same result" overclaims | §6.3 non-inputs listed; §4.6 install wording |
| Review pass 2 | Image `ENV` wording | §4.4 |
| Review pass 2 | Implementer guesses (tree index, partial runs, secrets range, gitleaks config, `docker cp`, truncation, multi-branch, fetch, GHCR cleanup) | §6.3, §6.4, §5, §8, §9 |
| CodeRabbit (rev 2) | Clock not in the reuse key | §6.3: date-dependent jobs must be `live` |
| CodeRabbit (rev 2) | Non-live network jobs could download mutable content | §6.3: only hash-pinned downloads may be non-live |
| CodeRabbit (rev 2) | A later failed run doesn't revoke an earlier success | §7.1: full runs post failure on shas GitHub has |
| CodeRabbit (rev 2) | Required check judged on the test merge commit | §7.3: only if it has a status; idem posts on heads; `doctor` warns |
| CodeRabbit (rev 2) | CODEOWNERS must own itself | §7.4 layer 2 |
| CodeRabbit (rev 2) | Bootstrap for image-input changes | Already in rev 3: §4.2 inputs check lets the push through, §8 flow |
| CodeRabbit (rev 4) | `node_modules` volume keyed only by lockfile could carry stale install output | §4.3: key covers every install input; private copy per run |
| CodeRabbit (rev 4) | `@v0.1.x` is not a valid Go version query | §5: `@v0.1` or `@v0.1.0` |
| CodeRabbit (rev 4) | CODEOWNERS doesn't stop a PR's workflow publishing an image | §7.4 claim narrowed; §8 PR-scoped tags, bump checks the workflow revision |
| CodeRabbit (rev 5) | Seed volume ignored install env; install outputs outside `node_modules` | §4.3: seed only pre-fills, install always runs, env in key |
| CodeRabbit (rev 5) | Retention shorter than attest window loses evidence | §6.1: latest full run never pruned; config error |
| CodeRabbit (rev 5) | Retagged image could pass bump | §8: `dev.idem.inputs` label checked by bump and at run time |
| CodeRabbit (plan PR) | `node_modules` seed could skip lifecycle scripts / keep stale root-script output | §4.3: seed dropped; measured installs are 5–10 s |
| CodeRabbit (plan PR) | Reaping a shared Docker context could remove another host's objects | §4.3: `idem.host` label; only this host's objects |
| CodeRabbit (plan PR) | Reaping must not remove persistent cache volumes | §4.3: only `idem.run`-labelled objects are reaped; caches carry `idem.cache` |
| Task 0 measurement | `--network none` makes Chromium report offline (78 gamma e2e failures) | §4.4: network holder |
| Security review (Task 6) | One shared internal network let runs reach each other | §4.4: a network holder per run |
| CodeRabbit (plan PR) | `--internal` network still reaches host services via the gateway | §4.4: per-run network holder; measured |
| Task 0 measurement | pnpm 12 downloads its binary at first use; jobs ran as root; no build marker | §8 Dockerfile bakes pnpm, `USER node`; §4.4 `IDEM_TREE` |
| Security review (Task 8) | A committed `ca:` path let a PR mount any host file into jobs | §4.4: `IDEM_CA` host setting; outputs/artifacts must stay in the workspace |
| Post-deploy migration | A comment wait counted anyone's comment; `match: health` could not require `ok: true` | §4.9: `author:` required on a comment wait; `health` `expect:` |
