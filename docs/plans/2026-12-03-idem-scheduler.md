# idem machine scheduler Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add the machine-wide scheduler of design §4.8: runs from all repos and worktrees on one machine queue for
room, measured against what the machine is actually doing (idem's own work and everything else). Ship it first in
`observe` mode so a week of data decides the defaults, then in `enforce` mode.

**Architecture:** Daemonless. State is files under `~/.local/state/idem/sched/` (tickets, leases, last sample) and a
metrics log under `~/.local/state/idem/metrics/`. Pure packages hold the decisions (admission, weights, outcome
classes, report aggregation) and carry most tests; thin I/O code samples the host and Docker. The existing
`internal/lock` code (atomic hard-link create, staleness) is reused for `admit.lock` and leases. Each task is one PR
to `main`, reviewed and merged on green CI, as in the v0 plan.

**Tech stack:** as v0 (Go, cobra, yaml.v3). No new dependency without a reason in the PR. Host and Docker readings
come from `sysctl`, `vm_stat`, `memory_pressure`, `/proc` and the `docker` CLI; their parsers are pure functions over
captured output.

**Spec:** `docs/design.md` §4.8, plus the small edits in §3, §4.5, §5, §6.4 and §10. Evidence for the defaults is in
§4.8's opening paragraph; the Proposed defaults are set from the observe data (Task 9).

## Global Constraints

- **`observe` never delays, limits or fails a run.** Any scheduler error in `observe` is logged and ignored; the run
  proceeds exactly as before.
- The scheduler never signals, throttles or kills a process idem did not start.
- Nothing leaves the machine. The metrics log holds no source, logs or paths; repo names only.
- `.idem.yml` stays `version: 1`; the new keys (`weight`, `limits.queue`) are optional. A repo using them raises its
  `idem:` minimum.
- Exit codes are unchanged; exit 3 gains the "machine busy" meaning (design §5).
- Time limits and defaults marked Proposed are not hard-coded as final: each lives in one named constant with a
  comment pointing to §4.8.10.
- Every pure package gets table-driven tests. Parsers of OS output are tested against fixtures captured on the
  owner's Mac and on Linux, kept under `testdata/`.

## Review Focus

1. Concurrent admission: two idem processes admitting at the same instant must not both fit into the last free
   slot. → Task 3 tests with many goroutines and processes.
2. A holder killed with SIGKILL mid-run: its lease and ticket must be reclaimed and its containers reaped without
   deadlocking later runs. → Task 3, Task 5 integration tests.
3. A linked worktree, a repo path with spaces: leases and the metrics log resolve to the machine-wide directories.
4. `observe` is truly inert: a run's outcome, exit code, records and timing are the same with the scheduler on or off
   (apart from the added fields). → Task 5 test.
5. macOS memory: the kernel's pressure level sits at 2 (warning) even when idle, so the decision uses the free
   percentage and the swap-out rate, and only level 4 blocks. CPU uses utilisation over an interval, not load. → Task 2, Task 4.
6. Exit 3 for "machine busy" must not be confusable with a record refusal in hooks. → Task 8 hook tests.

---

### Task 0: Capture fixtures on the owner's Mac (no idem code)

**Files:** Create `internal/sample/testdata/` fixtures and a short note in `docs/measurements.md`.

- [ ] **Step 1:** On the Mac that runs the gates, capture, idle and under a puhls e2e: `sysctl hw.ncpu hw.memsize
  vm.loadavg kern.memorystatus_vm_pressure_level`, `vm_stat`, `memory_pressure`, `top -l 1 -n 0`, `uptime`, `docker info
  --format '{{json .NCPU}} {{json .MemTotal}}'`, `docker stats --no-stream --format '{{json .}}'`, the Docker Desktop
  settings keys (`Cpus`, `MemoryMiB`, `SwapMiB`, `DiskSizeMiB`, capitalised in the file), and two CPU readings a second
  apart (`iostat -c 2 -w 1` and `top -l 2 -s 1`) to see which gives a true interval utilisation. Capture the same on
  Linux where available. Two near-idle snapshots are in `internal/sample/testdata/` (puhls and trigger sessions, 2026-12-03); a loaded
  snapshot taken during a real gate, and the second `CPU usage` line of `top -l 2 -s 1`, are still needed.
- [ ] **Step 2:** Record the Docker Desktop VM's CPUs and memory and the current `--parallel`/Playwright worker
  settings per repo.
- [ ] PR (fixtures and notes only).

### Task 1: Config

**Files:** `internal/config/*` (`weight`, `limits.queue`), `internal/userconfig/*` (new: `~/.config/idem/config.yml`).

**Produces:** `type Weight struct { CPU float64; Mem int64 }`; `Job.Weight *Weight`; `Limits.Queue time.Duration`
(default 15m); `userconfig.Load() (Config, error)` with `Scheduler` (`off|observe|enforce`, default `observe`),
`Ceiling` (percent, default 85, range 50–100) and `Queue`.

- [ ] Strict decoding and errors as for `.idem.yml`: unknown keys, bad units (`4g`, `512m`), ceiling out of range.
- [ ] A missing user config is the defaults, not an error.
- [ ] Tests: table-driven for every key and error; `limits.queue` overrides the user default.
- [ ] PR, review, merge.

### Task 2: Pure core: pools, other load, admission

**Files:** `internal/sched/{pool.go,admit.go,weights.go}`, tests.

**Produces:**
```go
type Pool struct { CPU float64; Mem int64 }                 // capacity or used, in cores and bytes
type Sample struct { At time.Time; Host, VM Pool; HostCap, VMCap Pool; Load1 float64; MemPressure int }
type Lease struct { ID, Repo, Sha, Job string; Weight Pool; Admitted time.Time; Measured Pool }
func Other(s Sample, leases []Lease, now time.Time) (host, vm Pool)
func Decide(s Sample, leases []Lease, want Pool, ceiling float64, now time.Time) (ok bool, why string)
func LearnWeight(history []Pool, fallback Pool) Pool       // p90 of the last 10, else fallback
```

- [ ] `Other` = used minus the measured use of idem's leases; during a lease's first 30 s it counts
  `max(measured, weight)`. Never negative.
- [ ] `Decide` tests both pools and both dimensions; macOS memory uses free percentage and swap-out rate, and
  `MemPressure` blocks only at 4; a want above the ceiling is admitted only with no other lease; every refusal
  returns a reason naming the pool and dimension.
- [ ] Tests: table-driven, including ramp-up, other load rising, an empty machine, and the oversized job.
- [ ] PR, review, merge.

### Task 3: Tickets, leases and the admit lock (I/O)

**Files:** `internal/sched/{store.go,queue.go}`, tests; reuses `internal/lock`.

**Produces:** `func (s Store) Ticket(ctx, who Holder) (*Ticket, error)`; `func (s Store) Admit(ctx, t *Ticket,
want Pool, decide func(Sample, []Lease) (bool, string), note func(string)) (*Lease, release func(), err error)`;
heartbeat every 5 s; `func (s Store) Leases() []Lease` with stale ones reaped by the §4.5 rule.

- [ ] FIFO by ticket sequence taken under `admit.lock`; one admission per 3 s; waiters poll with backoff and
  re-check when a lease disappears.
- [ ] Dead waiters' tickets and dead holders' leases are removed (pid gone **and** no container with the run label).
- [ ] Tests: concurrent admission never over-admits (goroutines and a multi-process test); SIGKILLed holder reclaimed;
  ordering across two repos.
- [ ] PR, review, merge.

### Task 4: Samplers and Docker readings

**Files:** `internal/sample/{host_darwin.go,host_linux.go,parse.go,docker.go}`, tests with the Task 0 fixtures.

**Produces:** `func Take(ctx) (sched.Sample, error)`; `func ContainerStats(ctx, labels) ([]sched.Pool, error)`.

- [ ] Pure parsers for each command's output; the platform files only run the commands. `vm_stat` reads its page size
  from the header (16384 on Apple Silicon). Non-idem containers (no `idem.run` label) count as other in the VM pool.
  Open: the Docker VM's host footprint (`com.apple.Virtualization.VirtualMachine`, 2.6 GB resident and 36% CPU on the
  trigger snapshot while the container reported 8 GiB) does not equal the sum of container stats. Settle in Task 2 how
  the host pool avoids counting the VM twice, for example by excluding the VM process from host "other".
