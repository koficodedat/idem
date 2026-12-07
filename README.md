# idem

> Same commit, same result, on any machine.

idem makes your machine the CI for your own repos. Before a push leaves the machine, idem runs the repo's gates
inside a container image pinned by digest, on exactly the committed tree, and records what produced the result.
After the push it posts an `idem` commit status; a small step in GitHub Actions accepts it only when a trusted
login posted a success naming exactly that commit's tree. The slow checks (end-to-end tests, audits, secret
scans) stop costing Actions minutes, and anyone with the same commit and image can re-run it and compare.

- **Reproducible:** one image per platform, pinned by digest; jobs see only the committed tree, no host
  environment, no network unless a job asks for it (and then only to download what the lockfile pins).
- **Honest about what it proves:** the status is a claim by a trusted machine, with the tree, image, idem
  version and output checksums recorded so it can be checked, not a proof.
- **Fast enough to live with:** a re-push of the same tree reuses the pass and only re-runs the live checks
  (audit, secrets).

## Install

```sh
brew install koficodedat/tap/idem
```

or `go install github.com/koficodedat/idem/cmd/idem@latest`. idem needs `git` and a Docker-API runtime (Docker
Desktop, OrbStack, Colima or Podman's Docker socket).

## Quick start (a pnpm repo)

```sh
idem init        # writes .idem.yml, .idem/Dockerfile, the image workflow and the git hooks
                 # and prints the GitHub settings to add by hand
git push         # merge the image workflow; it builds the gate image
idem image bump  # pin the image it built; commit and push
idem image pull
git push         # from now on every push runs the gates first
```

Other commands: `idem run [job…] [--native]`, `idem status`, `idem attest`, `idem doctor`, `idem lock`.

**When the `idem` status is posted.** A status needs a commit that is on GitHub. The git hook posts it after a
push. `idem run` posts it only when the commit is already on GitHub. A full run on a commit that is not pushed yet
records a pass and posts nothing, so the first `ci` run can say `no idem status for <sha>`. Push the branch, then run
`idem run` again: it posts the status and reruns the failed check.

### The machine scheduler

Several runs (and your own e2e) can start at once on one machine. idem counts what they use in the Docker VM and on
the host and keeps a log of it under `~/.local/state/idem/metrics/`. By default it only **observes**: it records the delay and the grant `enforce` would have applied, and never
delays or limits a run. `scheduler: enforce` makes jobs wait for room (by default no more than 85% of each pool; a
job whose memory alone is over the ceiling runs alone, and for native runs and `idem lock` CPU too), limits a
container to its grant (a job with a guessed weight stays uncapped), refuses a run that waits past `limits.queue`
with exit 3, and retries a memory kill once. If a job has already failed when `limits.queue` ends the wait, the run
is an ordinary failure instead (exit 1, failure status posted) and the queued job is recorded as not started.
A container job whose whole CPU ask does not fit starts with fewer cores once its floor (a quarter of its ask, at
least 2 cores, never more than the ask) and its memory fit. Inside the container, `--cpus` is the grant and
`IDEM_CPUS` is the grant in whole cores; `IDEM_CPUS` is set only for container jobs in `enforce`, never for native
runs or `idem lock`, which wait for their whole ask. In `enforce`, `limits.run` counts only time in which a job is
working, and a job that never started is never reported as failed (in `observe` and `off` the run clock starts
with the run, as before).

In `observe` and `enforce` a job stopped by its own `timeout` or by `limits.run` is **not tested**, not failed: how
long a job takes says how busy the machine was, not whether the code works. With no job failing by itself, the push
is blocked with exit 3 ("not tested: too slow on this machine: e2e ran 8m0s with 5.9 of 12.0 cores"), nothing is
recorded or posted, and an earlier status stands; push again when the machine is quieter. Until idem can tell a hang
from a slow job, a hang ends the same way: never a pass. A run interrupted by Ctrl-C, SIGTERM or SIGHUP is not tested
either (exit 2, nothing recorded or posted). With `scheduler: off` a timeout is a failure, as before.

```sh
idem load             # capacity, what idem and everything else is using, who is running, the queue
idem report --since 7d  # per repo and job: durations, peaks, overlap, how often load got in the way
```

`~/.config/idem/config.yml` (all optional): `scheduler: off|observe|enforce` (default `observe`), `ceiling: 85`, `queue: 15m`.
A job can declare its size with `weight: {cpu: 4, mem: 4g}` in `.idem.yml`; `idem lock <name> --cpu 4 --mem 4g -- cmd`
does the same for a host command. Design §4.8.

## Post-deploy targets

Some checks only mean something against a deployed copy. A target in `.idem.yml` waits for a deploy, checks that the
hosted site is this commit's, runs jobs against it and posts a status `idem/<target>`:

```yaml
post-deploy:
  preview:
    on: pull_request
    url: https://pr-{pr}.example.dev
    env: {E2E_BASE_URL: "{url}"}
    steps:
      - wait: {workflow: ci.yml}
      - wait: {comment: "Preview (commit {sha7})", author: "github-actions[bot]"}
      - jobs: [build]
      - match:
          entry: {file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)'}
          health: {path: /api/health, field: build, expect: {ok: true}}
      - jobs: [e2e-hosted]       # a job marked `post-deploy: true`
  production:
    on: push
    url: https://example.dev
    env: {E2E_BASE_URL: "{url}"}
    steps:
      - wait: {workflow: deploy.yml}
      - jobs: [build]
      - match: {entry: {file: dist/index.html, pattern: '/assets/(index-[\w-]+\.js)'}}
      - jobs: [e2e-hosted]
```

`idem post-deploy` lists the targets. `idem post-deploy preview` runs one on HEAD. `--url <url>` replaces the target's
URL, still checks the guards and posts nothing.

`match: entry` passes only if the target's build is a function of the tree. idem builds the committed tree in a
container with **no `.git`** and passes `IDEM_TREE`, so a build that reads git (for example `git ls-tree` for a
build marker) makes a different entry file than the deploy workflow does, and `match: entry` never agrees. Read the
files, not git. While you try a new target, set a low `timeout`: `match` polls every 5 seconds until it.

- **Comment waits need an author:** `wait: {comment: <text>, author: <login>}` (or a list of logins) counts only
  comments by those logins, compared without regard to case. Anyone who can comment on the pull request can post
  the text, so without `author` the config is refused. A workflow's `GITHUB_TOKEN` comments as
  `github-actions[bot]`; keep the `[bot]`, and quote it inside `{…}`. Edits count; nothing is read from the comment
  but the text.
- **Health:** `match: {health: {path: /api/health}}` needs a 2xx JSON object whose `sha` (or `field:`) names this
  commit. `expect: {ok: true}` adds that each listed top-level field equals its value, with its JSON type (`true`,
  not `"true"`). A health endpoint with no JSON shows nothing about the commit; check its status with
  `wait: {url: …}`.
- **Migrating from a script:** a script that waited for the CI bot's "Preview … (commit <sha7>)" comment becomes
  `wait: {comment: "(commit {sha7})", author: "github-actions[bot]"}`. One that required the health JSON to say
  `ok: true` and name the build becomes `match: {health: {path: /api/health, field: build, expect: {ok: true}}}`.
  One that compared the hashed entry script with its own build becomes `match: {entry: …}`. A wait for a workflow
  run on the commit becomes `wait: {workflow: <file>}`.

- **Guards:** the working tree is clean. A `pull_request` target needs HEAD to be the head of one open PR into the
  default branch, the branch to contain `origin/<default>`, and a trusted `idem` success on HEAD. A `push` target needs
  HEAD to be `origin/<default>`. The `idem` status on HEAD must be posted by a trusted login; for an
  organization-owned repo, set `IDEM_TRUSTED` in the environment.
- **Legacy context:** a target's `legacy-context` may name any context except idem's own. A `pull_request` target
  posts it only when `origin/<default>`'s `.idem.yml` declares the same one for that target, so merge the key to
  the default branch first. idem prints the contexts it will post at the start of the run.
- **Exit codes:** 0 passed, 1 a job failed after the site was checked, 2 not tested (a guard, a wait, a match, a
  timeout, a status that could not be posted, or a newer attempt on the same commit), 3 the machine was busy.

Design §4.9.

## Docs

- [Design](docs/design.md): how it works and why, including what the trust model does and doesn't give.
- [Measurements]: container run times for real repos.
- [Releasing](docs/releasing.md).

Apache-2.0.
