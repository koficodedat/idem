# syntax=docker/dockerfile:1
# The gate image for idem (https://github.com/koficodedat/idem).
FROM node:24.19.0-bookworm@sha256:4196d66a565c6f195728d9952f161f4adfe2ad753052a08b7ec7f1c5a6bda42b

ARG PLAYWRIGHT_VERSION=1.65.1
RUN corepack enable
USER node
ARG PACKAGE_MANAGER=pnpm@12.18.0
WORKDIR /work
