set -euo pipefail
for platform in linux/amd64 linux/arm64; do
  uid=$(docker run --rm --network none --platform "$platform" "$IMAGE:$TAG" id -u)
  echo "$platform: the job user is uid $uid"
  if [ "$uid" = 0 ]; then echo "::error::the image runs jobs as root on $platform"; exit 1; fi
done
