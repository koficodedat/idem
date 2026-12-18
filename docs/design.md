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
        then rerun any failed `pull_request` or `pull_request_target` ci run on that sha

GitHub Actions (ci.yml, the required `ci` check)
  └─ uses: koficodedat/idem/verify@<commit sha>
        polls for the `idem` status (default 4 min), checks poster ∈ trusted, tree, platform, version
        a trusted `pending` ends the poll at once: the check fails and is rerun after a pass (§7.3)
```

The push itself is blocked while the gates run, as today. A run that fails or is interrupted never posts success.

In a repo registered with the hub (`idem hub add`), steps 1 to 5 happen in the hub instead: the hook submits the
commit and returns, and the hub posts the status when its run ends. A push to the default branch still waits for the
verdict. `IDEM_SYNC=1 git push` gates synchronously as above. See §4.10.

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
    heavy: true                 # optional: the heavy lane, one heavy job at a time (§4.8.4); else learned from its CPU work
    timeout: 7m
    hang: 3m                    # optional: no output and no CPU use this long is a hang (§4.8.6); default 3m, or off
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
  run: 9m                       # the push's budget: wall time from the run's start, waits included, the image pull not (§4.8.5); default 9m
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

`idem init` drafts this file from the repo and, if present, from `.github/workflows/ci.yml`'s plain `run:` steps — a
starting point, not a promise of identical behaviour. What it reads depends on the **profile**, the kind of repo it
sets up. Profiles are compiled into idem and exist only at init time and in `idem image check`: the engine never
learns them, and `.idem.yml` has no `profile:` key.

- `pnpm`: found by `pnpm-lock.yaml` at the repository root. Reads `.nvmrc`, `package.json` (`packageManager`,
  scripts) and the lockfile.
- `generic`: for a repo with no known marker, or with `--profile generic`. Writes the skeleton: the image block, the
  environment, the live `secrets` job, and one placeholder job `check` that **fails on purpose** ("no checks are
  defined yet"). A placeholder that passed would post a green `idem` status that vouches for nothing. Edit
  `.idem.yml` to run your checks, and add what they need to `.idem/Dockerfile` (a Debian base pinned by digest, a
  non-root `gate` user).

Choosing: `--profile <name>` skips detection but the profile must still fit (`--profile pnpm` without a lockfile is an
error; `generic` always fits). Without it, init looks at the root only. One match is used, and init says why
(`profile pnpm (found pnpm-lock.yaml)`). No match is `generic`. Several matches are asked about on a terminal; with no
terminal (a hook, an agent) init exits 2 and names the `--profile` choices. It never guesses, because a wrong guess
writes a gate that passes while testing half the repo. A marker that is there but unusable (an `.nvmrc` that is not an
exact version) is an error naming the fix, not a quiet fall back to `generic`.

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
  ended (no record, nothing posted). A job with no output and no CPU use for its `hang` window is stopped earlier
  (§4.8.6): a failure with the network off, not tested with it on. With the scheduler `off` a clock stop is a
  failure, as before, and there is no hang detection. An `install` job that its own timeout stops is tried once more
  with twice the timeout before it is not tested (§4.8.5).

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

> The hub (§4.10) runs its jobs through this scheduler and adds a durable queue of runs in front of it. Waits there
> have no `limits.run` or `limits.queue`; a hub run has no push to block.

> Added after v0.1.1. A minor update: nothing in §12 changes. Items marked **Proposed** are choices not yet
> measured; section 4.8.10 says how they are decided.

**What changed in 0.4** (owner, 2026-12-06). Admission no longer reads CPU load. From 0.2 to 0.3.2 a container job
was admitted, and in 0.3 its CPU quota was sized, from a moment's reading of the load that is not idem's. On a shared
workstation that reading never settles: in a week of one machine's metrics log, other load never fell below 1.4
cores and its median was 3.9. So a large job either waited for room that never came (0.2) or ran every time with a
reduced quota fixed for its whole life (0.3). The quota cost time and said nothing about the code, and the clocks then
turned the lost time into failures. 0.4 keeps what was sound: the daemonless lease store and its tickets, the
measurement, the metrics log, `idem report`, `idem load`, the memory rules and the exit codes. It replaces the CPU
policy. A job starts when its memory fits and, if it is **heavy**, when the heavy slot is free (4.8.3). Heavy jobs run
one at a time, in one FIFO across the machine, under a fixed CPU quota at the ceiling and a lower CPU weight. Light jobs
never wait for CPU (4.8.4). CPU load from outside idem is still measured. It sizes `IDEM_CPUS` and labels failures in
the report; it never delays a job. `limits.run` counts wall time again in every mode, so a push waits at most
`limits.run` (4.8.5). idem now tells a hung job from a slow one (4.8.6). Removed: reduced CPU grants, the CPU floor,
the CPU part of the ramp, the learned CPU ask with its tuning signals, and the run clock that paused during waits.
The measurements behind these choices are in 4.8.4.

History. The 2026-12-05 grants amendment let a container job whose whole CPU ask did not fit start with a reduced
grant, and made the `enforce` run clock count only working time. 0.4 replaces both. 0.3.2 made a clock stop or a
signal **not tested** (§7.1); that stands.

**Upgrading from 0.3.** No config change is needed unless a job or a post-deploy step waits silently for 3 minutes
or more.

- The hang rule (4.8.6) applies in `observe` too. A job with no network that is silent for 3m on purpose now fails:
  set `hang:` (which raises `idem:` to 0.4). A post-deploy `run:` step silent for 3m ends the target as
  `not tested: no progress`; wait for a URL with `wait: {url: …}`, or move the step into a job with `hang:`.
- `scheduler:` keeps its values and its default, `observe`; `enforce` stays opt-in. The new verdict rules (the hang
  rule, 4.8.6) apply in both, as the 0.3.2 clock rule does.
- `.idem.yml`: `weight: {cpu: …}` is accepted and ignored; `weight: {mem: …}` still pins the memory ask and never
  sets the lane: a job with only that is light until its passed runs reach 600 core-seconds (4.8.4), unless it sets
  `heavy:`. The new keys `heavy:` and `hang:` are optional, and a repo that uses them
  raises its `idem:` minimum to 0.4. idem 0.3.2 rejects either key with "field … not found" and no upgrade message,
  so that repo's pushes fail on a machine that still runs 0.3.2 until it is upgraded.
- **Lane history is per repo directory.** A job's learned lane is keyed by the repo's directory name, so the first
  e2e run in a new worktree is light until that directory has passed runs. Put `heavy: true` on every e2e job.
- User config: `ceiling` and `queue` keep their meaning for memory and waits; `ceiling` also sets the heavy quota.
  `heavy-lane` is new. idem 0.3.2 reads the user config strictly: with a `heavy-lane:` line it prints `ignoring the
  idem user config: … field heavy-lane not found` and runs on the defaults, so a machine set to `enforce` silently
  runs 0.3.2 in `observe`. Add the line only after no 0.3 idem remains. `idem lock --cpu` is accepted and ignored;
  `--heavy` is new.
- In `enforce`, `limits.run` now counts waits. A repo that leaned on the paused clock may see more runs end "out of
  push time"; raising `limits.run` trades that against the agent tool budget (4.8.5, 4.8.12).
- Lease files, tickets and metrics lines written by 0.3 read as 4.8.1 and 4.8.9 say. The learned CPU asks in old
  metrics lines are no longer used.

Pushes from several repos and worktrees run on one machine that also runs everything else. Observed 2026-12-02
(reported by two adopting repos, not yet checked against logs): at 1-minute load 20–40, gamma runs were
cancelled at the 9m limit (5 of 7 pushes) and unrelated e2e tests timed out at about 35 s against 3–10 s on a quiet
machine; one repo's phone e2e failed on timing and also failed on unchanged `origin/main`; two idem runs at once
both lost. Part of that load was not idem's (agents running Playwright on the host). Before §4.8, `exclusive`
serialized one named job, `--parallel` applied per run, jobs had no CPU or memory limits, and time spent waiting
for a lock counted against `limits.run`.

**Decisions** (owner, 2026-12-03, amended 2026-12-06): daemonless first, measure before enforcing; the machine is
shared, so load that is not idem's is measured and treated as "other". Other memory, swap and memory pressure count
in admission. Other CPU load is recorded and never delays a job (amended 2026-12-06). Ceiling 85%: of each pool's
memory for admission, and of the Docker VM's CPUs for a heavy job's quota. One heavy job at a time on a workstation
(2026-12-06). A run that cannot get the machine in time blocks the push. Stay inside Docker's current VM allocation
(idem never resizes it). No retry of a verdict, no reuse of passed jobs after a cancelled run, and no flaky-test
flag (decided from the first report).

#### 4.8.1 State

Under `~/.local/state/idem/sched/` (the existing locks stay in `locks/`), written via temp file + rename:

```
admit.lock              the admission critical section (atomic hard-link create, as §4.5)
tickets/<seq>-<id>      one per waiting job; seq is a counter taken under admit.lock
leases/<id>.json        one per running job, native run, or `idem lock` holder
samples.json            the last machine sample, written by whoever sampled last
last-admit-<lane>       stamped by each admission in that lane, for the lane's spacing (4.8.3)
last-admit              stamped by every admission; read only by idem 0.3, for its own spacing
```

A **lease** records id, repo name, sha, job, pid, run label, lane (`heavy` or `light`, 4.8.4), memory ask, CPU
quota (heavy container jobs only), admitted-at, heartbeat-at and the job's measured cpu and mem. A ticket records its
lane too. The holder rewrites heartbeat and measurements every 5 s. A lease is stale only when its pid is gone
**and** no running container carries its run label (the §4.5 rule). A ticket is removed once its waiter's pid is
gone: a waiting job has no containers of its own. A ticket whose pid lives but whose process started after the
ticket was written (its `Since`) is a reused pid and is removed too; where process start times cannot be read, the
6-hour rule bounds it. Both times are wall-clock, so a machine asleep while a job waits changes nothing (a wall-clock
deadline would have reaped a live waiter after a sleep). A waiter never removes its own ticket; if something else
does, the waiter takes a new place at the back of its lane, so no job starts without admission. Tickets written by
0.3 carry the same fields and are read the same way.

**Mixed versions during an upgrade.** A 0.4 lease leaves `Ask` and `Grant` zero and writes `Weight` as the quota
for a heavy lease (10.2 cores on a 12-CPU VM at 85%; a native or `idem lock --heavy` lease writes the same cap,
though nothing limits it), else 1 core, and the memory ask. 0.3 reads a lease with zero
ask and grant by its weight during the 30 s ramp, and by what it measures after that, so a busy heavy job keeps a
0.3 job waiting. A heavy job that is idle for a moment after its ramp (between steps, or waiting on a server it
started) does not: 0.3 can then admit a large job beside it, and the two overlap. 0.3 has no lanes, so no rule
written by 0.4 can stop that. **The one-heavy-job rule holds only once no 0.3 idem remains on the machine:** with
`scheduler: enforce`, upgrade every idem a pushing shell can find before relying on it. While both run, the queue is
one FIFO to 0.3, so a light job can wait behind a heavy ticket. A lease written before 0.4 has no
lane: 0.4 reads it as heavy when its CPU ask or grant (or, older still, its weight) is at least half the Docker VM's
CPUs, and as light otherwise. The ask counts too, so a 0.3 job running on a reduced grant still holds the heavy slot. A
ticket with no lane is light. The git hooks find idem on `PATH`, so mixed versions last until every shell and agent
that pushes finds the new idem, not only while runs are in flight.

#### 4.8.2 Pools and "other" load

Two pools, both measured on every admission attempt and every 5 s while a lease is held:

| Pool | Capacity | Used |
|---|---|---|
| Docker VM | `docker info`: CPUs and memory of the VM | container stats, summed over all containers in the VM |
| Host | cores and RAM of the machine | macOS: `sysctl`, `vm_stat` (page size read from its header; it is 16 KiB on Apple Silicon), `memory_pressure`'s free percentage and the swap-out rate. Linux: `/proc/stat`, `/proc/meminfo`, PSI when present |

**other = used − the part of used that idem's leases account for.** It covers dev servers, browsers, simulators,
agent sessions and anything else. Free memory is derived from measurement each time, never from a stored budget.
idem does not signal or limit processes it did not start; it only waits for memory.

**Other CPU load never delays a job** (since 0.4). It is measured and recorded: in the metrics log, in `idem load`,
in the load-affected label (4.8.6), and in the size of `IDEM_CPUS` (4.8.4). Given the same leases and the same
memory readings, no CPU reading changes whether or when a job starts. The reasons: on a workstation the reading never
settles (a week's minimum was 1.4 cores), so waiting for it is waiting forever; and inside Docker Desktop's VM a
container's CPU reading does not show host contention at all (4.8.4, measured), so a VM figure cannot say what a job
will get.

CPU "used" is utilisation over an interval of at least 1 s, never the load average (which is recorded, not
decided on). On macOS, memory "used" is `100 − free%` from `memory_pressure`, plus the swap-out rate over the
last interval; the kernel's pressure level only blocks admission at critical (4). A Mac that has run for days sits
at level 2 (warning) even when idle: the owner's Mac, near idle on 2026-12-03, had 12 cores, 32 GiB, 76 MB unused,
16 GB in the compressor and level 2. Using level 2 as a gate would admit nothing. **Proposed.**

Limits of this: other load can rise after a job is admitted. Container memory limits (4.8.4) and the failure
classes (4.8.6) bound the damage; they cannot prevent it. Other CPU load slows a job; since 0.3.2 a job a clock
stops for that is not tested, never failed (4.8.5).

#### 4.8.3 Admission

Every job is **heavy** or **light** (4.8.4). There are two queues, the **heavy lane** and the **light lane**, each
FIFO by ticket across repos and worktrees.

1. A job takes a ticket in its lane and waits.
2. Under `admit.lock`, the head ticket of each lane is admitted when all of these hold:
   - **Memory fits**, all or nothing, as before: `used + ask ≤ ceiling × capacity` in every pool the job loads (the
     Docker VM and the host for a container; the host for a native run or `idem lock`), with other memory counted.
     Memory cannot be throttled: a container over its memory limit is killed, not slowed.
   - The host's memory pressure is below critical and its swap-out rate is at most 64 MiB/s, as before.
   - **For a heavy job:** fewer heavy leases are held than `heavy-lane` allows (default 1, user config, 4.8.8).

   No CPU reading enters the decision: not the host's, not the VM's, not idem's own.
3. A job whose memory ask alone exceeds the ceiling is admitted only when no other lease is held, and says so, as
   before. While either lane's head waits as oversized, the other lane admits nothing new (wait kind
   `oversized-drain`), so the machine can empty and the oversized job cannot starve behind short jobs.
4. A job admitted a moment ago has not shown its memory in the samples, so for its first 30 s its lease counts as
   `max(measured, memory ask)`; after that it counts as measured. A heavy lease counts as `max(measured, memory
   ask)` for its whole life: heavy jobs are long and reach their peak late. Each lane spaces its own admissions:
   light ones at least 1 s apart, heavy ones at least 3 s apart. **Proposed:** 30 s, 1 s and 3 s.
5. Waiters poll with backoff (1 s up to 5 s), and re-check when a lease disappears.

**Why the spacing can be short.** The spacing comes from 0.3, where a new job's CPU load had to show in the host
sample before the next decision. Admission no longer reads CPU, and it does not wait for a new job's memory to show
either: the job's lease counts at its whole memory ask (point 4), and every later decision reads the lease files
under the admit lock. So admissions decided close together, even on one reading, cannot fill a pool past the ceiling:
the k-th decision counts the k − 1 before it at their asks, and N light jobs asking X each within one second are
admitted only as far as N × X fits, the same as one job asking N × X. A test decides ten 3 GiB jobs in a row on one
reading with no spacing at all and admits exactly as many as fit. What no spacing bounds is memory outside idem that
grows between decisions, and a job that goes past its ask (a guessed ask sets no container limit, 4.8.4); 1 s and 3 s
leave both the same, and the ceiling's margin and the memory limits cover them. The light lane's 1 s keeps the rate of
light admissions low, at most six on one reading (a reading serves for 5 s, both ends included). The heavy lane keeps 3 s: heavy jobs are the large ones, and with
`heavy-lane: 1` the slot, not the spacing, is what a heavy job waits for. Each lane counts from its own last
admission, so a stream of light jobs a second apart cannot keep a heavy head from ever seeing its 3 s, and a heavy
admission holds no light job back. A lane's stamp dated in the future (the wall clock stepped back) counts as a
spacing ago, so the step never holds a lane. Every admission still stamps `last-admit`, from which an idem 0.3 on the machine
spaces its own.

**The reading behind a decision.** A decision reads one machine reading: a sample, and what each lease had measured
just before it, so a lease never reports memory the sample does not show. The reading is at most 5 s old, counted
from the end of its sample (**Proposed**), on both the monotonic and the wall clock: on a Mac the monotonic clock
stops while the machine sleeps, so a reading taken just before a sleep would read as a moment old after it wakes. A
wall clock stepped back leaves the monotonic age to decide. The run's monitor reads the machine every 5 s and keeps
its reading for the run's waiters; a waiter decides on that reading while it is fresh enough, and otherwise samples the machine itself,
outside the admit lock: before the monitor's first reading, after a partial one (Docker not answering), and after a
refused decision when no newer reading has come, since each decision reads the machine anew. Within the 5 s:

- **The lease list is never stale, and the ramp is judged at the reading's time.** The lease files are read again
  under the admit lock for every decision. A lease admitted after the reading, by this run or any other, counts at
  its whole memory ask (point 4), and one released since counts in the reading's memory only, which errs on the safe
  side. The 30 s ramp is judged at the time the reading's sample started, not at the decision: a light lease that was
  25 s old then and is 31 s old now has memory the sample cannot show, so it still counts at its ask.
- **Memory that is not idem's can be missed.** What another process took in the reading's age, and during the sample
  itself (host memory is read at its start, and a sample takes about 3.5 s on a Mac), is not in the decision. A
  sample of the waiter's own has the same blind spot for its own length. The ceiling's margin and the container
  memory limits (4.8.4) cover it, as they cover other memory that grows after any admission (4.8.2).
- **The pressure and swap gates read the same reading.** They exist to stop admitting into a host that is already
  thrashing, a state that lasts far longer than 5 s, and every later decision reads it until a reading shows it gone.
  A fresh reading only for them would cost a sample again, which is the cost this rule removes.

5 s is the monitor's poll interval, so a running monitor nearly always has a reading that fresh, and the same bound
holds for a sample a waiter takes itself, which can be up to 5 s old by its decision too. The hang rule's `HostFresh` (30 s, 4.8.6) is longer
because it judges a job, not an admission. **Known cost:** the run's first admission still takes a sample of its own
(about 3.5 s on a Mac) while the monitor takes its first, and in `enforce` that time counts against `limits.run`
(4.8.5). A cheaper memory-only sample is a candidate for a later 0.4 release.

**A light job never waits for the heavy slot.** It can still wait for memory, including memory a heavy job holds,
behind a light head that waits for memory, and for an exclusive lock it shares with a heavy job. The lanes are
separate: a heavy head waiting for the heavy slot holds back nothing in the light lane. Within a lane there is no
backfill: a head waiting for memory holds back the jobs behind it in its lane. **Proposed** until the report shows
a need.

The run clock and the queue limit are in 4.8.5.

**Edge cases.**

- **Two heavy jobs of one run** (`--parallel`): the second waits for the first, like any other heavy waiter. The
  run's own leases count as used memory.
- **An exclusive lock and the heavy lane.** A job takes its exclusive lock (§4.5) before its ticket, never after.
  So a lane holder never waits for a lock that a lane waiter holds, and the two cannot deadlock.
- **A heavy head waiting for memory.** Light jobs keep starting while it waits, so a stream of light jobs can delay
  it. Light jobs are short, and the head's wait is bounded by the run's time (4.8.5). The report counts heavy waits
  whose last reason was memory (4.8.9); a memory reservation for the heavy head comes only if that shows.
- **A retry after a memory kill** (4.8.6) asks for 1.5 times the memory and keeps its lane.
- **A holder that is gone.** A waiter that finds a lease whose pid is gone but whose containers still run reaps them
  (§4.5) before it waits again. Before 0.4 only a run's start reaped, so a killed idem's container could hold the
  heavy slot until it ended by itself.
- **Native runs and `idem lock`**: 4.8.7.
- **Post-deploy targets** (§4.9): the jobs of a target's `jobs` steps and its `run` steps are admitted the same way.
  A `wait` step holds no lease.

#### 4.8.4 Lanes, memory asks and container limits

**Heavy or light.** A job is heavy when its `.idem.yml` entry says `heavy: true` and light when it says
`heavy: false`. Otherwise it is heavy when the median CPU work (`workCpu`, in core-seconds, 4.8.9) of its last 10
**passed** container runs is at least 600 core-seconds (10 core-minutes). **Proposed.** Only a passed run did all
its work: a failed run may stop at its first failing test, and a run that a clock, a signal or a hang stopped did
only part. A line without `workCpu` (older than 0.3.2) uses its mean CPU times its duration, and is left out when it
has no mean. A job with no passed run is light. The history is keyed by the repo's directory name, so the first e2e in a new
worktree is light until that directory has passed runs; declare `heavy: true` on e2e jobs. End-to-end suites are well above 600 core-seconds; install, lint,
typecheck and most unit jobs are well below. CPU work read inside Docker Desktop's VM reads high when the host is
busy (below), so a job near the line can change lanes from run to run; `heavy:` pins it. The key is optional, the
file stays `version: 1`, and a repo that uses it raises its `idem:` minimum (§5), because older idem rejects unknown
keys. `idem init` writes `heavy: true` on the e2e job it generates.

**Memory ask.** As before: `weight: {mem: 4g}` pins it; otherwise it is the p90 of the job's peak container memory
over its last 10 runs (4.8.9); with no history it is 1 GiB. **Proposed.** The `cpu` part of `weight:` is still
accepted and is ignored since 0.4; `idem doctor` says so, and the repo may drop it once its `idem:` minimum is 0.4.

**Container limits** (`enforce` only; `observe` sets none):

| Job | `--cpus` | `--cpu-shares` | `--memory` |
|---|---|---|---|
| Heavy | ceiling × the VM's CPUs (10.2 on a 12-CPU VM at 85%), rounded down to 0.01 core; left out when that is the whole VM (`ceiling: 100`) | 512 (cgroup v2 weight 59 with runc 1.5.1) | 125% of the memory ask |
| Light | none | none: Docker's default, 1024 (weight 100) | 125% of the memory ask |

A guessed memory ask (no declaration, no history) sets no `--memory`, as before. **Proposed:** the 512 weight and
the 125% margin. Rounding `--cpus` down to 0.01 core keeps the value Docker accepts (since 0.3.1).

**Measured** on 2026-12-06: a 12-core Apple Silicon Mac, Docker Desktop 29.8 with a 12-CPU VM, cgroup v2. Each
container ran busy-loop threads; its CPU was read from its own `cpu.stat` against the VM's clock over 8 to 30 s. A
stray host process used about one core throughout. Host-thread figures are their own CPU time.

| Case | Result |
|---|---|
| 12 busy threads, no limit, nothing else running | 11.7 cores |
| The same with `--cpus 10.2` · `--cpus 4` | 10.2 · 4.0 cores: a quota is exact and leaves idle cores unused (1.5 here) |
| The same with `--cpu-shares 512` or `2`, alone | 11.6 to 11.7 cores: a weight limits nothing when nothing competes |
| Docker's mapping on cgroup v2 (runc 1.5.1, in Docker Desktop 29.8.2) | `--cpu-shares` 1024 → weight 100 (the same as no flag), 512 → 59, 2 → 1. Older runc maps linearly: 1024 → 39, 512 → 20, so a light job (no flag, weight 100) wins about 5 : 1 against a heavy one there, not 1.6 : 1 |
| 12 threads at weight 59 beside 12 threads at weight 100 | 4.5 and 7.3 cores (1.6 : 1) |
| 12 threads at weight 59 beside 2 threads at weight 100 | 9.6 and 2.0: the small job gets all it asks for, the large one the rest |
| 12 threads beside 2 threads, equal weights | 9.7 and 2.0: a job under its fair share gets it with no weight at all |
| 12 threads under `--cpus 10.2` beside 4 threads | 7.9 and 3.9 |
| 12 threads, no limit, plus 6 busy threads on the host | the container still reads 11.3 to 11.8 cores and `cpu.pressure` 1 to 4%; the host threads get 2.7 to 3.7 of their 6 cores; host idle 0% |
| The same with `--cpus 10.2` · `--cpus 8` | the host threads get 3.8 to 4.0 · 4.2 to 4.5 of their 6 cores |
| 12 threads, no limit, no host load | host idle 0.4% |
| An idle container (`sleep`) · a `sleep 1` loop | 0.0004 · 0.0009 cores; `docker stats` 0.00% · 0.05% |
| `--cpus 4.9`, 12 threads | `cpu.stat` 4.90 cores; `docker stats` 500 to 519% |

What follows from it:

1. **A quota is a cap, not a share.** At the ceiling it costs a heavy job about 13% of the VM on an idle machine
   (11.7 → 10.2 cores). It is also the only lever that gives the host's own work more CPU: 0.6 of a core more out of 6
   at 10.2, 1.0 at 8. Heavy jobs keep a static quota at the ceiling: the same on every run, and set by the owner
   through `ceiling`. A machine that runs nothing else can set `ceiling: 100`, and the quota goes; that also lets
   admission fill each pool's memory to 100%, with no margin for a job that grows past its ask. Such a machine may
   rather keep `ceiling: 85` and accept the quota.
2. **Weights act only under contention and only inside the VM.** They cost nothing on an idle VM. They rank idem's
   containers against each other and against other containers in the VM, and cannot rank against host processes:
   macOS schedules the VM's threads like any others. A light job that wants less than its fair share gets it with
   or without a weight. The heavy job's lower weight matters when a light job wants more than half the VM (a unit
   runner that starts a worker per core); then the light job, which a push waits on, wins 1.6 : 1.
3. **The VM cannot see host contention.** A container reads about 11.5 cores of 12 whatever the host does, its
   pressure barely moves, and the host's idle reading is near 0 whenever one heavy job fills the VM. Neither figure
   can tell idem whether a job was starved. No verdict depends on one (4.8.5).
4. **"No CPU use" is a sharp signal.** An idle or waiting container uses under 0.001 cores and a working one tenths
   of a core or more. Hang detection uses it (4.8.6).

**`IDEM_CPUS`.** In `enforce`, a container job's steps get `IDEM_CPUS`: the whole cores free under the heavy quota
when the job starts, `floor(ceiling × VM CPUs − other host CPU − the measured CPU of idem's other running jobs)`,
at least `min(2, floor(ceiling × VM CPUs))` and at least 1, at most `max(1, floor(ceiling × VM CPUs))` (10 on a
12-CPU VM, 1 on a 1-CPU VM).
It is advice, not a limit. `init`'s e2e step passes it to `--workers "${IDEM_CPUS:-2}"`, so a test runner starts
about as many workers as there is room for. Each worker then stays near one core, and tests with wall-clock timeouts
inside them are less likely to time out on a busy machine; the container may still use cores that free up later.
This is the one place CPU load from outside idem reaches a job, and it never delays one. The metrics line records
the value. `observe` does not set it (a job sees nothing new). Native steps and `idem lock` commands do not get it
(4.8.7). A repo's own `--workers` is kept.

#### 4.8.5 Waiting, refusing and the run clock

While queued the live view shows what the job waits for: "e2e: queued for the heavy lane behind gamma e2e @ 3f1c2ab
(2m10s), position 2", "unit: queued behind gamma lint @ 3f1c2ab, position 2", or "e2e: vm mem: 9.1 GiB in use +
6.0 GiB wanted is over the 85% ceiling (14.9 GiB)"; `idem status` shows the same after the job and commit ("queued:
alpha e2e @ 1111111, position 2: …"). When **other memory alone** leaves less than the job's memory ask in some pool (no idem
job ending would let it in), it says that instead: "e2e: other load on the host is 25.1 GiB, the ceiling 27.2 GiB;
this job needs 4.0 GiB". The line is printed when its kind or the holders change, not on every poll; `idem load`
shows the live figures. **Proposed.**

