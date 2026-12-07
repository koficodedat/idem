# Sampler fixtures

Raw output of the host and Docker commands the scheduler's parsers read (design §4.8.2), captured on the owner's
Mac (Apple Silicon, 12 cores, 32 GiB, macOS 15.6.1, Docker Desktop 29.8.2, VM 12 CPUs / 18 GiB) on 2026-12-02/03.

| Directory | Captured | Machine state |
|---|---|---|
| `darwin-arm64-idle-a` | 2026-12-03 01:38 UTC | Near idle: load 5.8, no idem or Playwright run, one unrelated container. |
| `darwin-arm64-idle-b` | 2026-12-03 02:29 UTC | Near idle: load 3.5, same unrelated container, one busy WebKit tab. |
| `darwin-arm64-loaded-a` | 2026-12-04 20:58 UTC | Synthetic load, not a real gate: 40 busy processes, 6 GiB touched, a container using about 5 cores next to the unrelated one. Load 59 on 12 cores, 0.0% idle in both `top` samples, memory pressure level 2, 45% free, swapouts still climbing (about 400,000 in the minute before). |

`darwin-arm64-loaded-a` is the full output of `top -l 2 -s 1 -n 0` (two samples) and of `iostat -c 2 -w 1`, and
`0-time.txt` holds the start and end of the capture. In that snapshot the first `iostat`
line is clearly since boot (11/4/85 against 52/48/0 for the interval). The first `top` sample is also saturated
(38.4% user, 61.6% sys, 0.0% idle), so under load it does not look like a since-boot figure; the parser still reads
the last line, the one that surely covers the full second. Not captured yet: a snapshot taken during a real gate.

`cgroup/` holds the output of one `docker exec <ctr> cat /sys/fs/cgroup/cpu.stat /sys/fs/cgroup/io.stat
/sys/fs/cgroup/io.pressure /sys/fs/cgroup/memory.pressure` (design §4.8.6), captured on 2026-12-07 from throwaway
`busybox:1.37` containers on the same Mac (Docker Desktop 29.8.2, kernel 7.0.14-linuxkit, cgroup v2, private cgroup
namespace). The files are concatenated with nothing between them, and `io.stat` is empty until the container's first
block I/O, so the parser places lines by their shape and order.

| File | Container |
|---|---|
| `cgroup/fresh-no-io.txt` | Just started, `sleep`: empty `io.stat`. |
| `cgroup/wrote-20mib.txt` | After a 20 MiB `dd` and `sync`, then a busy loop. |
| `cgroup/io-pressure.txt` | `--memory 24m`, writing and reading 200 MiB in a loop: `io.pressure` some avg60 4.65. |
| `cgroup/two-devices.txt` | Not captured: `wrote-20mib.txt` with a second device line and a memory pressure of 12.50 added by hand, in the same format. The Docker Desktop VM shows one device. |

Edits made by the capturing sessions: hostnames replaced with `<host>`, the local user with `<user>`, and an
unrelated container's name with `<other-project-container>` in the delta set; in the loaded set the same container
is named `other-local`. `top_header.txt` keeps only the
header (the per-process rows are not needed by any parser). Docker Desktop's settings keys are capitalised in the
file (`Cpus`, `MemoryMiB`, `SwapMiB`, `DiskSizeMiB`).
