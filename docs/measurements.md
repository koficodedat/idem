# Task 0 measurements (2026-11-29)

Measured on the owner's Mac: Apple Silicon (arm64), 12 cores, 32 GB; Docker Desktop 29.8.2 with 12 CPUs and
18.8 GB. The machine was busy throughout (load average 10–17 from other work), so container times are an upper
bound. Each repo's `origin/main` was exported into a volume and every T1 gate ran in its own container from one
throwaway image ([Dockerfile](measurements/Dockerfile), 5.26 GB: `node:24.19.0-bookworm`, pnpm 12.18.0,
Playwright 1.65.0 + 1.65.1 Chromium and WebKit). Script: [measure.sh](measurements/measure.sh).

## Today on the host

Median of the last 20 full T1 runs from `.git/local-ci/pass/` (puhls' records have no durations).

| Repo | Total | e2e | unit | sim |
|---|---|---|---|---|
| addo | 172 s (max 210) | 165 s | 4.0 s | 46.3 s |
| duly | 269 s (max 362) | 214 s | 47.9 s | — |

## In containers

Times in seconds, one container per gate, store cache warm.

| Gate | addo | duly | puhls |
|---|---|---|---|
| export (tree → volume) | 0.7 | 0.4 | 0.6 |
| install (`--frozen-lockfile`, from cache) | 4.3 | 8.3 | 9.9 |
| install, cold store | 4.7 | 7.8 | 9.3 |
| check | 0.4 | 0.5 | 0.6 |
| typecheck | 0.5 | 0.7 | 1.1 |
| unit | 4.9 | 58.2 | 9.1 |
| sim | 46.1 | — | — |
| build | 2.4 | 3.5 | 5.7 |
| e2e | 207.2 | 307.9 | 374.5 |
| audit | 0.8 | 0.7 | 0.8 |
| **sum** | **267** | **380** | **402** |

## Findings that changed the design

1. **`--network none` makes browsers report offline.** Chromium's `navigator.onLine` is false without a
   non-loopback interface; 78 of puhls' 663 e2e tests failed. A Docker `--internal` network fixes that but lets
   jobs reach services in the Docker host's network through the bridge gateway (also with
   `gateway_mode_ipv4=isolated`). Adopted: a per-run **network holder** with a dummy interface and a black-hole
   default route (design §4.4). Chromium and WebKit both report online in it; nothing outside loopback is
   reachable; DNS fails in ~50 ms (with the default resolver it hung 10 s per lookup).
2. **pnpm 12 downloads its own exact binary on first use** ("Downloading the pnpm 12.18.0 binary"), which fails
   without network. The image must run pnpm once at build time in a directory whose `packageManager` names the
   version, so the binary is baked in. `idem init`'s Dockerfile template does this.
3. **Install is cheap (4–10 s).** No `node_modules` seed or other reuse of installed output (design §4.3).
4. **Jobs ran as root**, so duly's "a lock directory it can't write fails at once" test can't fail. The
   Dockerfile template runs jobs as the image's non-root `node` user.
5. **The workspace has no `.git` and no sha.** addo's `hooks.test.ts` "leaves Addo's own local-ci records alone"
   needs `.git` (it goes away with the T1 code in migration), and addo's `host.spec.ts` RG16 test expects a 12-hex
   build marker but gets `unknown`. Adopted: idem passes `IDEM_TREE=<tree sha>` (tree-derived, so reuse by tree
   stays sound); builds that want a marker use its first 12 characters.

## Linux-only differences to triage in migration

| Repo | Test | Result in the container |
|---|---|---|
| puhls | `player.spec.ts:433` Puhls+ smart audio, all 3 projects | fails (on-device audio processing) |
| puhls | `restore.spec.ts:125` reload restores scroll and article, all 3 projects | fails |
| puhls | `player-features.spec.ts:453` transcript past stitched ads (desktop) | fails |
| addo | `host.spec.ts:278` RG16 build marker, chromium + webkit | fails until the build reads `IDEM_TREE` |
| duly | all 401 e2e tests | pass |

## Decisions

- `limits.run` default stays **9m**: the slowest repo (puhls, 402 s under load 10) leaves about 25% margin,
  and the run stays under agents' 10-minute tool timeout.
- `limits.job` default stays **5m**; e2e is longer everywhere (207–375 s), so `idem init` writes
  `timeout: 8m` on the e2e job.
- `parallel` default stays **2**: e2e dominates every repo and Playwright already uses 6 workers inside it;
  parallel jobs would mostly overlap seconds-long gates. Revisit with the web UI's timing data.
- No `node_modules` seed (finding 3).
