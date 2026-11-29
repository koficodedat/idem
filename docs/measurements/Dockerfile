FROM node:24.19.0-bookworm
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright PNPM_HOME=/pnpm
ENV PATH=/pnpm:$PATH
RUN corepack enable && corepack prepare pnpm@12.18.0 --activate
RUN npx -y playwright@1.65.1 install --with-deps chromium webkit && npx -y playwright@1.65.0 install chromium webkit
RUN mkdir /tmp/pm && cd /tmp/pm && echo '{"packageManager":"pnpm@12.18.0"}' > package.json && pnpm --version && rm -rf /tmp/pm