- [ ] Docker VM capacity from `docker info`; container use from `docker stats --no-stream`, matched to leases by the
  `idem.run` label.
- [ ] A failing sampler returns a clear error; callers decide (observe ignores it, enforce waits and retries, then
  refuses with exit 3 after `limits.queue`).
- [ ] PR, review, merge.

### Task 5: Metrics log and run-record fields

**Files:** `internal/metrics/*`, `internal/record/store.go` (run record fields), runner integration.

**Produces:** `metrics.Append(Line) error` (monthly `.jsonl`, atomic append, 90-day prune, size cap);
`record.Run` gains `QueueMs`, per-job `PeakCPU`, `PeakMem`, host and other load, and `Outcome`
(`pass|gate|load-affected|resource|cancelled-deadline`); `func Classify(...) Outcome` (pure).

- [ ] `Classify`: load-affected when a failure or timeout happened with host load above the ceiling; resource for OOM
  and exhaustion errors; cancelled-deadline carries N of M jobs passed.
- [ ] Runner takes tickets and leases for every job in `observe` and `enforce`, records peaks from container stats,
  and writes the metrics line. In `observe` it never waits.
- [ ] Native runs and `idem lock` take leases (`--cpu`, `--mem` on `idem lock`).
- [ ] Test: a run with the scheduler on and off has the same outcome, exit code and job order (Review Focus 4).
- [ ] PR, review, merge.

