# Releasing idem

Releases are made from the owner's machine with GoReleaser and the owner's `gh` login: no release secret lives
in CI. The `setup` and `verify` actions pin each version's binary checksums, so a release is two commits.

1. **Test against real Docker, before tagging.** CI runs only `make lint` and `make test`, and once the tag is
   pushed the release and the Homebrew cask are public. On an up-to-date `main`:

   - `IDEM_DOCKER_REQUIRE=1 make test-docker` on a machine with a Docker-API runtime and a Docker VM of at least 4
     CPUs. A skipped test did not pass; with that variable set a skip fails the target.
   - One `enforce` run of a heavy job (`heavy: true`), using a local build (`make build`, then `bin/idem run`) with
     `scheduler: enforce`, on a repo with Docker. It exercises `--cpus` on a quota such as 10.200000000000001
     (through `FormatCPUs`) and `--cpu-shares`. Check that every job's container starts.
   - For a window of real pushes under `enforce`, the candidate must be the `idem` the hooks find: they run
     `command -v idem`, so Homebrew's idem wins unless it is unlinked. Run `brew unlink idem`, then
     `ln -s "$PWD/bin/idem" "$(brew --prefix)/bin/idem"`. `make build` stamps the version `0.0.0-dev`: `idem version`
     prints that, and a `-dev` build passes every `idem:` minimum. Afterwards remove the link and run
     `brew link idem`.
   - Check the metrics of that window (`~/.local/state/idem/metrics/`): every line written in it carries
     `"idem":"0.0.0-dev"`. A line with another version came from another idem (a shell or hook that found the
     released one), and the window did not test the candidate alone.

   - `scripts/hub-e2e.sh` (about three minutes; Docker, busybox, git and gh, no token): a real hub process, real
     pushes through the hooks and a fake GitHub. It covers a branch push, a newer push replacing an older run, a
     push to the default branch that waits, a failing job, `idem hub cancel`, a push with the hub stopped,
     `IDEM_SYNC=1`, a hub killed mid-run and restarted, a hub stopped mid-run, a push that lands after its run
     ended, and two repos at once, and ends by checking that no container, lease or process is left. It uses a
     scratch directory and never touches your own hub. `IDEM_BIN=bin/idem scripts/hub-e2e.sh` tests a build.

   `idem version` and `idem doctor` never start a job container, and only Docker checks the values idem passes to
   `docker run`: 0.3.0 passed a learned ask as `--cpus 1.5087000000000002`, which Docker refuses as too precise,
   while every unit and fake test passed.

2. **Tag and publish the binaries.** On that `main` with green CI:

   ```sh
   git tag -a v<version> -m "idem <version>" && git push origin v<version>
   GITHUB_TOKEN=$(gh auth token) goreleaser release --clean
   ```

   This builds darwin/linux × amd64/arm64, publishes the GitHub release with `checksums.txt`, and updates the
   Homebrew cask in `koficodedat/homebrew-tap`.

3. **Pin the actions.** Set `IDEM_VERSION` and the two Linux checksums from `checksums.txt` in
   `setup/action.yml` and `verify/action.yml`, open a PR, merge it, then tag the merge commit:

   ```sh
   git tag -a actions-v<version> -m "actions for idem <version>" <merge sha> && git push origin actions-v<version>
   ```

   `idem init` resolves `actions-v<its version>` to that commit and pins `koficodedat/idem/setup@<sha>` and
   `koficodedat/idem/verify@<sha>` in the workflows it writes.

4. **Check.** `brew install koficodedat/tap/idem && idem version`, and on a repo: `idem doctor`.

## The machine scheduler

`scheduler: observe` is the default; `enforce` is implemented but opt-in (design §4.8.8). Before tagging a
release that changes the scheduler, run `idem doctor` (it reports the mode and whether the metrics directory is
writable) and `idem report` on a machine with real runs. Switching the default to `enforce` is a separate release
decided from a week of `idem report` output (§4.8.10).
