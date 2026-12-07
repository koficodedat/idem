# Working on idem

idem is a Go CLI that runs a repo's CI on the owner's machine. `docs/design.md` is the spec; read the section you
change before changing it.

## Build and test

```sh
go build ./... && go vet ./... && go test ./...
make lint        # gofmt and vet
make test-docker # integration tests that need a Docker-API runtime
```

- Run tests as a normal user, not root. `internal/lock` `TestUnwritableDirFailsAtOnce` fails as root.
- Look up a library's API before coding against it. Don't rely on memory.

## How to change code

- Test first. For new behavior, write the failing test, make it pass, then revert the fix once and confirm the
  test fails. A test that passes without the fix proves nothing.
- Keep functions and packages small. Packages live under `internal/`; `cmd/idem` only wires them.
- Plain English, US spelling, short sentences in code comments, docs, commits and PR titles.
- No attribution lines (no `Co-Authored-By`, no "generated with") in commits, PR descriptions or files.
- Commit as the repo owner. Check `git config user.email` before committing.

## Branches, PRs and merging

- Never commit to `main`. Branch, open a PR, wait for CI (`test (ubuntu-latest)`, `test (macos-latest)`,
  `setup-action`) and read the CodeRabbit comments. Fix the real ones and say why for the rest.
- Agents may open and squash-merge PRs once CI is green. Delete the branch afterwards.
- Do not publish without the owner's say-so: no release tags (`v*`, `actions-v*`), no GoReleaser run, no Homebrew
  or action pin changes that point at an unreleased version.

## Fixed decisions

- Design §12 (roadmap after v0) does not change without the owner.
- Scheduler (design §4.8): daemonless; observe by default and measure before enforcing; memory, swap and memory
  pressure from outside idem count as "other" in admission; CPU load from outside idem is recorded and never delays
  a job; heavy jobs wait in one FIFO across the machine and run one at a time on a workstation (`heavy-lane: 1`;
  more only on a machine that runs nothing else, with the owner's say-so); 85% ceiling (each pool's memory, and a heavy
  container's CPU quota); a run that cannot get the machine within `limits.run` or `limits.queue` blocks the push
  (exit 3); stay inside the Docker VM allocation. Numbers marked Proposed are placeholders until measured.
  Amended by the owner on 2026-12-06 (0.4): other CPU load used to count in admission too. On a shared workstation
  that reading never settles, so jobs either waited forever or ran with a quota cut for their whole life, and the
  clocks turned that into failures (design §4.8, "What changed in 0.4").
- Config: repo `.idem.yml`; user `~/.config/idem/config.yml` (`scheduler: off|observe|enforce`, `ceiling`,
  `queue`, `heavy-lane`).

## Keep this repo generic

idem is public. Don't put other repos' names, their test names or timings, machine, host or user names, container
names or account names in code, tests, fixtures, docs, commits or PRs. Use neutral stand-ins (`alpha`, `beta`).
Plans, measurements, and adopter or migration notes live in a private notes repo, not here.