A job still queued after `limits.queue` (default 15m; each wait for memory, the heavy lane or an exclusive lock has
its own) is **refused with exit 3** ("machine busy"). In a push run `limits.run` usually ends the wait first (below);
`limits.queue` is what bounds a post-deploy target's waits, and a repo may set a shorter one. The run's working jobs
are stopped, the push stays blocked, and the message names the holders, the other memory in each pool, the job's
memory ask, and an estimate from the holders' typical durations. It is never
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

**The run clock.** `limits.run` (default 9m) is the push's time budget: wall time from the start of the run, in
every mode, as one timer started when the run opens (no generation guard and no "nothing is working" guard: they
existed only for the paused clock). Waits for memory, for the heavy lane and for exclusive locks count (with the
scheduler `off` only lock waits exist, and they always counted); so does the time a job spends waiting for the admit
lock and for its admission (4.8.3, known cost). A run whose deadline falls when every job had passed still passes
(`allPassed`, below). The image pull stays outside it
(§4.2). `limits.run` does not apply to post-deploy targets; their own `timeout` bounds them (§4.9). Since 0.4 the `enforce` clock no longer pauses while every
job of the run is queued. It paused so that a queued job could not be failed by the deadline; since 0.3.2 a
deadline stop is not tested, so that reason is gone. And the paused clock let a push take `limits.run` of work plus
`limits.queue` per wait, past the 10-minute agent tool budget the 9m default exists to protect (§3). A job still
queued when the deadline falls is recorded as **not started** and is never named in the failure status.

