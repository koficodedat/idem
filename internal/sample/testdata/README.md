# Sampler fixtures

Raw output of the host and Docker commands the scheduler's parsers read (design §4.8.2), captured on the owner's
Mac (Apple Silicon, 12 cores, 32 GiB, macOS 15.6.1, Docker Desktop 29.8.2, VM 12 CPUs / 18 GiB) on 2026-12-02/03.

| Directory | Captured | Machine state |
|---|---|---|
| `darwin-arm64-idle-puhls` | 2026-12-03 01:38 UTC | Near idle: load 5.8, no idem or Playwright run, one unrelated container. |
| `darwin-arm64-idle-trigger` | 2026-12-03 02:29 UTC | Near idle: load 3.5, same unrelated container, one busy WebKit tab. |

Not captured yet: a **loaded** snapshot taken during a real gate (Task 0 step 1), and a second CPU reading a second
apart (`top -l 2 -s 1`, only its second `CPU usage` line, and `iostat -c 2 -w 1`). The `iostat` file here shows two
lines (18/11/71 then 11/9/80) and does not say whether the first is since boot.

Edits made by the capturing sessions: hostnames replaced with `<host>`, the local user with `<user>`, and an
unrelated container's name with `<other-project-container>` in the trigger set. `top_header.txt` keeps only the
header (the per-process rows are not needed by any parser). Docker Desktop's settings keys are capitalised in the
file (`Cpus`, `MemoryMiB`, `SwapMiB`, `DiskSizeMiB`).
