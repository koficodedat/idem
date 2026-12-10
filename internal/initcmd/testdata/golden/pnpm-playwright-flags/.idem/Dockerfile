# syntax=docker/dockerfile:1
# The gate image for idem (https://github.com/koficodedat/idem). Built and pushed by
# .github/workflows/idem-image.yml, never locally. `idem image inputs` hashes this file, .nvmrc and
# packageManager and the Playwright version: change any of them and the workflow builds a new image.
FROM node:24.19.0-bookworm@sha256:4196d66a565c6f195728d9952f161f4adfe2ad753052a08b7ec7f1c5a6bda42b

ARG PLAYWRIGHT_VERSION=1.65.1
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright
# Browsers and their OS packages (needs root). Add firefox if a Playwright project uses it.
RUN npx -y playwright@${PLAYWRIGHT_VERSION} install --with-deps chromium webkit \
 && chmod -R a+rX /ms-playwright \
 && rm -rf /root/.npm
RUN corepack enable

# Jobs run as node. pnpm is warmed up as node: corepack fetches pnpm and pnpm fetches its own binary for the
# packageManager version, into node's home, where jobs (which have no network) find them. The store directory
# exists so the install cache volume mounted there belongs to node.
USER node
ARG PACKAGE_MANAGER=pnpm@12.18.0
RUN mkdir -p /home/node/.local/share/pnpm/store /tmp/pm && cd /tmp/pm \
 && printf '{"packageManager":"%s"}\n' "$PACKAGE_MANAGER" > package.json \
 && pnpm --version && rm -rf /tmp/pm
WORKDIR /work
