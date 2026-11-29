# idem

> Same commit, same result, on any machine.

idem makes your machine the CI for your own repos: gates run before a push inside a container image pinned by
digest, the result records what produced it, and a small GitHub Actions step accepts it only for exactly that
commit.

Status: design phase. See the open design PR.