**A clock stop is not tested** (0.3.2, unchanged). In `observe` and `enforce`, a job stopped by its own `timeout` or
by the run deadline is **not tested**, not a failure, and is never named in `failed:`. How long a job takes depends on
the machine (its other load, the CPU it got) as much as on the code, so the clock says how fast the machine was, not
whether the code works. With no job failing by itself, the run is refused like a machine-busy one: exit 3 from the
hook and `idem run`, no run or pass record, nothing posted (an earlier status stands), and only the metrics log
hears of it (outcome `not-tested`, with `stop: timeout` or `stop: run-deadline`). The message says what each
unfinished job was doing:

- stopped by its own timeout: "not tested: too slow on this machine: e2e reached its 8m0s timeout, ran 8m0s with
  5.9 of 12.0 cores" ("CPU use unknown" when no sample was taken);
- working when the run deadline fell: "not tested: out of push time (limits.run 9m0s): e2e ran 4m10s with 7.1 of
  12.0 cores";
- waiting when the run deadline fell: "not tested: out of push time (limits.run 9m0s): e2e waited 6m10s for the
  e2e lock, held by beta e2e @ 3f1c2ab, and never started" (or "for the heavy lane behind …", "for its turn, queued
  behind …", "for memory: …", or, when it waited for nothing else, "for admission, spaced 1s apart", 3s for a heavy
  job).
  Before 0.4 this case said "too slow on this machine", which blamed the machine's speed for a wait.

Several unfinished jobs are listed in one message, separated by "; ". The message ends "; nothing was recorded or
posted", and, when a clock stopped a working job, "; if it stops on a quiet machine too, it may be hung: see its
log".

**An install job is tried again once.** A job named `install` with `network: true` fetches packages, so a slow
network, not the code, decides how long it takes. The job's timeout is never learned from past runs: it is the job's
own `timeout:` in `.idem.yml`, else `limits.job` (5m), so a repo that set a tight one after some fast installs gets
`not tested: install too slow` on the first slow network day. When such a job ends because its **own** timeout fell,
idem removes the containers of that attempt (by their run labels) and runs it once more with twice the timeout, at
most 20m. Both the log of the job and the run's progress say so: "install timed out after 4m0s, retrying once with
8m0s". A second timeout ends the job as before ("not tested: install too slow"), with the retry's timeout as the limit
it names. The retry is not made for a stop the run ended (limits.run, Ctrl-C or a signal, a queue limit), for a hang,
for a job that failed by itself (a failing install is a real failure), or when the timeout is already at the cap.
It is made in every scheduler mode, for hub runs, `idem run`, the hooks and post-deploy `jobs` steps alike, because
they share the runner. The first attempt keeps its own metrics line (`stop: timeout`), so the report still counts the
slow attempt. The retry's budget still sits inside `limits.run`: a retry the push clock ends is "out of push time".
The hub's own requeue of a not-tested run (4.10) is a separate, later step.

A job that fails by itself beside a stopped one makes an ordinary failed run (exit 1, failure posted naming only
that job); the last line lists the stopped job as "not tested" and the run record lists it under `slow`. The stopped
job's log tail and path are shown, as for a failed job. When the run deadline falls while **no job works**, the
same rule holds: if every job had passed and idem was only finishing the last one (copying its artifacts), the run
**passes**; if the deadline kept jobs from starting and no job failed, the run is **not tested** (`stop:
run-deadline`). With the scheduler `off` a clock stop stays a failure, wherever it falls.

**A clock stop is never a failure in 0.4, whatever CPU the job had.** The 2026-12-06 design review proposed making
a timeout a failure when the job had "the CPU it could use" for at least three quarters of its run. On Docker
Desktop no reading can tell that (4.8.4, point 3): a busy host does not show inside the VM, and host idle is near 0
whenever the job itself fills the VM. A rule on such a reading would put the clock back into the verdict. A job
that is slow on a quiet machine still blocks its push (exit 3, never a pass), and the report shows it (4.8.10).
A hung job is caught by its own rule (4.8.6), no longer only by its timeout.

#### 4.8.6 Failure classes and hangs

**Hangs** (since 0.4). In `observe` and `enforce` a job is **hung** when, for its whole `hang` window, all of these
hold:

1. its current step wrote no output;
2. the step's container was running in every sample (one each 5 s), and its CPU time, read from its own `cpu.stat`
   (`usage_usec`), grew by less than 0.05 cores over each sample interval. A sample in which the step has no
   running container (between steps, or while Docker is slow to start the next one), or in which the read fails or
   takes longer than 10 s, is a gap;
3. there was no gap, and no two samples were more than 15 s apart (a stalled Docker, a stalled idem). A gap starts
   the window again, and the window starts at the first good read after the gap, so a hang can be reported up to one
   poll (5 s) later than the window says. A sleeping Mac is not on this list: the monotonic clock does not count
   sleep;
4. the container's block I/O did not grow: its own `io.stat` (`rbytes` and `wbytes`, summed over devices) read the
   same in every sample;
5. the host's memory pressure stayed below critical and its swap-out rate within the admission gate (4.8.3), and the
   container's own `io.pressure` and `memory.pressure` (`some avg60`) stayed under 10%. **Proposed.**

The container's figures come from one read of its own cgroup files each sample (`cpu.stat`, `io.stat`,
`io.pressure`, `memory.pressure`), not from `docker stats`, which sums containers by name and reads 0 between steps.
An image that cannot serve the read (no `cat`) gets no hang detection: every sample is a gap, and the job's log gets
one line saying so. **A hang cannot complete while another job of the same run is inside a step.** The jobs of a run
share the `/work` volume and the cache volumes, so a job that waits silently on a lock or a file another job holds
(a package-manager lock on a shared cache, say) has no CPU or disk use of its own and would read as hung. While a
sibling job is in a step, the poll counts a gap, and the window restarts when the sibling's step ends. A real hang
beside a long sibling is caught one window after the sibling ends, or ends at its timeout as not tested (the
conservative direction). **Residual risk:** cache volumes shared across runs (two pushes at once) are not covered;
the first `enforce` weeks look for it (4.8.10).

**Low CPU is not the same as no progress.** A job with no network and no output that still makes progress does so
through its CPU or its disk. An I/O-bound job (a large copy, a database restore, an index build that waits on the
disk) uses little CPU but shows `io.stat` growing in every interval, so condition 4 keeps it from being hung; if the
disk is slow, `io.pressure` keeps it out too. Reads served from the page cache do not reach `io.stat`, but they cost
CPU. What is left is a job whose processes use under 5% of a core, read and write nothing and talk to nobody for 3
minutes: they are sleeping or polling. That is a hang, or a wait on purpose that `hang:` covers. A job that does real
work in short bursts under 0.05 cores on average, with no output and no I/O, would be stopped; the first `enforce`
weeks review every hang to find one (4.8.10).

The window is 3 minutes by default, set per job with `hang: 5m` or turned off with `hang: off` in `.idem.yml`
(optional; a repo that uses it raises its `idem:` minimum). **Proposed:** 3m, 0.05 cores, 10 s and 10%. It is shorter than the
default `limits.job` (5m) so that it fires before the job's timeout; a window longer than the timeout never fires.
It is measured on the monotonic clock, which does not advance while the machine sleeps. idem then stops the job.

What a hang means depends on whether the job can reach the network (§4.4):

- **`network: false`: a failure.** Exit 1, the job is named in `failed:`, the run record marks it `hung`, and the
  failure status §7.1 requires is posted. The message: "e2e: hung: no output, CPU or disk use for 3m0s; if it waits
  on purpose, raise or turn off `hang:` in .idem.yml". Under verdict purity this is the code's answer: the job used no
  CPU and no disk, so nothing was starving it; it had no network to wait on; and idem did not stop it for the
  machine's sake.
  The job's own processes hold it (a deadlock, or a test runner kept alive by an open handle after its tests), and
  no other job of the run is inside a step (above).
- **A `run:` line** in a post-deploy target is always `network: true` with the default 3m window and cannot set
  `hang:`, so its hang is never a failure. A step that waits silently on purpose belongs in a job with `hang:`.
- **`network: true`: not tested.** The job may be waiting on a registry or a hosted site, which says nothing about
  the code. Exit 3, no run or pass record, nothing posted, `stop: no-progress` in the metrics log: "not tested: audit
  made no progress for 3m0s with the network on". A post-deploy target posts `error`, `not tested: no progress`
  (§4.9).
- A job that is busy with no output (a spin loop) is **not hung**: it runs on to its timeout and is not tested. A busy
  loop and a slow job look the same from outside, and failing on silence alone would fail slow jobs.
- With the scheduler `off` there is no hang detection.
- A machine stall is not a hang. A stalled disk or a memory stall inside the container shows as I/O or memory
  pressure, or as a slow or failed read, and restarts the window; the job then ends at its timeout and is **not
  tested**. Every hang is listed in the report with its log (4.8.9), and the first `enforce` weeks review each one
  before the numbers are kept (4.8.10).

Other classes:

- Container killed for memory (OOM, `docker inspect` says `OOMKilled`): a **resource failure**. In `enforce` the job
  is admitted again once, with its memory ask raised by 50% (its steps rerun from the first); a second kill ends
  the run with exit 3 and the job's peak figures. In `observe` nothing is retried; the job is classed `resource`.
- A run or job that fails while host load was above the ceiling is **load-affected**, not a plain
  gate failure. (One its timeout or the run deadline stopped is not tested since 0.3.2, 4.8.5; it is no failure.) Reports show the class, the load and the failing tests. It is still a failure: no pass record,
  and the failure status §7.1 requires is posted, superseding an earlier success. "Load-affected" is a label in the
  run record, the metrics log and the report only; it changes nothing that is posted. There is no automatic retry
  of a verdict. (Before 0.4 a failure with a reduced CPU grant was load-affected too; there are no reduced grants
  now.)
- Both are recorded in the run record (§6.4) and the metrics log.

#### 4.8.7 Native runs and `idem lock`

`idem run --native` and `idem lock <name> -- <cmd>` take leases too, so a repo's own scripts under `idem lock` are
counted and queued. Both are admitted on the host pool only, by memory, as in 4.8.3: all or nothing, and an ask that
alone exceeds the ceiling is admitted only when no other lease is held. Neither is admitted on CPU since 0.4.