### Task 6: `idem load`, `idem report`, queue line in `idem status`

**Files:** `internal/cli/{load.go,report.go}`, `internal/report/*` (pure aggregation), tests.

- [ ] `idem load [--json] [--watch]`: capacity, used, idem's share, other, ceiling, leases, queue.
- [ ] `idem report [--since 7d] [--json]`: per repo and job p50/p90 duration, queue wait, peak CPU and memory,
  overlap rate, load-affected rate, cancelled-deadline rate, how often the ceiling would have delayed a run.
- [ ] `idem status` shows the queue position of a waiting run.
- [ ] Tests: aggregation over fixture logs; JSON schema stays stable (`version` field).
- [ ] PR, review, merge.

### Task 7: Release the observe version

- [ ] Default `scheduler: observe`. Update README and `docs/releasing.md`; tag per `docs/releasing.md` and bump the pin
  in the three repos with `idem image bump` where needed.
- [ ] `idem doctor` reports the scheduler mode and whether the metrics directory is writable.

### Task 8: Enforce mode

**Files:** `internal/sched`, `internal/runner`, `internal/docker/args.go`, `internal/cli`, `internal/initcmd`.

- [ ] Admission waits for the head ticket and `Decide`; `limits.run` starts at admission; `limits.queue` expiry exits
  **3** with the holders and an estimate, records nothing as a gate failure, never a pass.
- [ ] Container `--cpus` from the weight and `--memory` at 125% of the memory weight.
- [ ] OOM or exhaustion: requeue once at weight × 1.5, then exit 3 with the peaks.
- [ ] Live view line "queued behind …, position n"; pre-push hook prints the same and keeps the push blocked.
- [ ] `idem init` writes the Playwright worker count from the CPU weight.
- [ ] Tests: queue order, queue timeout, requeue once, exit codes, hook output (Review Focus 6).
- [ ] PR, review, merge.

### Task 9: Measure, decide, switch

- [ ] Run `observe` for at least 7 days including normal multi-repo, multi-agent days.
- [ ] `idem report --json` per repo; set the Proposed defaults (ramp, spacing, memory margin, per-type weights,
  `limits.queue`, `limits.run` per repo) using the signal table in §4.8.10. Record each decision in
  `docs/measurements.md` with the number that decided it, and in the decisions log (Trigger's, until `docs/decisions.md`
  is copied here, design header).
- [ ] Switch the default to `enforce`; compare the following week's report; write the result in
  `docs/measurements.md`.
- [ ] Decide from the report, not before: reuse of passed jobs after a cancel, a flaky-test flag, retry on timeout.
  Each becomes its own design change if the signals point to it.
