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

## Quick start

```sh
idem init        # writes .idem.yml, .idem/Dockerfile, the image workflow and the git hooks
                 # and prints the GitHub settings to add by hand
git push         # merge the image workflow; it builds the gate image
idem image bump  # pin the image it built; commit and push
idem image pull
git push         # from now on every push runs the gates first
```

`idem init` picks a profile from the files at the repository root and says which and why. It knows `pnpm` (a
`pnpm-lock.yaml`). For any other repo it writes the `generic` skeleton: a Debian image and one job, `check`, that
**fails on purpose** until you replace it with your own checks and add what they need to `.idem/Dockerfile`. Pass
`--profile pnpm` or `--profile generic` to choose. If several profiles match, init asks on a terminal and otherwise
exits 2 and names the `--profile` options.

A `.idem/Dockerfile` that init wrote carries a `# idem-profile: <name>` line. One written by an older init does not,
and keeps working (it is checked as `pnpm`). Running `idem init --force` on such a repo rewrites it with the line,
which changes the image inputs hash once: init says so, and after the image workflow has built the new image you run
`idem image bump`.

Other commands: `idem run [job…] [--native]`, `idem status`, `idem attest`, `idem doctor`, `idem lock`, and the hub
commands (`idem hub`, `idem wait`, `idem watch`, `idem queue`, see [The hub](#the-hub)).

**Keep the `idem:` minimum and the action pins in step.** A repo that uses a newer key (`heavy:` and `hang:` need
`idem: 0.4.0`) raises `idem:` in `.idem.yml`. The `setup` and `verify` actions install the idem release their own
commit pins, not the `idem:` minimum. If the pin in `.github/workflows/` is older than the keys in `.idem.yml`, CI runs
an old idem on the new file and `idem verify` fails with `field heavy not found in type config.rawJob`, with no
upgrade message (idem 0.3.2 and older do not read `idem:` first). Move the pins to the `actions-v<version>` commit
for at least the version `idem:` names. `idem doctor` notes a job that uses `heavy:` or `hang:` under a lower
`idem:` and a workflow whose `# vX.Y.Z` pin comment is older than `idem:`. It reads only files, never the network,
so a pin without that comment is not checked.

**Hooks.** `idem doctor` fails when `core.hooksPath` (any git config level, `~` expanded, a relative path taken from
the checkout) names a directory that is gone, as after moving a repo, or one without an executable `pre-push`.
Git then runs no hook and a push goes out ungated. Run `idem init` again. A missing `reference-transaction` hook is
only a note: a push is still gated, and `idem attest` posts the status.

**When the `idem` status is posted.** A status needs a commit that is on GitHub. The git hook posts it after a
push. `idem run` posts it only when the commit is already on GitHub. A full run on a commit that is not pushed yet
records a pass and posts nothing, so the first `ci` run can say `no idem status for <sha>`. Push the branch, then run
`idem run` again: it posts the status and reruns the failed check.

**A `pending` status.** When something that posts for idem has a commit queued or running, it posts `idem` as
`pending` ("queued #2 …", "running 5/8 …"). `verify` fails the `ci` check at once on a `pending` from a trusted login,
and says so; it does not poll (on `main` it first waits for GitHub to link the merged PR, whose pass it accepts). idem
reruns the failed `pull_request` or `pull_request_target` check when it posts the pass. A `pending` from anyone else is treated as no status:
it does not fail the check at once, but as the newest status it still hides an older pass. An `error` from a trusted login ("not tested: …", "cancelled: …") fails the check with its
reason; fix the cause and push again. The hub (next section) posts `pending` and `error`.

### The hub

The hub is one background process per machine. A push in a repo that uses it does not wait for the gate: the hook
hands the commit to the hub and returns in about a second. The hub runs the gate, one run after another in a queue
that survives a crash, and posts the `idem` status when it ends. GitHub already requires that status to merge, so the
push lands unverified and the merge cannot. A repo that is not added to the hub keeps today's synchronous hook.

**How a push works with the hub.**

```
$ git push
idem: queued 3f1c2ab (feature-x) · #2 in the queue · run r-20261208-141502-3f1c2ab
idem: the push goes ahead; the result arrives as the `idem` status. Follow it: idem wait 3f1c2ab
```

- A push to a feature branch returns at once. A newer push to the same branch replaces its older run.
- A push to the default branch (`main`, `master`, or the branch the remote calls HEAD) waits for the verdict, and
  exits 0 on pass, 1 on failure, 3 when it was not tested. Nothing reaches the default branch unchecked.
- If the hub is not running, the push is cancelled. It never goes through ungated.

**Set it up.**

```sh
idem hub install     # writes the launchd agent (macOS) or systemd user unit (Linux); starts nothing
```

`install` prints the one command you run yourself, and idem never runs it for you. On macOS it is this (with the
full path of the file it wrote):

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.idem.hub.plist
```

(On Linux it is `systemctl --user enable --now idem-hub.service`.) The hub then starts at every login and restarts
if it dies. The service file runs the installed idem (the Homebrew symlink), so `brew upgrade` is enough: the hub
finishes its working runs and restarts itself on the new version. Then, once per repo:

```sh
idem hub add         # in the repo: sets the local git config idem.hub=true (not committed)
idem doctor          # checks the service file, that the hub answers, and its PATH, Docker and token
```

**Use it.**

```sh
idem wait [commit|run-id] [--timeout 9m]   # follow a run; exit 0 passed, 1 failed, 3 not tested or error,
                                           # 4 cancelled or superseded, 124 --timeout ended first (run it again)
idem queue [--json] [--url]                # what runs and waits, in order, and posts waiting for GitHub;
                                           # --url: the run page's address (with its token, if hub.yml sets page-token)
idem watch [commit|run-id]                 # one run's progress and the live log of its running jobs;
                                           # no argument: the newest run of this repo. Ctrl-C leaves the run going
idem submit [commit]                       # queue a commit you did not push, or after the hub lost its state
idem hub status                            # is it running, what is it doing, its self-checks
idem hub logs                              # the end of its log
idem hub leases                            # what `idem lock` and `idem run --native` hold at the hub, by idem version
idem hub cancel <run-id|commit>            # cancel a run; the commit gets `error: cancelled: by the owner`
```

An agent with a tool call capped at 10 minutes pushes, then runs `idem wait --timeout 9m` and runs it again on 124.

**Host commands join the queue.** When a hub is running, `idem lock` and `idem run --native` ask it for a lease and
keep it while they run, so a heavy command takes its turn in the same order as the hub's runs. The repo need not be in
hub mode. The lease ends the moment the command's process does, however it ends. With no hub (or one that does not
answer within 300 ms) they work as before and say nothing. If the hub restarts while a command holds a lease, the
command keeps running and idem asks for the lease again. `idem doctor` also reads the scheduler's files and the metrics
log and says whether the old scheduler store is `safe to remove` yet (no idem older than 0.7.0 in the last 14 days). See
the design, §4.10.

**Stop or remove it.**

- `idem hub stop` asks the hub to finish its working runs (up to 15 s) and exit. The service manager starts it again.
  `idem hub restart` does the same on purpose; `idem hub restart --now` kills it at once and its runs requeue.
- To keep it off: `idem hub uninstall` prints the command that unloads it (on macOS,
  `launchctl bootout gui/$(id -u)/dev.idem.hub`). Run it, then `idem hub uninstall --remove-file` to delete the file.
- To take one repo out: `idem hub remove` (unsets `idem.hub`). Its pushes gate synchronously again.

**If the hub gets in your way, in this order.**

1. `idem hub remove` in that repo: the synchronous hook, for good.
2. `IDEM_SYNC=1 git push`: the synchronous hook for this one push, in a repo that stays in hub mode.
3. `scheduler: off` in `~/.config/idem/config.yml`: turns the machine scheduler off for synchronous pushes (design
   §4.8.8). Use it when the scheduler, not the hub, is the problem. It does not turn off the hub's queue: the hub queues
   by the heavy lane and memory in every mode, because queueing is its job, and a hub run under `off` behaves as in
   `observe` (no container limits). `idem hub status` prints the mode and says so.

**When Docker or the disk is in trouble.** The hub stops starting runs when Docker does not answer twice in a row, or
when the state or a git volume has under 2 GiB free (`min-free-gib` in hub.yml). Your pushes still go through and wait in
the queue; their status reads `queued · Docker is not answering` or `queued · low disk (1.4 GiB free)`, and so do
`idem queue` and the run page. A push to the default branch is held until its run has a verdict, so it waits out the
outage and says why (`idem: paused: ...`); other pushes go ahead. Runs that already work are not stopped for a low disk. The hub starts again by itself after
two good checks in a row (the disk, once it is 25% over the limit), so the fix is only to start Docker or free space:
`idem doctor` and `idem hub status` name the cause. A run whose Docker dies mid-run is not tested and retried once.

`~/.config/idem/hub.yml` (all optional): `concurrency: 6`, `keep-running: false`, `keep-days: 14`, `min-free-gib: 2` (0.5 to 4096),
`notify: false`, `policy: fair` (or `fifo`), `aging: 30m`, `page: true`, `page-port: 7717`, `page-token: false`,
`pr-comment: false`. The hub refuses to start on an unknown key. State lives in
`~/.local/state/idem/hub` (or `$IDEM_STATE_DIR`): plain JSON files you can read. The hub takes commands only on a unix
socket that only your user can open.

**The run page.** The hub also serves a read-only page on `http://127.0.0.1:7717/`: the queue, and for each run its jobs,
timings, outcome and the end of the running job's log (the last 64 KiB). Every status the hub posts links to it
(GitHub's "Details"). It is for a browser on the machine the hub runs on. It is **not reachable from another device**:
the link in GitHub's phone app does not open, and the status text (place, wait, running job, failed jobs) is what a phone
shows. It answers only `GET`, only to `127.0.0.1:<port>` or `localhost:<port>` as the host, changes nothing, and loads
nothing from elsewhere. `page: false` turns it off (and the links with it); `page-port` moves it. If the port is taken the
hub still runs, without the page, and says so once in its log.

**Other users of the machine can read it.** The page has no login by default: anyone who can open a connection to
127.0.0.1 on this machine can read it (queue, repo and branch names, log tails). That is you, on a one-user Mac. On a
shared machine turn it off with `page: false`, or set `page-token: true`: the hub then writes a random token to
`<state>/page-token` (mode 0600), and the page asks for it once (`?t=...`). The page then makes a session of its own
(32 random bytes, kept in memory, good for 8 hours, gone when the hub restarts), sets it as an HttpOnly, SameSite=Strict
cookie named `idem-hub-<port>`, and sends the browser on to the same address without the token, so the token is not
left in the address bar or in a Referer. The cookie never holds the token, but the session value is a bearer credential
for those 8 hours: nothing scopes a cookie by port over http, so a browser sends the cookies of 127.0.0.1 to every port
on the machine, and a server that another local user runs on any port can receive the cookie and replay it. The token
keeps out casual local access only; against a local user who can run a server, turn the page off.
`idem queue --url` and `idem watch` print the link that has the token (they ask the running hub where its page is, so
they print nothing when the hub has no page). A click on the commit status in GitHub also works: the page bounces it once
through a reload so that the Strict cookie is sent. The link on the commit status never has the token.

**A comment on the pull request.** With `pr-comment: true`, a run that ends in `failure` makes one comment on each open pull
request into this repository of the commit, naming only the failed jobs and the run link, and the next failure of that pull
request changes the same comment. It never comments on a pass and never copies a log. It is best effort: if GitHub does
not take it after 3 tries, the hub logs why and the status counts as delivered. Off by default.

**The order of the queue.** With `policy: fair` (the default) the hub gives out the heavy lane: a push that someone waits
on goes first, then a rerun that only needs its live jobs, then runs that have waited `aging` (30 minutes), then the
other runs by fair share, the repo that had its turn longest ago first. `policy: fifo` is first come, first served. A
queued status shows its place (`queued #2`) and, once every job of the repo has 5 passed runs in the metrics log, the
expected wait (`~4m`); until then it shows no wait, not a guess. The status changes only when the place, the wait or the
running job changes, a few times at most. `idem queue` shows the same, and `idem report` has a hub section with the time
from accepting a run to its verdict and how close the waits were. Design §4.10.

Not built yet: native runs and `idem lock` as hub clients, remote workers, and reaching the page from another device.
Design §4.10.

### The machine scheduler

Several runs (and your own e2e) can start at once on one machine. idem counts what they use in the Docker VM and on
the host and keeps a log of it under `~/.local/state/idem/metrics/`. By default it only **observes**: it records
what `enforce` would have done and never delays a run or limits its CPU or memory. Its verdict rules are
`enforce`'s, so in `observe` too a job a clock stops is not tested, and a hung job is stopped (below).

`scheduler: enforce` shares the machine like this from idem 0.4 (0.3.x also waits for CPU room and
may start a job with fewer cores than it asked for). The hang rule below is new in 0.4 too.

- **Heavy jobs run one at a time.** A job is heavy when `.idem.yml` says `heavy: true`. With `heavy` unset, it is
  heavy when its runs usually take at least 600 core-seconds of CPU (an e2e suite); `heavy: false` keeps it light. Heavy jobs from every repo and worktree wait in one FIFO. A heavy
  container gets a CPU quota at the ceiling (10.2 cores on a 12-CPU Docker VM at 85%) and a lower CPU weight.
- **Light jobs never wait for CPU** (install, lint, typecheck, most unit suites). They do not wait for the heavy
  lane (except while a job that needs the whole machine's memory is draining it); they start when their memory fits and the light jobs ahead of them have started. Under contention they have
  CPU priority: the heavy job runs at a lower CPU weight, so a light job that needs only a few cores gets them. That
  is a priority, not a share: a heavy job with many threads still uses more cores than a light job with few.
- **Memory decides admission**, as before: no more than 85% of each pool, other programs' memory counted, a job whose
  memory alone is over the ceiling runs alone, and a memory kill is retried once with 1.5 times the memory.
- **CPU load from outside idem never delays a job.** It only sizes `IDEM_CPUS`, the worker count idem suggests to a
  container job's test runner.
- **`limits.run` is the push's time budget**, waits included. A job still waiting past `limits.queue` ends the run
  with exit 3. If a job has already failed by then, the run is an ordinary failure (exit 1, failure posted).

In `observe` and `enforce` a job stopped by its own `timeout` or by `limits.run` is **not tested**, not failed: how
long a job takes says how busy the machine was, not whether the code works. With no job failing by itself, the push
is blocked with exit 3 ("not tested: too slow on this machine: e2e reached its 8m0s timeout, ran 8m0s with 5.9 of
12.0 cores", or "not tested: out of push time (limits.run 9m0s): e2e waited 6m10s for the e2e lock, held by beta e2e
@ 3f1c2ab, and never started"), nothing is recorded or posted,
and an earlier status stands; push again when the machine is quieter. A job with no output, CPU or disk use for 3
minutes (`hang:` per job, or `hang: off`) is **hung**: a failure when the job has no network, not tested when it has
(it may be waiting on the network). A busy job with no output is not hung. A run interrupted by Ctrl-C, SIGTERM or
SIGHUP is not tested either (exit 2, nothing recorded or posted). With `scheduler: off` a timeout is a failure, as
before, and there is no hang detection. A job named `install` with `network: true` that its own timeout stops is
first tried once more with twice the timeout (at most 20m), and says so ("install timed out after 4m0s, retrying once
with 8m0s"); a second timeout is not tested as above.

**Setting `timeout:` and `limits.run`.** A timeout is a safety net for a hung job, not a performance budget: set
a job's `timeout:` to about twice its quiet-machine p90 (`idem report --since 7d` prints it). A timeout at or below
the p90 stops about one run in ten before anything else is involved. `limits.run` has to hold your own pipeline
plus the wait for one heavy job ahead of you, because heavy jobs from every repo on the machine take turns: set it
to the p90 of your longest `needs:` chain plus the `timeout:` of the slowest heavy job any repo on the machine runs.
With a pipeline of 12 minutes and an 8-minute e2e elsewhere, that is 20 minutes. The 9-minute default fits a repo
with no heavy job, or a machine where only one repo pushes at a time. If `idem report` shows runs "out of push time",
raise it. A push that may wait longer than the tool or shell running it allows (an agent's call is often capped at
10 minutes) belongs in the background: run `git push` there, and read the result from `idem report` or the status.

```sh
idem load             # capacity, what idem and everything else is using, who is running, the queues
idem report --since 7d  # per repo and job: lane, durations, CPU work, not-tested runs and why, hangs
```

`~/.config/idem/config.yml` (all optional): `scheduler: off|observe|enforce` (default `observe`), `ceiling: 85`,
`queue: 15m`, `heavy-lane: 1`. In `.idem.yml` a job may set `heavy: true|false`, `hang: 3m|off` and
`weight: {mem: 4g}` (the `cpu` part of `weight` is ignored since 0.4). `idem lock <name> --heavy --mem 4g -- cmd`
does the same for a host command, with a timeout (`--timeout`, default 5m, under 6h): at it idem stops the command's
process group and exits 3. Design §4.8.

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
  comments by those logins, compared without regard to ASCII case. Anyone who can comment on the pull request can
  post the text, so without `author` the config is refused. A login is a string: quote one YAML would read as a
  number or `true`. A workflow's `GITHUB_TOKEN` comments as `github-actions[bot]`; keep the `[bot]`, and quote it
  inside `{…}`. Edits count; nothing is read from the comment but the text. `github-actions[bot]` comments for every
  workflow that uses `GITHUB_TOKEN`, and such a comment can quote a pull request's title, branch or commit message:
  use the most specific text the deploy comment has, with `{sha7}` or `{sha}`, so an earlier commit's comment does
  not count either.
- **Health:** `match: {health: {path: /api/health}}` needs a 2xx JSON object whose `sha` (or `field:`) names this
  commit. `expect: {ok: true}` adds that each listed top-level field equals its value, with its JSON type (`true`,
  not `"true"`; numbers by exact value). A health endpoint with no JSON shows nothing about the commit; check its
  status with `wait: {url: …}`.
- **Silent steps (idem 0.4):** the hang rule applies in `observe` too. A job with no network that is silent for 3m on
  purpose now fails: set `hang:` (which raises `idem:` to 0.4). A post-deploy `run:` step silent for 3m ends the
  target as `not tested: no progress`; wait for a URL with `wait: {url: …}`, or move the step into a job with
  `hang:`.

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

- [Design](docs/design.md): how it works and why, including what the trust model does and doesn't give, and the hub (§4.10).
- [Measurements]: container run times for real repos.
- [Releasing](docs/releasing.md).

Apache-2.0.