- **A native run** takes the lane its job has (4.8.4: `heavy:`, or the job's container history), so a native e2e
  waits for a container e2e of another repo and the other way round. It gets no CPU quota or weight (there is no
  container) and no `IDEM_CPUS`. **Hang detection is container-only in 0.4**: a native step runs to its timeout.
  The host has no cgroup per step, and sampling the process group's live processes misses children that start and
  exit between samples, so a flat reading would not show that the step did nothing. A native run never posts
  (§4.7), so nothing rests on it beyond its run record.
- **`idem lock`** takes a light lease for its `--mem` (else learned, else 1 GiB). `--cpu` is accepted and ignored
  since 0.4. The command gets no `IDEM_CPUS` and no hang detection: it is the repo's own, and idem only holds the lock
  and the lease. Without `--heavy` it has no timeout. `idem load` shows the holder and its age.
- **`idem lock --heavy`** takes the heavy lane, for a repo script that runs a heavy suite on the host. It requires a
  timeout: `--timeout`, default 5m (`limits.job`'s default), which must be under 6 h (an older holder reads as stale,
  below). At it, idem stops the command's process group and exits 3. A heavy lock lease whose idem process is gone is
  stale whatever its process group does, and the next waiter stops that group, **only while it is still the group the
  holder recorded** (`OwnsGroup`): its number is above 1, it is not idem's own or its parent's group, it can be
  signaled, and its leader started no later than the record where start times can be read (macOS and Linux). A group
  whose leader has exited cannot be told from a reused number, so it is not stopped; the lease and the lock are
  dropped and the slot is freed (a leaked leftover, never a wrong kill). A holder whose idem process is alive is
  never group-stopped: past 6 h (counted from when its command started, not from the lane wait) its lease and lock
  are dropped, because the pid was probably reused.
- A native heavy lease writes the cap as the legacy weight so that 0.3 reads it (4.8.1); no quota is applied.

Like any waiter, one still queued after `limits.queue` ends with exit 3. Their metrics lines carry the `native`
mark (4.8.9).

#### 4.8.8 Modes

`scheduler:` in `~/.config/idem/config.yml`:

| Value | Behavior |
|---|---|
| `off` | As before §4.8: no leases, no limits, no hang detection, and a clock stop is a failure. `idem lock --heavy` still has its timeout and exits 3 at it. The hub's runs are the exception: they queue in every mode, so under `off` a hub run behaves as in `observe` (§4.10). |
| `observe` (the default) | Takes tickets and leases, samples both pools, writes the metrics log and the run-record fields, and shows `idem load`. Records each job's lane, the wait `enforce` would have made, and the `IDEM_CPUS` it would have set. **Never delays a job, and sets no container limits and no `IDEM_CPUS`.** Its verdict rules are `enforce`'s: a clock stop is not tested and hang detection runs (4.8.5, 4.8.6), since they decide what a run says about the code, not how the machine is shared. One exception to "never delays": a post-deploy target's wait for an exclusive lock ends at `limits.queue` with exit 3, as in `enforce`, because the target's clock leaves it out and nothing else would end it (§4.9). |
| `enforce` | Lanes, memory admission, the heavy quota and weights, `IDEM_CPUS`, `limits.queue`, the memory-kill retry and the failure classes, as above. |

Other keys there: `ceiling: 85` (percent), `queue: 15m` (a repo's `limits.queue` overrides it) and `heavy-lane: 1`
(heavy jobs at a time). A workstation stays at 1 (owner, 2026-12-06). A larger value is for a machine that runs
nothing else, such as a dedicated gate, and needs the owner's say-so before any machine of the owner's uses it.

#### 4.8.9 Measurement

There is no telemetry and no central hub: nothing leaves the machine but the commit status. The hub is this
machine's own metrics log, `~/.local/state/idem/metrics/YYYY-MM.jsonl`, written by every repo's runs in observe and enforce (off writes nothing),
one line per job per run, kept 90 days with a size cap. **Proposed.** A job line holds: time, repo name, sha, job,
mode, lane, queue wait and what it waited for (memory, the heavy lane, a lock), run time, peak CPU and memory, the
memory ask, the container's CPU quota (`grantCpu`, the name kept from 0.3; 0 for none) and the `IDEM_CPUS` it got
or, in `observe`, would have got, the mean and p90 of the CPU samples, the job's CPU work in core-seconds
(`workCpu`: the mean of its samples times its duration; absent with no samples), whether the job can reach the
network (`net`), the step's own exit code when its container started and exited by itself (`exit`), whether it hung
(`hung`), what stopped it before a verdict (`stop`: `timeout`, `run-deadline`, `no-progress`, or `interrupt`, a
signal), host load (1 minute) at start and end, other load, pool capacities, the number of other leases held, the
outcome class (pass, gate failure, load-affected, resource failure, machine-busy, not tested (§7.1), cancelled at
the deadline with N of M jobs passed and K not started; `cancelled-deadline` is a class of a run in which a job also
failed by itself, §4.8.5), the names of tests that failed in load-affected runs, and a `native` mark on the line of
a native run or `idem lock`. No source, logs or paths. The facts `exit`, `net`, `hung`, `stop`, `oom` (the
container was killed for memory) with `attempt` (0, or 1 for the retry), the not-started mark and the
could-not-start mark are enough to recompute the line's verdict (§10, the replay test).

Older lines still read. Their CPU ask, grant, floor, would-be grant and throttle share (0.3) are no longer written,
and the report shows them nowhere. A line without `workCpu` uses its mean times its duration. A line without `native`
reads as a container line.

`idem report [--since 7d] [--json]` prints per repo the runs that were not tested and why ("2 not tested: too slow";
also "out of push time" (a run stopped at `run-deadline`, its own reason, not "too slow"), "no progress",
"interrupted", "idem error" (idem itself failed while the step ran; its own reason, shown as not tested in every
mode) and "could not start"; a hung line is counted as "no progress" first), and per job (a job's runs leave out
its machine-busy, not-started and cancelled lines, which still count for its queue wait): its lane and whether it
was declared or learned, p50 and p90 duration, the median CPU work of a finished run in core-seconds (runs a clock,
a signal or a hang stopped did only part of theirs and are left out, hung runs included, as are older lines marked
`timedOut`), queue
wait split by what it waited for, peak CPU and memory, the not-tested rate and its reasons, the number of hangs,
overlap rate, load-affected rate, cancelled-at-deadline rate (counting the runs not tested at `run-deadline`),
machine-busy rate, and how often a heavy job waited for the heavy lane and for memory. `idem load [--json]
[--watch]` shows the live view: capacity, used, idem's share, other, the ceiling, the leases with their lane and
quota, and each lane's queue.

**The run's label** (`outcome` of a run line) keeps 0.3.2's order: an interrupt or a machine-busy refusal, then not
tested, then a memory kill (resource), then the run deadline, then a busy host (load-affected), then a gate failure.
So a run with both a failed job and a memory-killed one reads `resource`, not `gate`; the verdicts, exits and posts
do not depend on the label. A job line's outcome comes from the verdict function (§10), not from this order.

**`idem report --json` is version 2 and `idem load --json` is version 2.** Report: removed `reducedGrantRuns`,
`grantToAskMedian`, `reducedP50S`, `reducedTimeouts`, `unthrottledP50S`, `unthrottledRuns`, `askRows` and `signals`;
renamed `otherBelowFloorBusy` to `otherBelowMemBusy`; added per job `lane`, `laneDeclared`, `notTestedRate`,
`notTestedBy`, `hangs`, `queueBy` (`mem`, `heavy`, `lock`: p90 seconds), `heavyLaneWaits` and `heavyMemWaits`. Load:
removed `askCpu` and `grantCpu` from leases and `askCpu` and `floorCpu` from waiters; added `lane` and `quotaCpu` on
both, and `lanePosition` on a waiter (`position` counts the whole queue). The metrics line keeps its key
`otherBelowFloor` (it now means other memory alone left too little) and `grantCpu` (the quota); its 0.3 CPU fields
are read and no longer written.

#### 4.8.10 What the report decides

| Signal | Change it points to |
|---|---|
| Quiet-machine p90 above 80% of a job's `timeout` or of `limits.run` | Raise it, or cut job time. Weigh the 10-minute agent tool timeout; a heavy job that cannot fit belongs off the push (4.8.12). |
| A job often not tested: too slow, or out of push time | Its push does not fit this machine. Raise `limits.run`, or move the heavy job off the push (4.8.12). |
| Heavy jobs often out of push time while waiting for the heavy lane | Two heavy pushes often overlap. Move the heavy job off the push (4.8.12); `heavy-lane: 2` only on a machine that runs nothing else, with the owner's say-so (4.8.8). |
| Heavy waits that end on memory | Add a memory reservation for the heavy head (4.8.11). |
| A job near 600 core-seconds that changes lanes | Pin it with `heavy:`. |
| Hangs on a job that waits on purpose | Raise its `hang:`, or turn it off for that job. |
| A job that is not tested at its timeout on a quiet machine, again and again | It may spin with no output. Read its log; a spin is not a hang (4.8.6). |
| High load-affected rate with no idem overlap | The cause is not idem's. Look at "other" before changing idem. |
| The same tests failing only under load | A flaky-test flag, then retry on timeout. |
| Many cancelled-at-deadline runs with most jobs green | Reuse of passed jobs after a cancel (a change to §6.3). |

The numbers are tuned from `enforce` weeks and container runs: the 600 core-second line, the 3-minute hang window,
the 0.05-core idle threshold and the heavy weight of 512. Compare at least 10 runs of a job before changing a
number, and change one number at a time. **Proposed.**

Switch to `enforce` after at least 7 days of `observe` that include normal multi-repo, multi-agent days; set the
ceiling and the heavy lane from the report; compare the following week.

#### 4.8.11 Not in this release

- Backfill within a lane: a smaller job behind a waiting head still waits (4.8.3).
- A memory reservation for a heavy head that waits for memory while light jobs keep starting (4.8.3).
- Resizing a container's quota while it runs (`docker update`).
- A starvation signal, and any verdict that uses one (4.8.5). On Linux with Docker on the host, a container's
  `cpu.pressure` may give one; on Docker Desktop nothing inside the VM does.
- Dropping a queued heavy ticket when a newer push of the same branch arrives (0.5, with 4.8.12).
- A timeout for `idem lock` commands without `--heavy`, and hang detection for any `idem lock` command (4.8.7).
- Skipping a heavy head that reaches the heavy slot with less push time left than its usual duration. Such a job
  can only end "out of push time" while it holds the slot, which delays the heavy job behind it. 0.4 starts it
  anyway: the job may be faster this time, and a skip would be a verdict from history. The report shows how often a
  heavy job ended out of push time after it waited for the lane (4.8.10); `defer` (4.8.12) removes the case.
- Reduced memory grants: memory stays all or nothing.
- Config keys for the 600 core-second line, the 0.05-core idle threshold, the heavy weight or the 15 s sample gap:
  they stay constants until the report sets them. `hang:` is a per-job key because a job's own behavior sets it.

#### 4.8.12 Toward 0.5: heavy jobs off the push

> Superseded in direction by the hub (§4.10): the runs that leave the push are a hub's runs, not detached processes.
> The text below is the 0.4 intent, kept as the record of why `pending` and the requeue rule exist.

Decided by the owner on 2026-12-06 and built in 0.5, not in 0.4: a user config key `heavy-stage: wait | defer`,
opt-in per machine, default `wait` (the flow above). In `defer` the pre-push hook runs the light jobs and blocks the
push only on them. It then starts a detached `idem run --heavy <sha>`, an ordinary process (not a daemon) that holds a
heavy-lane ticket like any job, and `idem` shows `pending` until it ends with `success` or `failure`. A heavy job that
is not tested is requeued once; if it is not tested again, `error` is posted on `idem` with the reason. Pushes to the
default branch stay synchronous. One heavy job at a time on a workstation.

What 0.4 does so that 0.5 fits without a second redesign:

- The heavy lane lives in the lease store, so a detached run is one more heavy ticket, with the same FIFO.
- A job's lane is known before the run (`heavy:` or its history), so the hook can split light from heavy. 0.5
  decides how `needs` edges that cross the split run; the simplest rule is that a light job that needs a heavy one
  runs in the detached run after it.
- One pure verdict function decides every job from recorded facts (4.8.9), so a detached run posts from the same
  facts a push run would.
- "Not tested" keeps its reason (`stop`), which is what decides a requeue. A requeue is not a retry of a verdict.
- `limits.run` is only the push's budget (4.8.5). A detached run holds no push, so it needs only its jobs' own
  backstops: `timeout` and the hang rule.
- The status grammar does not change in 0.4. 0.5 adds `pending` on `idem`, and verify (§7.3) fails fast on a trusted
  `pending`.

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
| `match` | in idem, on the host | Checks that the hosted site is this commit's, **to the extent its kinds can show it**. `entry`: a regex over `file`, taken from the workspace, and over the hosted `/` (which, like a `health` `path`, goes at the end of the target URL's path, before its query); the first capture group of each must be equal and non-empty. It shows that the hosted page names the same entry asset this commit's build produced; it does **not** show the page itself is the same, since an HTML-only change can leave the asset name unchanged. A `pattern` that captures more of the page (a build marker, the whole `<head>`) makes it stronger. `health`: GET `path`, which must answer 2xx with a JSON object; its `sha` field, or `field:` if set, must be a prefix of the commit sha, at least 7 characters. This names the commit itself. `expect:`, a mapping of top-level fields to values (`expect: { ok: true }`), adds that each field is present and equal to its value, with its JSON type: `true` is not `"true"`, and a number equals a number of the same exact value as written (`0.1` equals `0.1`, `2` equals `2.0`; a body number over 64 characters never matches). A value that cannot compare safely is a config error: infinity, NaN, or a whole number of 2^53 or more written as a float. A body that is not one JSON object (trailing text included), a field that is missing or a value that differs is a mismatch. Its message quotes at most 40 characters of a string the site sent, with every control, format and unprintable character escaped, and names an object or a list by its kind only. The status description also replaces C0 and C1 controls and format characters (bidi overrides, zero-width characters) with spaces. A health endpoint that answers no JSON says nothing about the commit and is no `match`; `wait: { url }` checks its status. `run: <shell line>`: a custom check in the gate image with `network: true`, no token, exit 0 meaning it matches. Every kind listed must match. `match` polls (every 5 s, **Proposed**) until it holds or the target's `timeout` ends, because a deploy can finish before the edge serves the new build. Its failure message says what it last saw ("hosted serves index-ab12.js, this commit builds index-cd34.js"). **Every target needs at least one `match` step** (a config error otherwise), so a success is never posted with no identity check; the repo chooses how strong the check is, and a success claims exactly what its `match` kinds show. A repo whose build is a function of its tree and has a health endpoint should use both. |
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
skipped before its text is compared. Logins compare exactly but without regard to ASCII case, as GitHub compares
them; a login with any other character never matches, so a Unicode lookalike (the Kelvin sign for `k`) is another
login. Each login must be a YAML string (`author: true` is refused, not read as the login `true`).
An app keeps its `[bot]` suffix (a workflow's `GITHUB_TOKEN` comments as `github-actions[bot]`); no user can hold a
login with `[bot]`, so a bot login cannot be taken over by a person. A shared bot is still shared:
`github-actions[bot]` comments for every workflow that uses `GITHUB_TOKEN`, and such a comment can quote text the
pull request's author wrote. So the text should be the most specific the deploy comment has and include `{sha7}` or
`{sha}`; a text without the commit lets an earlier commit's comment release the wait. In a flow mapping (`{ … }`) YAML needs the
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
| a job named by a `jobs` step or a `run` step after the gate point failed by itself, or a job of a `jobs` step hung with the network off (§4.8.6; a `run` step cannot be network-off, so it never fails this way) (with the scheduler `off`, also one its own `timeout` stopped) | `failure`, listing the failed jobs (`run` steps as `run`) | 1 |
| a guard failed | nothing | 2 |
| anything else that ends the attempt: a `wait`, an `install` or `build` job (also one a later `jobs` step pulled in through `needs`), a job or `run` step idem could not run (no log file, Docker failing to start its container), a `match`, the target's `timeout`, a moved ref | `error`, description `not tested: <reason>` | 2 |
| the scheduler refused (§4.8.5) or a resource failure (§4.8.6) | `error`, description `not tested: machine busy` | 3 |
| in `observe` or `enforce`, a job's or a `run` step's own `timeout` stopped it, before the gate point or after it, and no job failed by itself (an `install` job is first tried once more with twice its timeout, §4.8.5; this row is its second timeout) | `error`, description `not tested: too slow on this machine` | 3 |
| in `observe` or `enforce`, a job or `run` step with the network on hung (§4.8.6), and no job failed by itself | `error`, description `not tested: no progress` | 3 |

A memory kill (§4.8.6) with the scheduler on is the "machine busy" row in `observe` as well: it is not retried there,
and the target posts `error` `not tested: machine busy` on `idem/<target>`. The `idem` context of an ordinary run keeps
0.3.2's behavior for the same kill in `observe` (a failure).
A network-off job that hangs before the gate point ends the attempt as `not tested: <job> failed` (exit 2), like any
job failing there.

The *gate point* is the target's last `wait` or `match` step; a target always has one, as it has a `match`. What fails
before it says nothing about the site, hence `error` and not `failure`: `error` claims nothing but that this
attempt gave no answer. The target's `hint:` is printed on every non-zero exit. An idem killed outright leaves
`pending`, which is the safe state: the next attempt supersedes it. Before its final status, under the post
lock, an attempt checks that the newest status on `idem/<target>` is still its own `pending`; if a newer attempt
on the commit has posted `pending` since (or the statuses cannot be read), it posts nothing under either context
and exits 2, so a stale result never lands over a newer attempt. A `--url` run exits 0 when every step passes
(and 1, 2 or 3 as above), though it posts nothing.

**Time.** `timeout` bounds the whole target, waits and jobs together, excluding queue and lock waits in every
mode (unlike `limits.run`, which counts them since 0.4, §4.8.5). Default 8m, today's value. Each job also keeps its own `timeout` and `limits.job`;
with the scheduler on, a job they stop is not tested, not a failure (§4.8.5), and the hang rule applies (§4.8.6).
A target's jobs usually have the network on, so a hang there is not tested. A `run` step always has it on and has
no `hang:` key (§4.8.6).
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

### 4.10 Hub

> Added after 0.4. The owner decided on 2026-12-08 that one local hub per machine is the way forward and that the
> synchronous hook stays as a per-repo mode and an escape. §12 does not change.

**What it is.** The hub is one long-running process per machine. It takes the commits your pushes name, runs
their gate one after another (in a queue it owns) and posts the `idem` commit status. `git push` hands the commit to
the hub and returns at once. The verdict arrives later as the status that branch protection already requires. A
gate in the push (§2) stays: it is the mode of every repo that has not been added to the hub, and an escape for the
ones that have.

The hub runs the same code a push runs (`app.App.Run`), so the verdict rules (§4.8.6), the records (§6), the trust
model (§7.4) and `.idem.yml` do not change. Four things differ in a hub run: there is no run clock (`limits.run`
bounds a push, and nobody waits on a hub run), the scheduler queues even when the user's config says `observe` or `off`
(next paragraph), the queue wait has no limit, and a missing gate image is pulled by the hub.

**`scheduler:` and the hub.** Queueing is the hub's job, so the hub's runs queue by the heavy lane and by memory in every
mode of `scheduler:`, `off` included. The mode decides only what a sync run's mode decides besides waiting: container
limits (`--cpus`, weights, `--memory`, `IDEM_CPUS`), which exist only in `enforce`, and the rest of §4.8.8's list. A hub run
under `off` therefore behaves as in `observe`: it takes tickets and leases, waits for memory and the heavy lane with no
limit, sets no container limits, writes the metrics log and follows the verdict rules of `observe` (a clock stop is not
tested, hang detection runs). A sync push under `off` is unchanged: no leases, no limits. The hub shows places and waits
for the lane in all three modes, and `idem hub status` prints the mode and what it means for the hub. There is no setting
that runs the hub without a queue. `policy: fifo` has no lane that the hub orders, so it shows no places and no waits; but a
hub run is always admitted by its own monitor (`AdmitAlways`), which takes the ticket and the lease and waits for memory
and the heavy lane in the scheduler's files, as a sync run does.

**One daemon per machine.** `idem hub run` is the daemon. `idem hub install` writes the file that starts it at login:
a launchd agent (`~/Library/LaunchAgents/dev.idem.hub.plist`) on macOS, a systemd user unit on Linux. The file runs
the installed idem (the Homebrew symlink), never a build from a temp or go-build directory, with `KeepAlive` and
`RunAtLoad`. `install` only writes the file and prints the one command that loads it; the owner runs that command.
idem never loads a service for you. The daemon takes an exclusive file lock first, so a second hub exits with
"already running (pid N)". The kernel drops the lock when the process dies, so there is no stale pid.

**State.** The state directory is `~/.local/state/idem/hub`, or `$IDEM_STATE_DIR` (an absolute path). It does not
follow `XDG_STATE_HOME`: launchd does not set it, so a shell and the agent would disagree. A development hub always
sets `IDEM_STATE_DIR`.

```
<state>/runs/<run-id>.json      one file per run: the queue
<state>/events/<run-id>.jsonl   what happened to the run, append-only
<state>/outbox/<post-id>.json   statuses not yet accepted by GitHub
<state>/quarantine/             files the hub could not read, kept to look at
<state>/hub.sock, hub.lock, hub.pid, hub.log
```

A file is written to a temp file, fsynced, then renamed into place, so a reader sees the old file or the new one. A run
exists once its file is on disk, and the hook exits 0 only after that. On start the hub reads every run file and
carries on. Job logs and artifacts stay where they are for a push: `<git-common-dir>/idem/logs/`. Finished runs are
forgotten after `keep-days`. The files are plain JSON; read them with `cat`.

**Settings.** `~/.config/idem/hub.yml` (or `$IDEM_CONFIG_DIR/hub.yml`), all optional. It is a separate file from
`config.yml` because 0.4 reads `config.yml` strictly and, on a key it does not know, silently runs on the defaults. The
hub refuses to start on an unknown key and names it.

| Key | Default | Meaning |
|---|---|---|
| `concurrency` | 6 | runs the hub works on at once (1 to 64). The scheduler (§4.8) still decides when a job fits. |
| `keep-running` | false | a newer push does not interrupt a run that already started |
| `keep-days` | 14 | finished runs older than this are forgotten (1 to 3650) |
| `min-free-gib` | 2 | the hub starts no runs while the state or a git volume has less free space than this (a number from 0.5 to 4096; may be a fraction such as `1.5`; `.nan`, `.inf` and anything below 0.5 are refused). See "Pause on trouble" below |
| `notify` | false | a macOS notification at the end of a run |
| `policy` | `fair` | the order of the heavy lane: `fair` (held runs, then reuse runs, then normal runs by fair share across repos, with aging; below) or `fifo` (held runs first, then oldest first: the order of slice 1) |
| `aging` | `30m` | how long a normal run waits before it goes ahead of fair share (a duration, 1 minute to 72 hours). Only `policy: fair` reads it |
| `page` | true | the read-only run page on 127.0.0.1 (below). `false` turns it off, and then no status links to it |
| `page-port` | 7717 | the page's port (1024 to 65535). A port that is taken turns the page off for that run of the hub, with one line in the log |
| `page-token` | false | the page asks for a random token (below). Use it, or `page: false`, on a machine with other users |
| `pr-comment` | false | after a run's final failure, one comment on each open pull request of the commit, naming the failed jobs (below) |

**The run page.** The hub serves a page on `http://127.0.0.1:<page-port>/`: `/` is the queue (running runs, waiting runs
with place, class and expected wait, the posts waiting for GitHub, the last runs that finished) and `/r/<run-id>` is one
run (its state, outcome and times, its jobs with when each started and how long it took, the progress lines, and the end
of the log, at most the last 64 KiB, of each job that runs or failed). It is server-made HTML with no script, no form and
nothing loaded from anywhere else, and a run reloads itself every few seconds while it has no outcome. Every status the
hub posts carries `target_url` = `http://127.0.0.1:<page-port>/r/<run-id>`, so GitHub's "Details" link opens it.

What it is: a way to look at the hub from a browser on the machine the hub runs on. What it is not: it is **not
reachable from another device**. The listener is bound to 127.0.0.1 only, so the link in GitHub's mobile app does not
open (the status description, with the place, the expected wait, the running job and the failed jobs, is what a phone
shows). Nothing on it changes anything: it answers `GET` only (others get 405), cancel stays on the unix socket, and it
sends no CORS header, so no other page can read it. It answers only when the `Host` header is exactly
`127.0.0.1:<port>` or `localhost:<port>`; any other name (a page that rebinds its own domain to 127.0.0.1) gets 403.
Every answer has `Content-Security-Policy: default-src 'none'` (plus inline style only) and `Cache-Control: no-store`.

**Who on this machine can read it.** The page has no login by default, and the `Host` check does not tell users apart:
**anyone who can open a connection to 127.0.0.1 on this machine can read it**, the queue, the repo and branch names and
the log tails included (the unix socket, by contrast, only lets the owner's uid in). On a single-user Mac that is the
owner. On a machine with other users, turn the page off with `page: false`, or set `page-token: true`. Then the hub
writes a new random 32-byte token (64 hex characters) to `<state>/page-token`, mode 0600, each time it starts, and the
page answers 401 to anything that lacks it. The first load carries it as `?t=<token>`; the page then makes a session
(32 random bytes, in memory, 8 hours, at most 64 at once, none after a restart), sets it in an `HttpOnly`,
`SameSite=Strict` cookie named `idem-hub-<port>` (`Max-Age` 8 h), and sends the browser on to the same address without
the token, only ever to `/` or to one run's page (every answer has `Referrer-Policy: no-referrer`). The cookie holds the
session value and never the token, but the session value is still a **bearer credential for 8 hours**: nothing scopes a
cookie by port over http, so a browser sends the cookies of 127.0.0.1 to every local port, and a server that another
local user runs on any port can receive the cookie and replay it against the page. The token raises the bar for casual
local access (a user who only opens `http://127.0.0.1:7717/` gets 401); it does not stop a local user who can run a
server and gets the owner's browser to visit it. For that, turn the page off.

`SameSite=Strict` keeps the browser from sending the cookie on a navigation that starts on another site, so a click on
the `target_url` in GitHub's page arrives with no cookie (and a Strict cookie that a cross-site response sets is dropped).
The page therefore answers a load that has no session and no `idem_r` parameter with a one-time meta refresh to the same
address plus `idem_r=1` (and the token, when the request had a right one). The reload starts on 127.0.0.1, so it is
same-site: it carries the cookie, or it is where the login happens. A load that has `idem_r` and still no session is
refused, so nothing loops. A wrong token is refused at once. The `target_url` on a status never carries the token (it
would be public on GitHub); `idem queue --url` and the first lines of `idem watch` print a link that does, and anyone who
can read the state directory can read the file anyway. The commands learn the page's address, and whether it asks for a
token, from the running hub (`page_url` and `page_token` in its hello), not from hub.yml. A hub writes the token file
only after it holds the port, and a token that cannot be written leaves the hub running without the page. The hub logs
one line at start naming the page's address, and nothing when the page is off. A status that waits in the outbox across a
restart keeps the address it was made with.

The page reads only `<job>.log` files in a run's log directory. It never opens anything else there (artifacts, anything
under a `secrets` directory) and never reads the files the job's container saw at `idem/secrets`.
A run is found by its id, which must have the form the hub makes. A log is read only from the run's own log directory
(`<git-common-dir>/idem/logs/<sha>/<id>`, recorded on the run), by a job name that is a plain job name, and never through
a link; terminal codes are removed and a line over 1,000 characters is cut. Jobs get no secrets, so a log holds what the
job printed. Reaching the page from a phone (a tunnel, Tailscale) would add a path into the machine; it is not built and
is the owner's decision.

**The pull request comment.** With `pr-comment: true`, when a run's final status is `failure` the hub finds the open pull
requests whose head is that commit and whose base is this repository (a fork's pull request, which the commit lookup can
list, is skipped) and posts, on each, one comment that names only the failed jobs, the commit and the run link. The comment starts with a marker line, so the next failure of the same pull request changes that comment instead
of adding another, and an unchanged one is not written again. It never comments on a pass, a not-tested result or an
error, and it never copies a log. It uses the token of the status post, read for that delivery only. It is best effort and
never keeps the final status from being delivered: a failure that may pass (the network, a 5xx, 429 or 408) is tried 3
times in all, after 1 s and then 2 s, inside the post; any other (no permission, the pull request is gone, an answer that
does not decode) is tried once. Then the hub writes the reason to its log, leaves the comment out and counts the status as
delivered. The run link points at the page above, so it opens only on the hub's machine.

**The push, in hub mode.** A repo opts in with `idem hub add`, which sets the local git config `idem.hub=true` (not
committed, so nothing changes for older idem, and `.idem.yml` needs no new key). The pre-push hook then:

1. parses the refs; tags are not gated; a deleted branch is told to the hub, which drops that branch's queued
   runs, and the push goes on;
2. connects to the hub (2 s). If it does not answer, see "Fail closed";
3. submits each pushed branch. The hub checks what is cheap and certain at once: the commit exists in that repo,
   the config at that commit parses, idem meets `idem:`. A refusal cancels the whole push (exit 2). The "each pushed
   branch must be HEAD" rule of §2 does not apply in hub mode: the gate reads only the tree;
4. prints one block and exits 0, for example:

```
idem: queued 3f1c2ab (feature-x) · #2 in the queue · run r-20261208-141502-3f1c2ab
idem: the push goes ahead; the result arrives as the `idem` status. Follow it: idem wait 3f1c2ab
```

So the push lands unverified; the merge cannot. GitHub requires the `idem` context, and a `pending` or missing
latest status blocks the merge.

**Held pushes.** A push to the default branch waits. The hook submits it as class `held` (front of the queue), prints
progress and waits for the verdict, with no time limit: exit 0 on pass, 1 on failure, 3 when it was not tested. The
default branch is any of `main`, `master`, `init.defaultBranch`, or the branch the remote's HEAD names. A commit
that lands there can deploy before anything checks it, so it is never left to finish later. If the hook is killed
(Ctrl-C, a tool timeout) the run goes on in the hub, the push is cancelled, and pushing again after the pass reuses
the pass record and runs only the live jobs (§6.3).

**Statuses.** The `idem` context goes through these states. Every description starts with `idem/1 tree=<hex> `, so
each one names the tree (`internal/status/notice.go`). Readers look only at that prefix.

| State | Description | Meaning |
|---|---|---|
| `pending` | `idem/1 tree=<hex> queued[ #<place>][ · ~<wait>]` | accepted, waiting |
| `pending` | `idem/1 tree=<hex> queued · <reason>` | accepted, and the hub starts no runs now: `Docker is not answering` or `low disk (<n.n> GiB free)` |
| `pending` | `idem/1 tree=<hex> running[ <done>/<total>][ · <job>[ <elapsed>]][ · ~<left> left]` | running |
| `success` | `idem/1 tree=<hex> img=… v=… <time>` (§7.1) | pass |
| `failure` | `idem/1 tree=<hex> failed: <jobs>` (§7.1) | a job failed by itself |
| `error` | `idem/1 tree=<hex> not tested: <reason>` | no verdict, after the requeue |
| `error` | `idem/1 tree=<hex> cancelled: superseded by <7 hex>` | a newer push of the branch replaced it |
| `error` | `idem/1 tree=<hex> cancelled: by the owner` | `idem hub cancel` |

The text is cut to GitHub's 140 characters. The hub posts `pending` only after GitHub has the commit and at most one
per state change. A run whose tree already has a pass record posts no `pending`: its standing `success` stays until
the live jobs end, and a failing live job then posts `failure`.

With `policy: fair` the hub posts a new `pending` text when something about the run changed (its place in line, its
expected wait, that it started, that a job began) and never on a timer. Each post of a kind replaces an older one the
outbox has not delivered, so a busy moment sends only the latest. The limits: a run makes at most 20 `queued` posts, at
most one in 2 minutes; at most 10 `running` posts (started, a new job); the first post of each kind always goes; the
final status always has room. `~<wait>` and `~<left>` are the expected wait of the next paragraph, and they appear only
when it is known. `target_url` is set on every post when the run page is on, and absent when it is off.

**Expected wait, report and replay.** The expected wait comes from the metrics log alone: the median duration of each
job of the repo, in its lane, over its passed runs, and it is shown only when every job it counts has at least 5 passed
runs. Otherwise there is no wait in the text and none in `idem queue`: no guess is shown. It plays the next hours forward
with the runs that work, the slots and the heavy lane's width, and is recorded on the run. `idem report` has a hub
section per repo (runs, superseded, cancelled, not tested, the share requeued, the median and p90 time from accepting a
run to its verdict) and how far the waits shown were from what happened (1 is right, 2 is twice as long). A replay
(`internal/hub/policy`, run on a real log with `IDEM_REPLAY_LOG=<metrics file> go test ./internal/hub/policy -run TestReplayRealLog -v`) feeds the
runs of a metrics log through the policy with a simulated clock and a number of heavy slots, once in FIFO and once in the
fair order, and prints each repo's time to verdict under both, so the order can be judged before it is changed.

The status is posted through the outbox, because the pre-push hook runs before git sends the commit and GitHub
does not have it yet. Each post is a file, retried with a growing wait (5 s, 15 s, 1 minute, then every 5 minutes)
until GitHub accepts it. A `pending` expires after 24 hours; a final result never expires and waits for the push.
The reference-transaction hook nudges the hub when the remote-tracking ref moves to the commit, so the post goes out
at once. The hub makes `<common-dir>/idem/runs/<sha>/` when it accepts a run, which is how the unchanged hook script
knows to call idem. A result never lands over a newer run's `pending` for the same commit. The status token is
`GH_TOKEN`, else `gh auth token`, read for each post and never passed to a container. If the push never lands, the
run still finishes and writes its records, and nothing is posted.

**Order and supersede.** The hub works on up to `concurrency` runs at once, and the scheduler (§4.8) admits their jobs by
memory as before. With `policy: fair` (the default) the hub gives out the heavy lane itself: it holds at most one heavy
ticket in the scheduler's store, a worker asks for a turn, and the engine grants turns in this order: held runs (someone
waits on the push), then reuse runs (live jobs only, seconds long), then normal runs that have waited `aging` or more,
oldest first, then the other normal runs by fair share: the repo whose last heavy turn is oldest goes next, one run per
repo in each round, first come first served inside a repo. A repo that never had a turn goes before one that did.
`idem queue` and the status show the place in this order. Sync runs keep their own first-come tickets; `idem lock` and
`idem run --native` join this order through a lease (next paragraph) when a hub answers.
With `policy: fifo`, held runs go first and then the oldest submitted first, as in slice 1. A newer push to a branch
supersedes the older runs of that branch that have a different tree:

- a waiting run is dropped and gets `error` `cancelled: superseded by <7 hex>`;
- a running run is interrupted with the same status, unless `keep-running: true`;
- never on the default branch: each commit there gets its verdict;
- never when the new commit has the same tree: it attaches to the existing run and takes its result (§6.3).

A deleted branch drops its waiting runs the same way. `idem hub cancel` ends a run and posts `cancelled: by the owner`.

**Leases.** `idem lock` and `idem run --native` (host commands, not hub runs) first ask the hub for a lease:
`POST /v1/leases` on the socket, answered as an event stream (`queued` while a heavy lease waits, then `granted`). The
lease lives while the connection does. A client that exits, is killed or hangs up gives the lease back at once, so no
pid has to be checked and none can go stale. `GET /v1/leases` lists them (`idem hub leases`, and under the runs in
`idem queue`). A heavy lease takes a turn on the same heavy lane as the hub's runs, in the same order: it counts as a
`normal` run of its repo (the repo of its working directory, or the directory itself outside any repo), asked when it
asked, so fair share and aging apply to it and its turn counts as its repo's last. A light lease waits for nothing. On a
hub with no heavy lane (`policy: fifo`) every lease is granted at once. The request carries the
lock name, the working directory, the lane, the memory ask, the pid and the idem version, never the command's arguments.
The hub writes one log line for each lease asked, granted and ended, with the version, and counts the leases of each
version since it started (`idem hub leases`; `idem doctor` notes any from an idem older than the hub).

The lease adds an order and a record; it replaces nothing yet. The command still takes the exclusive `exclusive:` file
lock, so sync runs and older binaries stay excluded, and its job still takes its ticket and lease in the scheduler's
files (§4.8), so memory is admitted against every idem on the machine and `idem load` shows the job. A heavy lease at the
hub is therefore one turn in front of the file ticket, the way a hub run's turn is. Because the hub orders the lane, a
heavy `idem lock` waits for its turn even when the user's scheduler is `observe`. The hub is never required: the client
looks for it with no `kickstart` and a 300 ms budget, the repo need not be in hub mode, and when the socket is missing or
stale, the hub does not answer, speaks another protocol or does not know leases, the command runs on the files alone,
unchanged and silent. If the hub drops the connection while the command runs (a restart, a self-update), the command is
never stopped: the client asks for the lease again in the background, once a second and then slower, says so once on
stderr, and keeps asking until it is released. A heavy lease asked again after a restart queues behind whatever the new
hub granted in the meantime, so the command and another may overlap for a while; the files still count both. A wait that
loses its hub before the grant falls back to the file queue, with one line on stderr. Leases are not stored: a restarted
hub has none until the holders ask again.

**Pause on trouble.** The hub stops starting runs when Docker does not answer or the disk is nearly full, and starts them
again by itself. Every 10 seconds it asks for one cheap call (`docker version`, bounded to 5 s) and for the free space
of the state volume and of each volume that holds a repo it serves (`internal/hub/core/health.go`, with the real source in
`internal/hub/worker/probe.go`; the source is an interface, so tests drive it with a fake and a fake clock).

| Cause | The hub pauses when | It resumes when |
|---|---|---|
| Docker | two readings in a row got no answer (one is a blip), or a run ended not tested with the reason `docker-down` (Docker did not answer when the run began; that counts as both readings). A `docker` verdict (one job's container could not start, or was lost) counts as one failed reading only, so while the probe answers, one job's trouble does not pause the hub | two good readings in a row (about 20 s) |
| Disk | the least free space is under `min-free-gib` (default 2 GiB), at once | two readings in a row at 25% over the limit (2.5 GiB by default), so a volume near the limit does not flap. The resume level holds for the whole pause: if the disk fell under the limit meanwhile, a Docker pause that ends with 2.1 GiB free turns into a disk pause and waits for 2.5 |

If both hold, Docker is named. A hub that has just started has not read yet and holds its queue until the first healthy
reading, so a restart in the middle of an outage does not run the queue into a dead Docker. A free space that cannot be
read at all (no volume answers with an error) is not a reason to stop. A volume that does not answer in time (a hung
network mount; statfs is bounded to 5 s) and a whole reading that takes over 30 s are "unknown", not healthy and not
sick: the state stays as it was (a disk pause is kept, none is started), the engine does not ask a source that is still
stuck a second time, and hello carries a failed check `dispatch-unknown` ("health unknown") until a full reading comes
in. The pause is in memory: a new hub starts by reading, which is the same thing.

While paused:

- **Submissions are accepted and kept on disk** as always, and the push is not refused. Nothing else is promised for a
  push to the default branch: it is held until its run has a verdict (§5), so while the hub is paused it is held for as
  long as the outage lasts. The hook says so: the hold line is followed by `idem: paused: Docker is not answering. The run
  starts by itself when it clears; idem doctor has the fix` (the submit response carries the pause), and the event log of
  each queued run gets a note when a pause begins or changes its cause and when it ends (`dispatch paused: ...`,
  `dispatch resumed`), which the hook prints as it follows the run. Ctrl-C ends the wait and cancels the push, as for any
  held push; the run stays in the hub. A push to another branch is not held and goes ahead.
- **Queued runs say why.** `idem queue`, the run page and the pending status read `queued · Docker is not answering` or
  `queued · low disk (1.4 GiB free)` in place of the place and the wait (the free space is the figure from when the pause
  began, so the text does not change with each reading). They are told only when the state changes, through the limits of
  `policy: fair` above: a change inside the 2-minute gap between `queued` posts goes out as soon as the gap allows, with no
  other event needed, and the place comes back the same way when the hub resumes. With `policy: fifo` a run that arrives
  during a pause says why, and a pause that begins later is not posted again.
- **Working runs are not stopped.** A low disk is a warning for the runs that already work, not a reason to kill them. A
  run whose Docker dies ends `not tested` with a reason that names Docker (`docker`, or `docker-down` when Docker was
  already gone at its start), is requeued once for that reason by the rule below, and counts as an ordinary requeue, not a
  restart. A `docker-down` verdict also pauses the hub at once, so the requeued run does not start again into the same
  outage and use up its one retry. For the retry rule the two reasons are one: a second Docker death of the same run ends
  it `not tested`, whichever of the two names each death had.
- **Nothing else changes.** The drain before an exit still stops dispatch for good, whatever the health says.

`idem hub status` prints `dispatch: paused for <time>: <reason>`, hello carries a check named `dispatch` (a pass) or
`dispatch-docker`, `dispatch-disk` or `dispatch-unknown` (a failure, with the reason), and `idem doctor` shows that check with its fix: start
Docker, free disk space, or find the volume that hangs. The fix never asks for a restart: the hub resumes by itself. The hub writes one log line for
each change.

**Requeue.** A run that is not tested is put back in the queue once for each reason, keeping its place (its first submit
time). If the same reason comes back, the run ends as `error` `not tested: <reason>` (`docker` and `docker-down` count as
one reason). A hub restart puts its working
runs back as well; a run survives up to 3 restarts, then ends as `error`. "Not tested" writes no run record (§6.4),
so it never blocks `attest`.

**Fail closed.** If the repo is in hub mode and the hub does not answer, the push is cancelled (exit 2), never let
through. The hook asks the service manager to start the hub once (`launchctl kickstart`, or `systemctl --user start`)
and waits up to 5 s. If that fails it says so and names the way out: `idem hub start`, or `IDEM_SYNC=1 git push`. A
hub that accepts the connection but does not answer in 2 s is "stuck" and gets the same message. This is a real
lock, not only a hook promise: GitHub requires the `idem` context, so a push that skips every hook (`--no-verify`, a
dead `core.hooksPath`) gets no status and cannot merge. A push that deletes a branch is let through when the hub is
down, with a note.

**`IDEM_SYNC=1`.** With `IDEM_SYNC=1` in the environment, the hooks of a repo that is in hub mode gate synchronously,
as §2 describes, and nothing goes to the hub. The push is still checked, never passed through. `idem hub remove` does
the same for good in one repo. The synchronous hook stays indefinitely.

**Crash safety.**

- *The hub dies mid-run.* The service manager restarts it. On start it removes the containers and volumes of the dead
  process (labelled with its pid) and its leases, then puts the runs that were working back in the queue.
- *The machine sleeps.* The hub and the Docker VM pause. Timeouts use the monotonic clock, which does not count sleep on
  macOS. On wake the outbox retries. A `pending` overnight is correct.
- *Docker is down or the disk is low.* The hub stops starting runs and says why; see "Pause on trouble" below. A job
  whose Docker dies is not tested and requeues (once for that reason). `idem hub status` and `idem doctor` also show the
  hub's self-checks: the programs on its PATH, Docker and its context, the GitHub token, free disk.
- *The hub is stuck.* A watchdog checks that the dispatch loop made progress in the last 60 s. If not, the hub writes a
  goroutine dump to its log and exits, and the service manager restarts it.
- *`brew upgrade` with runs in flight.* The hub watches its executable. When the file it runs is replaced, it
  stops starting runs, lets working runs finish, keeps the queue on disk and exits 0; the service manager starts the
  new binary, which loads the queue. A client that is newer than the hub prints one line saying so.
- *GitHub is down or the token is missing.* Posts wait in the outbox. A verdict never depends on GitHub.

**Security.** The hub has no inbound path from another machine. It takes commands on a unix socket in the state directory
(mode 0700, the socket 0600), and checks that the peer's uid is its own. Its one TCP listener is the read-only run page,
bound to 127.0.0.1 only and described above. Anyone who can reach the socket can already run `idem` or `gh`
as the owner, so this adds no power. The hub trusts only the repo path and commit from a client: it checks the commit
exists, computes the tree itself and reads `.idem.yml` from that commit. It runs only repos registered with
`idem hub add`, so a stray `idem submit` in a cloned stranger's repo does nothing. It never fetches PR code and runs
only what a local push or `idem submit` gave it. Containers are unchanged (§4.4): no host variables, no token, no
Docker socket. State files are 0600.

**Commands.**

| Command | What it does |
|---|---|
| `idem hub install [--binary path]` | Writes the service file and prints the command that loads it. Does not run it. |
| `idem hub start` · `stop` · `restart [--now]` | Start the hub and wait until it answers · SIGTERM, wait up to 15 s for working runs, and the service manager starts it again · the same, or with `--now` kill it at once (working runs requeue). |
| `idem hub status` · `logs` | Whether it runs, its version, its counts, whether it starts runs or is paused (and why), what the scheduler mode means for it, and its self-checks · the end of its log. |
| `idem hub leases [--json]` | The leases host commands hold or wait for, with the idem version of each, and how many leases each version asked for since the hub started. |
| `idem hub uninstall [--remove-file]` | Prints the command that unloads the hub; with the flag, also deletes the service file. |
| `idem hub add [--repo dir]` · `remove` | Put a repo in hub mode (`git config idem.hub true`) · take it out. |
| `idem hub cancel <run-id\|commit>` | Cancel the newest live run of a commit. |
| `idem wait [commit\|run-id] [--timeout d]` | Follow a run and exit with its verdict. |
| `idem queue [--json] [--url]` | Running runs, then waiting runs in order (with `queued · <reason>` when the hub is paused), and how many posts wait for GitHub. `--url` prints the run page's address, with its token when hub.yml has `page-token`. |
| `idem watch [commit\|run-id]` | Stream one run's progress and the live log of its running jobs (`lint \| ...`). With no argument, the newest run of this repo. Exits like `idem wait`; Ctrl-C ends the watch and leaves the run going. Reads the logs from this machine's disk. |
| `idem submit [commit] [--branch name]` | Queue a commit's gate without pushing, for one pushed before the hub knew the repo or after its state was deleted. |

`idem wait` exits 0 when the run passed, 1 when a job failed, 3 when it was not tested or ended in error, 4 when it was
cancelled or superseded, and 124 when its own `--timeout` ended first (the run goes on; run the command again). A
finished run returns at once. With no `--timeout` it waits as long as it takes; an agent whose tool call is capped at
10 minutes passes `--timeout 9m`. A held push exits 0, 1 or 3 by the same rules.

**Not built yet.** The pieces below are planned and do not exist: removing the scheduler's tickets, `admit.lock`,
`last-admit*`, presample sharing and the 0.3 lease reading, which waits until no idem older than 0.7.0 has used the
files for 14 days. The hub cannot see that: idem 0.4 to 0.6 never ask it for a lease, so the lease counts above (which
also begin again when the hub restarts) miss exactly the binaries that matter. `idem doctor` reads it from the files
instead, read-only: the idem version on each job line of the metrics log for the last 14 days, and the version on the
lease, ticket and lock records that are alive now (a record with no version comes from an idem older than the field).
It prints the oldest idem seen with its count and a line `safe to remove the old store: yes` or `no`; that line is the
gate for removing the store. Nothing to read counts as no. Remote workers; reaching the run page from another device.

The hub keeps its lease memory bounded. At most 128 leases are open; a request past that gets 429 and the command uses
the files, as with no hub. The last-turn time of each repo and the count of each idem version are kept for 14 days, at
most 256 of each. A directory the hub has not seen counts as having had its turn when it first asked, so asking from a
new directory each time buys no better place in line. The wait for a lease is bounded like any queue wait: under
`scheduler: enforce` by `limits.queue` (exit 3 when it runs out), in `observe` by `limits.queue` or 15 minutes and then
the file path. Places and expected waits shown for runs count the waiting leases, in the order the turns are given, and
no wait is guessed while a lease holds or waits for the lane.

See §2 for the push flow, §4.8 for admission, §7.3 for how verify reads `pending` and `error`.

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
| `idem init [--profile <name>] [--force]` | Detects the repo (or takes the profile named, §3), writes `.idem.yml`, `.githooks/*`, the image workflow + `Dockerfile` (§8), and the verify step; prints what it wrote and the repo settings to add by hand (§7.4). Never overwrites without asking. Changes no GitHub settings. |
| `idem run [--native] [--keep] [job…]` | Runs jobs on HEAD. A **full** container-mode run writes a run record and, if green, a pass record; if HEAD is already on a GitHub remote it posts the status, success or failure, and reruns a failed `pull_request` or `pull_request_target` ci run (today's `pnpm local-ci`). Partial runs (`idem run unit`) and native runs never post and don't count as the latest run for §6.4. The secrets scan of a run without a push covers `<remote>/<default branch>..HEAD`. |
| `idem attest [sha]` | Posts success from records, if §6.4 allows (idempotent). |
| `idem status [sha]` | Shows the local records and the GitHub status for a commit. |
| `idem doctor [--pull]` | Checks runtime, image pulled, `gh` login and scopes, hooks, trusted posters, ruleset settings, remotes, platform, idem version against `.idem.yml`; one fix per problem. |
| `idem image bump` | Reads the image built for the current image inputs (§8) and writes its index and platform digests into `.idem.yml`. |
| `idem image inputs` | Prints the image inputs hash of the tree; the image workflow calls it, so there is one implementation (§8). |
| `idem image pull` · `idem cache clear` | Pre-pull the image · drop the cache volumes. |
| `idem lock <name> -- <cmd>` | Runs a host command under an `exclusive` lock; lets a repo's own scripts (T2 until the follow-up) share idem's e2e lock. |
| `idem load [--json] [--watch]` · `idem report [--since 7d] [--json]` | Machine load and the queue now (§4.8.9) · what the metrics log says over a period. |
| `idem hook <name>` | Entry points for the git hooks. |
| `idem hub …` · `idem wait` · `idem watch` · `idem queue` · `idem submit` | The hub and its clients (§4.10). `idem wait` exits 0 pass, 1 failure, 3 not tested or error, 4 cancelled or superseded, 124 its `--timeout` ended first. |
| `idem verify` | The GitHub Actions side (§7.3). |

Exit codes: 0 pass, 1 gate failure, 2 usage/config/precondition error or not tested (§7.1: Docker could not start a
container, or a signal interrupted the run), 3 refused (records can't vouch for this commit, the machine stayed busy past
`limits.queue`, or, with the scheduler on, a job's `timeout` or `limits.run` stopped a job, or a job with the network
on made no progress, and none failed by itself: not tested, §4.8.5, §4.8.6). With the scheduler on, a job with the
network off that hangs is a failure, exit 1 (§4.8.6). An idem older than the pushed commit's `idem:` minimum refuses with exit 2 and the upgrade command.
Since 0.4 idem reads `idem:` before the strict decode, so a config with keys it does not know asks for the upgrade
(idem 0.3.2 and older report the unknown key instead).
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
stopped with no job failing by itself, one in which a job with the network on made no progress (§4.8.6) and no job
failed by itself, one Docker could not start, and one a signal interrupted. So an interrupted
run never blocks `attest` for its sha. The hook and `idem attest <sha>` post success only when:

1. the **latest full** container-mode run for that sha passed (partial and native runs don't count) — a later failed audit or secrets scan blocks
   attestation even though an older pass record exists;
2. its live jobs finished less than 24 h ago (default; `attest-window:` in `.idem.yml`); and
3. a trusted pass record covers the key.

Otherwise attest refuses (exit 3) and says to run `idem run`.

With the scheduler on (§4.8), a run record also carries the queue wait, each job's lane, memory ask, CPU quota and
`IDEM_CPUS`, its peak CPU and memory, the host load and other load at admission, jobs that never started, jobs that
hung, and the outcome class (§4.8.6). A load-affected or resource-failed run is a failed run
for the rules above, and so is a run that a queue limit ended after one of its jobs had failed (§4.8.5).

## 7. Status, verify and trust

### 7.1 Status

Context `idem`. Description, version 1, ≤ 140 characters:

```
success: idem/1 tree=<40 hex> img=linux/arm64 v=0.1.0 93s[ reused=<7 hex>]
failure: idem/1 tree=<40 hex> failed: e2e,audit
```

Two more kinds of status share the prefix, so every description names the tree. They are for a poster that accepts a
commit before it has a result (a queue). Nothing in this release posts them; `verify` reads them (§7.3). The
formats live in `internal/status/notice.go`.

| State | Description | Meaning |
|---|---|---|
| `success` | `idem/1 tree=<hex> img=linux/arm64 v=0.1.0 93s[ reused=<7 hex>]` | the commit passed |
| `failure` | `idem/1 tree=<hex> failed: e2e,audit` | a job failed by itself |
| `pending` | `idem/1 tree=<hex> queued[ #<place>][ · ~<wait>]` | accepted, waiting |
| `pending` | `idem/1 tree=<hex> running[ <done>/<total>][ · <job>[ <elapsed>]][ · ~<left> left]` | running |
| `error` | `idem/1 tree=<hex> not tested: <reason>` | no verdict: idem could not test it |
| `error` | `idem/1 tree=<hex> cancelled: superseded by <7 hex>` | a newer commit of the branch replaced it |
| `error` | `idem/1 tree=<hex> cancelled: by the owner` | cancelled on purpose |

A reader looks only at the prefix and that some text follows it, so the wording after the prefix can change. The
reason is one line and the whole description stays within 140 characters ("…" marks a cut). A `pending` is not a
verdict: a later `success`, `failure` or `error` replaces it as the newest status.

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
cores (§4.8.5). Beside a real failure the run is an ordinary failed run that lists the job as not tested. Since 0.4
idem detects a hang (§4.8.6): a job with the network off that hangs is a failure and is named in `failed:`; one with
the network on is not tested, as a clock stop is. A run that Ctrl-C, SIGTERM or SIGHUP (a closed terminal, an agent's tool timeout killing `git
push`) interrupts is not tested in every mode: no run or pass record, nothing posted, exit 2. With the scheduler
`off` a clock stop is a failure, as before. **idem's own error is not tested in every mode, `off` included:** when a
step exited 0 and idem then failed (copying artifacts out, hashing outputs), the job is not tested, not a failure.
Before 0.4 that case posted a failure. A step's own non-zero exit stays a failure even if idem then fails. If `limits.run` falls while no job works, the run passes when every job
had passed (idem was copying artifacts) and is not tested when the deadline kept jobs from starting and none failed.

A failing pre-push of a sha GitHub doesn't have yet posts nothing (GitHub can't hold a status for it). Posted with the user's GitHub token (`GH_TOKEN`, else `gh auth token`). Post-deploy targets post their own contexts, `idem/<target>` (§4.9); this section's `idem` is unchanged.

### 7.2 After posting

Rerun failed `pull_request` and `pull_request_target` runs of the workflow containing the verify step on that sha.
Never rerun a `push` run (it may deploy); name it with the exact `gh run rerun` command instead (today's
behaviour). Any other event is left alone.

The rerun is made by whatever posts the pass (the git hook, `idem run`, `idem attest`, the hub) with the owner's
GitHub token (`GH_TOKEN`, else `gh auth token`), through `POST /actions/runs/{id}/rerun-failed-jobs`. That call needs
write access to Actions (a classic token's `repo` scope, or a fine-grained token's `actions: write`). The verify
action's own `GITHUB_TOKEN` stays read-only and never reruns anything. `pull_request_target` does not change this.
A rerun runs the same workflow file from the same ref as the first run, so a `pull_request_target` rerun runs the
base branch's definition, never one from the PR. The run is found by its head sha, which is data a PR author
controls: it only selects which of the repo's own runs to rerun, and it is checked to be a full hex commit sha before it
reaches the API. A run found that way is rerun only when it belongs to the verify workflow, has failed, and has one
of the two events above.

First wait for that workflow's queued and running runs on the sha to finish, polling every 5 seconds for up to 2
minutes. A run that was still running when the pass was posted has no conclusion yet, and the check for failed runs
would skip it; it fails seconds later because verify read the `pending` or nothing. After 2 minutes, a run that is
still going is left alone and a line says so. The git hook that posts a pass does not wait (git is held up until it
returns); only `idem attest` and `idem run` do.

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

**Whose status counts.** The newest `idem` status from a trusted login decides; a newer status from any other account
is ignored, so it cannot hide a pass. Only when no trusted login has posted is the newest status of anyone read, to
say why it is refused. Logins are compared without regard to case, as GitHub does.

**Pending and error.** The hub (§4.10) is what posts these two states. The newest trusted `idem` status decides, as above, and these states change what verify does with it:

| Newest status | Poster | Verify |
|---|---|---|
| none yet | n/a | polls until the wait ends, then fails with "no idem status" |
| `pending`, naming this commit's tree | trusted | fails at once, naming the description ("queued #2 …"), without polling |
| `pending`, any other (another tree, not an idem/1 line) | trusted | polls as if nothing was posted (it is still the newest trusted status, so it hides an older pass) |
| `pending` | not trusted | ignored: an older trusted status still decides |
| `error` | trusted | fails with its description |
| `error`, `failure` | not trusted | ignored when a trusted login has posted; else fails with its description, as before |

A queued or running commit can wait much longer than the poll, so polling would only spend runner minutes on a
check that fails anyway. Failing at once is the same outcome, sooner. The message says that the check is rerun when
idem posts a pass: a post of `success` reruns failed `pull_request` and `pull_request_target` runs of the workflow that holds the verify step
(§7.2), exactly as it does today after a late status. A `failure` or `error` post does not rerun anything: the check
stays red, and a later pass reruns it. Only a `pending` from a trusted login fails the check at once. Another login's
`pending` is ignored. A trusted pending is the newest trusted status, so it fails the check even when an older pass
stands under it; the poster therefore never posts a `pending` or an `error` over a newest trusted `success` that
names the same tree, and posts a status only when its state or description changed, keeping 100 of GitHub's 1,000
statuses per commit and context for the final one, counted whoever posted them (`internal/poster`). On `main`, a trusted `pending` on the commit itself does not
hide the merged PR head's pass (the route above is tried first). GitHub may not have linked the merged PR on the
first poll, so while that PR is unknown verify keeps polling, and it fails with the pending's message only when the
wait ends with no PR found.

An older `verify` (before this section) reads every `pending` as "nothing yet": it polls for the full wait, then
fails with "no idem status". The result is the same, later. Both versions rerun after a pass the same way.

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

`idem init` writes `.idem/Dockerfile` and `.github/workflows/idem-image.yml`, both from the chosen profile (§3). The
Dockerfile starts with the init marker comment (`# The gate image for idem`) and, after it, `# idem-profile: <name>`.
`idem image check` (and `bump`) read that line to pick the profile whose checks apply. A Dockerfile with the marker and
no profile line was written before profiles existed and is checked as `pnpm`, so existing images and hashes do not
change; a line naming a profile this idem does not know is an error that says to upgrade idem; a Dockerfile without the
marker is its owner's and is not checked. The image workflow's `paths:` list holds the files the profile reads, and its
last step runs a profile-specific check of the built image as the job user with `--network none`.

For `pnpm`, the Dockerfile has base `node:<.nvmrc>-bookworm` pinned by digest, pnpm via corepack at the
`packageManager` version, and the Playwright browsers and OS packages for the repo's Playwright version. The
versions it copies from the repo (`.nvmrc`, `packageManager`, the Playwright version from the lockfile) are checked
against strict patterns first, so a value with a newline or shell syntax in it is refused. Measured requirements : the Dockerfile runs pnpm once at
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
- **Scheduler (§4.8):** pure and table-driven: the admission decision (both pools, memory ceiling, ramp, lanes and
  the heavy-lane width), FIFO per lane across repos, lease and ticket staleness, mixed-version lease reading, the lane
  rule, the hang rule, the verdict function, outcome classification, report aggregation. Property tests: no CPU
  reading changes admission; a light job never waits for the heavy slot (a light head whose memory fits is admitted
  whatever the heavy lane holds or queues; waits for memory or a shared lock stay allowed); the memory sum stays
  under the ceiling, except
  while one job whose memory ask alone is over it runs alone; a job
  is a failure only when its own command failed or it hung with the network off, and passes only when every step
  exited 0. **Replay:** the verdict function recomputes every job line of a metrics log fixture (neutral names, one
  line per known incident shape) and must agree with the outcome 0.4 recorded and never turn a stopped, not-started
  or could-not-start job into a failure; the same test runs on a real log when one is given (`IDEM_REPLAY_LOG`).
  Integration (`-tags docker`): the heavy container's quota and weight, a light job's CPU beside a heavy one, two
  concurrent heavy runs from two temp repos queue in order while a light job starts at once, a real sleeping
  container is hung and a busy silent one is not, a SIGKILLed holder's lease is reclaimed, an OOM-killed job is a
  resource failure requeued once, and `observe` never delays a run. A soak on a real workstation before each
  scheduler release (synthetic heavy job, synthetic host load, Docker stopped, a signal, machine sleep).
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
- §4.8 defaults marked Proposed (30 s ramp, 1 s light and 3 s heavy spacing, 5 s reading age, memory margin, default
  memory ask, metrics retention, 15m queue) are set from the first week of `observe` data (§4.8.10); the 0.4 numbers
  (the 600 core-second heavy line, the 3m hang window, the 0.05-core idle threshold, the heavy weight 512) from
  `enforce` weeks.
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
| Scheduler review (2026-12-06) | CPU admission from a reading of other load that never settles; reduced grants fixed for a job's life; clocks used as verdicts; pushes past the agent budget | §4.8 rewritten for 0.4: lanes, no CPU admission, heavy quota and weights (measured), wall-clock `limits.run`, hang rule |
| Post-deploy migration | A comment wait counted anyone's comment; `match: health` could not require `ok: true` | §4.9: `author:` required on a comment wait; `health` `expect:` |
| 0.4 build | Designed: an idem error beside a clean step exit was a failure in `off`. Shipped: not tested in every mode; a step's own non-zero exit stays a failure. Why: verdict purity; 0.3.2 posted a failure for copy-out and hash errors, a known 0.3.1 follow-up | §7.1 |
| 0.4 build | Designed: the run label ranks failure first. Shipped: 0.3.2's order (busy or interrupt, not tested, resource, deadline, load, gate). Why: keeps the recorded labels stable; only a run with both a failure and a memory kill reads differently | §4.8.9 |
| 0.4 build | Designed: `weight: {mem: X}` works in 0.4. Shipped: it does: the memory is pinned and the lane is decided as for any job; the CPU part is read and ignored. Why: the first build still rejected a memory-only weight | §4.8 upgrading |
| 0.4 build | Designed: a heavy lease writes its quota as `Weight`. Shipped: any heavy lease, native and `idem lock --heavy` included, writes the cap as the legacy weight, and only a container job applies it as `--cpus`. Why: 0.3 must read a native heavy lease as busy | §4.8.1, §4.8.7 |
| 0.4 build | Designed: a heavy head and a light head wait independently. Shipped: while either lane's head waits as oversized, the other lane admits nothing new (`oversized-drain`). Why: an oversized job runs only on an empty machine and could starve behind short jobs; 0.3 drained the same way | §4.8.3 |
| 0.4 build | Designed: a stale heavy `idem lock` holder's group is stopped by the next waiter. Shipped: only while it is still the recorded group (`OwnsGroup`); a group whose leader exited is not stopped and its lease and lock are dropped; a live pid's lease is dropped at 6 h and never group-stopped; age counts from the command's start; `--timeout` must be under 6 h. Why: a reused group number, group 1, idem's own group or another user's group must never be signaled | §4.8.7 |
| 0.4 build | Designed: `--heavy` is a scheduler feature. Shipped: with `scheduler: off` it keeps its timeout and exit 3. Why: the timeout is the command's own bound, not a lease rule | §4.8.8 |
| 0.4 build | Designed: the wall clock keeps a generation guard and a "nothing is working" guard. Shipped: one timer from `Open`; both guards are gone, and the all-passed rule is checked in `RunJobs` (`allPassed`). Why: the guards served the paused clock | §4.8.5 |
| 0.4 build | Designed: admission is cheap on an idle machine. Shipped: each admission costs the 3 s spacing plus a machine sample of about 3.5 s on a Mac, taken outside the admit lock, and it counts against `limits.run`. Why: the sample is what 0.3 took; a memory-only sample is a candidate for a later 0.4 release | §4.8.3 |
| 0.4 build | Designed: hang condition 3 lists "a sleeping Mac". Shipped: dropped. Why: the monotonic clock does not count sleep. Also: the window starts at the first good read after a gap (up to one poll late); an image without `cat` has no detection and logs one line | §4.8.6 |
| 0.4 build | Designed: only the job's own processes hold a silent step. Shipped: a hang cannot complete while another job of the same run is inside a step. Why: jobs of a run share `/work` and cache volumes, and a job that waits on a lock a sibling holds read as hung (reproduced with `flock` on Docker). Residual: cache volumes shared across runs | §4.8.6 |
| 0.4 build | Designed: a `run:` line in a target can be network-off with a `hang:`. Shipped: it is always network-on with the 3m window and has no `hang:` key, so a `run:` hang is never a failure; the failure row of §4.9 applies to `jobs` steps only. Why: a `run` step is a synthetic job with `network: true` | §4.8.6, §4.9 |
| 0.4 build | Designed: a memory kill in a target posts `error` `not tested: machine busy`. Shipped: the same in `observe` too (no retry there), while the `idem` context of an ordinary run keeps 0.3.2's failure for that kill in `observe`. Why: the target's rule should not inherit the 0.3.2 label | §4.9 |
| 0.4 build | Designed: report and load JSON keep their fields. Shipped: both are version 2 (fields removed and renamed, listed in 4.8.9); hung runs leave the work median; `out of push time` and `idem error` are their own not-tested reasons. Why: the 0.3 grant figures no longer exist, and a hung run did only part of its work | §4.8.9 |
| 0.4 build | Designed: a job's lane is learned from its history. Shipped: the history is keyed by the repo's directory name, so a new worktree's first e2e is light until that directory has passed runs; declare `heavy: true`. Why: the metrics log names the repo by directory; revisited after the soak | §4.8.4, §4.8 upgrading |
| 0.4 build | Designed: an upgrade needs no config change. Shipped: idem 0.3.2 rejects `heavy:` and `hang:` with "field … not found" and no upgrade message (0.4 reads `idem:` first, §5); with a `heavy-lane:` line in the user config 0.3.2 prints `ignoring the idem user config: … field heavy-lane not found` and runs on the defaults, so a machine set to `enforce` runs 0.3.2 in `observe`; and a job or post-deploy step silent for 3m on purpose needs `hang:` or a `wait`. Why: 0.3 reads both files strictly, and the hang rule is new | §4.8 upgrading |
| 0.4 build | Designed: tickets of dead waiters are removed by the lease rule (pid gone and no container of its run). Shipped: by the waiter's pid alone, and a live pid whose process started after the ticket is a reused one; a waiter never removes its own ticket, and takes a new place if something else does. Why: a killed waiter's run kept its ticket at the head of its lane while the run's other container ran; a wall-clock limit on a ticket's age reaped live waiters after a sleep and let their job start without a lease | §4.8.1 |
| 0.4 soak | Designed: light jobs start at once; each lane head samples the machine before its decision, and admissions are 3 s apart machine-wide. Shipped: a decision reads the run monitor's newest reading while it is at most 5 s old and samples only without one; light admissions are 1 s apart and heavy ones 3 s, each lane counted from its own last admission; `last-admit` is still stamped for 0.3. Why: when three repos pushed at once (one heavy and three light admissions), light jobs queued 4.5 to 14.7 s behind one machine-wide spacing and a sample of about 3.5 s per head. idem's own leases are read under the admit lock and count at their ask, so a burst cannot overshoot the ceiling at any spacing; what a reading up to 5 s old can miss is memory outside idem, which no spacing bounds | §4.8.1, §4.8.3 |
