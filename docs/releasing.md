# Releasing idem

Releases are made from the owner's machine with GoReleaser and the owner's `gh` login: no release secret lives
in CI. The `setup` and `verify` actions pin each version's binary checksums, so a release is two commits.

1. **Tag and publish the binaries.** On an up-to-date `main` with green CI:

   ```sh
   git tag -a v<version> -m "idem <version>" && git push origin v<version>
   GITHUB_TOKEN=$(gh auth token) goreleaser release --clean
   ```

   This builds darwin/linux × amd64/arm64, publishes the GitHub release with `checksums.txt`, and updates the
   Homebrew cask in `koficodedat/homebrew-tap`.

2. **Pin the actions.** Set `IDEM_VERSION` and the two Linux checksums from `checksums.txt` in
   `setup/action.yml` and `verify/action.yml`, open a PR, merge it, then tag the merge commit:

   ```sh
   git tag -a actions-v<version> -m "actions for idem <version>" <merge sha> && git push origin actions-v<version>
   ```

   `idem init` resolves `actions-v<its version>` to that commit and pins `koficodedat/idem/setup@<sha>` and
   `koficodedat/idem/verify@<sha>` in the workflows it writes.

3. **Check.** `brew install koficodedat/tap/idem && idem version`, and on a repo: `idem doctor`.

## The machine scheduler

`scheduler: observe` is the default; `enforce` is implemented but opt-in (design §4.8.8). Before tagging a
release that changes the scheduler, run `idem doctor` (it reports the mode and whether the metrics directory is
writable) and `idem report` on a machine with real runs. Switching the default to `enforce` is a separate release
decided from a week of `idem report` output (§4.8.10).
