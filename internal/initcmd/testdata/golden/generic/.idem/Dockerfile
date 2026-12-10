# syntax=docker/dockerfile:1
# The gate image for idem (https://github.com/koficodedat/idem). Built and pushed by
# .github/workflows/idem-image.yml, never locally. `idem image inputs` hashes this file: change it and the
# workflow builds a new image.
# idem-profile: generic
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# Add what your checks need here, as root, before USER: compilers, git, make, language toolchains. Pin versions,
# and list any file they are read from (a .tool-versions, say) under image.inputs.files in .idem.yml, so the image
# is rebuilt when it changes. Jobs have no network: install everything now.

# Jobs run as gate, never root: some tests cannot fail as root.
RUN useradd --create-home --uid 1000 gate
USER gate
WORKDIR /work
