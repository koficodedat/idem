#!/bin/bash
# Measure each repo's T1 gates in containers. Usage: measure.sh <repo> <round>
# Measurement only: jobs use a Docker --internal network here; idem itself uses a network holder (design §4.4).
set -u
repo=$1; round=$2
img=idem-measure:local
src=~/_/$repo
vol=m-$repo-work-$round
store=m-$repo-store
envs=(-e TZ=America/Chicago -e LANG=en_US.UTF-8 -e npm_config_side_effects_cache=false -e npm_config_store_dir=/store -e HTTP_PROXY= -e HTTPS_PROXY= -e http_proxy= -e https_proxy=)
t() { local s=$(date +%s.%N); "$@" >"$LOGDIR/$repo-$round-$name.log" 2>&1; local rc=$?; local e=$(date +%s.%N); printf '%s %s %s %.1f rc=%d\n' "$repo" "$round" "$name" "$(echo "$e - $s" | bc)" $rc; }
LOGDIR=$(dirname "$0")/logs; mkdir -p "$LOGDIR"
docker network inspect idem-internal >/dev/null 2>&1 || docker network create --internal idem-internal >/dev/null
docker volume rm -f $vol >/dev/null 2>&1
docker volume create $vol >/dev/null
run() { docker run --rm --shm-size 1g -v $vol:/work -w /work "${envs[@]}" "$@"; }
name=export t sh -c "git -C $src archive origin/main | docker run --rm -i -v $vol:/work $img tar -x -C /work"
name=install t run --network bridge -v $store:/store $img pnpm install --frozen-lockfile
name=check t run --network idem-internal $img pnpm run check
name=typecheck t run --network idem-internal $img pnpm run typecheck
name=unit t run --network idem-internal $img pnpm test
case $repo in addo) name=sim t run --network idem-internal $img pnpm run test:sim ;; esac
name=build t run --network idem-internal $img pnpm build
case $repo in
  addo) name=e2e t run --network idem-internal -e E2E_SKIP_BUILD=1 $img pnpm exec playwright test --trace off ;;
  *) name=e2e t run --network idem-internal $img pnpm exec playwright test ;;
esac
name=audit t run --network bridge $img pnpm audit --audit-level high
docker volume rm -f $vol >/dev/null 2>&1
