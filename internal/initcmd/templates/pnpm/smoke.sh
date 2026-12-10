set -euo pipefail
for platform in linux/amd64 linux/arm64; do
  out=$(docker run --rm --network none --platform "$platform" -v "$PWD:/src:ro" "$IMAGE:$TAG" \
    sh -c 'mkdir -p /tmp/w && cp /src/package.json /src/pnpm-lock.yaml /tmp/w/ && cd /tmp/w && pnpm --version' 2>&1)
  echo "$platform: $out"
  case "$out" in *WARN*|*ERR*|*rror*) echo "::error::pnpm isn't usable offline as the job user on $platform"; exit 1 ;; esac
done
