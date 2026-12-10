#!/usr/bin/env bash
# End-to-end test of the hub: a real `idem hub run` process, real git pushes through the committed hooks, real
# containers, and a fake GitHub (scripts/fakegh). It needs Docker, busybox, git and gh on the PATH, and no token or
# account. About three minutes. Run it by hand before a release (docs/releasing.md).
#
#   scripts/hub-e2e.sh                 every scenario
#   scripts/hub-e2e.sh feature cancel  only these (names below)
#
# Everything lives in a scratch directory under /tmp: the hub's state, the config, the scheduler's files, the repos and
# the fake GitHub. Your own hub, its state and your repos are never touched, and no service manager is used. The hub
# runs as a background process of this script. Containers are found by the pid label of the hubs this script started,
# so other idem containers are left alone.
#
# Scenarios: hello feature supersede held heldfail failing cancel stopped kill9 term late two. The final checks always run.
# `held` and `heldfail` push to the repo's default branch, a push the hook waits for. Set IDEM_BIN to test a binary you
# built, and IDEM_E2E_KEEP=1 to keep the scratch directory.
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INDEX=sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec # busybox 1.37, as the Go tests use

say() { printf '%s\n' "$*"; }
die() { say "hub-e2e: $*"; exit 2; }

command -v docker >/dev/null || { say "hub-e2e: skipped, no docker"; exit 0; }
docker info >/dev/null 2>&1 || { say "hub-e2e: skipped, docker does not answer"; exit 0; }
PLATFORM=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}') || die "docker version failed"
docker image inspect "busybox@$INDEX" >/dev/null 2>&1 || docker pull -q "busybox@$INDEX" >/dev/null || die "cannot get busybox"

W=$(mktemp -d /tmp/ihe.XXXXXX) || die "no scratch directory" # short: a unix socket path holds about 100 bytes
mkdir -p "$W/bin" "$W/o" "$W/w"
: > "$W/pids"
: > "$W/gh.log"
FAILS=0
GHPID=

export IDEM_STATE_DIR=$W/hub IDEM_CONFIG_DIR=$W/cfg XDG_STATE_HOME=$W/xdg XDG_CONFIG_HOME=$W/xdgc
export GH_TOKEN=fake-token-for-the-fake-github
export GIT_CONFIG_GLOBAL=$W/gitconfig GIT_CONFIG_NOSYSTEM=1
export PATH=$W/bin:$PATH
unset IDEM_SYNC GITHUB_TOKEN
printf '[user]\n\temail = e2e@example.com\n\tname = e2e\n[commit]\n\tgpgsign = false\n' > "$W/gitconfig"

cleanup() {
	local p
	for p in $(cat "$W/pids" 2>/dev/null); do kill -9 "$p" 2>/dev/null; done
	[ -n "$GHPID" ] && kill "$GHPID" 2>/dev/null
	for p in $(cat "$W/pids" 2>/dev/null); do
		docker ps -aq --filter "label=idem.pid=$p" | xargs -r docker rm -f >/dev/null 2>&1
		docker network ls -q --filter "label=idem.pid=$p" | xargs -r docker network rm >/dev/null 2>&1
	done
	if [ "${IDEM_E2E_KEEP:-}" = 1 ]; then say "kept $W"; else rm -rf "$W"; fi
}
trap cleanup EXIT

# --- checks -------------------------------------------------------------------------------------------------------

check() { # check <what> <command...>: passes when the command succeeds
	local what=$1
	shift
	if "$@" >/dev/null 2>&1; then say "  ok    $what"; else say "  FAIL  $what"; FAILS=$((FAILS + 1)); fi
}
eq() { [ "$1" = "$2" ]; }                       # eq <got> <want>
between() { [ "$1" -ge "$2" ] && [ "$1" -le "$3" ]; } # between <got> <low> <high>
has() { printf '%s' "$1" | grep -q -- "$2"; } # has <text> <pattern>
lacks() { ! has "$1" "$2"; }

wait_until() { # wait_until <seconds> <command...>
	local n=$(($1 * 4))
	shift
	while [ "$n" -gt 0 ]; do
		"$@" >/dev/null 2>&1 && return 0
		sleep 0.25
		n=$((n - 1))
	done
	return 1
}

# gh_posts <repo> <sha> <state>: how many statuses the fake GitHub took (answer 201).
gh_posts() {
	grep -F "\"repo\":\"alpha/$1\",\"sha\":\"$2\",\"state\":\"$3\"" "$W/gh.log" | grep -c '"answer":201'
	true
}
gh_line() { grep -F "\"sha\":\"$1\",\"state\":\"$2\"" "$W/gh.log" | grep '"answer":201' | head -1; }

hubpid() { cat "$IDEM_STATE_DIR/hub.pid" 2>/dev/null; }
# Containers (and the network container) of the runs of one hub process. Empty when none are left.
pid_containers() { docker ps -aq --filter "label=idem.pid=$1" | wc -l | tr -d ' '; }
no_containers() { eq "$(pid_containers "$1")" 0; }
some_containers() { ! no_containers "$1"; }
no_leases() { test -z "$(find "$XDG_STATE_HOME/idem" \( -path '*/leases/*' -o -path '*/tickets/*' -o -path '*/locks/*' \) 2>/dev/null | head -1)"; }
no_open_runs() { ! grep -lE '"state": "(queued|preparing|running)"' "$IDEM_STATE_DIR"/runs/*.json 2>/dev/null | grep -q .; }

# --- the world ------------------------------------------------------------------------------------------------------

if [ -n "${IDEM_BIN:-}" ]; then
	cp "$IDEM_BIN" "$W/bin/idem" || die "cannot copy IDEM_BIN"
else
	(cd "$ROOT" && go build -o "$W/bin/idem" ./cmd/idem) || die "go build failed"
fi
(cd "$ROOT" && go build -o "$W/fakegh" ./scripts/fakegh) || die "go build of fakegh failed"

config() { # config <lint step> <unit step> <build step>: the repo's .idem.yml, in the current directory
	cat > .idem.yml <<EOF
version: 1
image:
  ref: busybox
  index: $INDEX
  platforms:
    $PLATFORM: $INDEX
limits: {run: 3m, job: 1m}
jobs:
  lint: {weight: {mem: 64m}, steps: [{run: '$1'}]}
  unit: {weight: {mem: 64m}, steps: [{run: '$2'}]}
  build: {heavy: true, weight: {mem: 128m}, steps: [{run: '$3'}]}
EOF
}
GOOD_LINT='sleep 3; echo lint ok'
GOOD_UNIT='sleep 3; echo unit ok'
GOOD_BUILD='sleep 4; echo build ok'
BAD_UNIT='sleep 2; echo unit FAILS; exit 1'
SLOW_LINT='sleep 60; echo lint ok'

mkrepo() { # mkrepo <name>: a work repo and a bare origin whose URL looks like GitHub's, registered with the hub
	local n=$1
	git init -q --bare -b main "$W/o/$n.git"
	git init -q -b main "$W/w/$n"
	(
		cd "$W/w/$n" || exit 1
		git remote add origin "https://github.com/alpha/$n.git"
		git config "url.$W/o/$n.git.insteadOf" "https://github.com/alpha/$n.git"
		config "$GOOD_LINT" "$GOOD_UNIT" "$GOOD_BUILD"
		idem hooks install >/dev/null
		git add -A
		git commit -q -m "first"
		git -C "$W/o/$n.git" fetch -q "$W/w/$n" main:refs/heads/main # seeds origin without a push
		git fetch -q origin
		idem hub add >/dev/null
	) || die "could not make repo $n"
}

# commit <repo> <branch> [from] [lint] [unit]: a new commit on <branch>, started from <from> (default origin/main),
# with the given job steps when they are not the good ones. Sets SHA and S7.
commit() {
	local r=$1 b=$2 from=${3:-origin/main} lint=${4:-$GOOD_LINT} unit=${5:-$GOOD_UNIT}
	(
		cd "$W/w/$r" || exit 1
		git checkout -q -B "$b" "$from"
		config "$lint" "$unit" "$GOOD_BUILD"
		echo "$b $RANDOM$RANDOM" > "f-$b"
		git add -A
		git commit -q -m "$b"
	) || die "commit failed"
	SHA=$(git -C "$W/w/$r" rev-parse HEAD)
	S7=${SHA:0:7}
}

# push <repo> <branch>: git push, with the hook's output in PUSH_OUT, its exit code in PUSH_RC and seconds in PUSH_SECS.
push() {
	local t0
	t0=$(date +%s)
	PUSH_OUT=$(cd "$W/w/$1" && git push origin "$2" 2>&1)
	PUSH_RC=$?
	PUSH_SECS=$(($(date +%s) - t0))
}

# wait_run <repo>: idem wait on S7; the output is in WAIT_OUT and the exit code in WAIT_RC.
wait_run() {
	WAIT_OUT=$(cd "$W/w/$1" && idem wait "$S7" 2>&1)
	WAIT_RC=$?
}
running() { (cd "$W/w/$1" && idem queue 2>&1 | grep -q "$S7.*running"); } # running <repo>: S7 is working
queued() { (cd "$W/w/$1" && idem queue 2>&1 | grep -q "$S7"); }            # queued <repo>: S7 is in the queue

hub_up() { # hub_up <previous pid>: a new hub answers
	local p
	p=$(hubpid)
	[ -n "$p" ] && [ "$p" != "$1" ] && kill -0 "$p" 2>/dev/null && idem hub status
}
start_hub() {
	local prev
	prev=$(hubpid)
	(nohup "$W/bin/idem" hub run >> "$W/hub.out" 2>&1 &)
	wait_until 20 hub_up "$prev" || die "the hub did not start: $(tail -3 "$W/hub.out")"
	HP=$(hubpid)
	echo "$HP" >> "$W/pids"
}
stop_hub() { # SIGTERM, then wait for the process to end
	local p
	p=$(hubpid)
	kill -TERM "$p" 2>/dev/null
	wait_until 30 sh -c "! kill -0 $p 2>/dev/null"
}

# --- scenarios ------------------------------------------------------------------------------------------------------

s_hello() {
	say "hello: the hub answers and its self-checks pass"
	local hello
	hello=$(curl -s --unix-socket "$IDEM_STATE_DIR/hub.sock" http://hub/v1/hello)
	check "idem hub status exits 0" idem hub status
	check "hello names the protocol" has "$hello" '"proto":1'
	check "no self-check failed" lacks "$hello" '"ok":false'
	check "hello reports this hub's pid" has "$hello" "\"pid\":$HP"
}

s_feature() {
	say "feature: a branch push returns at once, the run goes on, the statuses are right"
	commit alpha1 feature
	push alpha1 feature
	local sha=$SHA tree
	tree=$(git -C "$W/w/alpha1" rev-parse "$sha^{tree}")
	check "the push succeeded" eq "$PUSH_RC" 0
	check "the hook returned in under 4 s (took ${PUSH_SECS}s)" test "$PUSH_SECS" -lt 4
	check "the hook says how to follow the run" has "$PUSH_OUT" 'idem wait'
	check "the branch landed on the remote" test -n "$(git -C "$W/o/alpha1.git" rev-parse -q --verify refs/heads/feature)"
	check "idem queue shows the run" queued alpha1
	check "the commit is pinned while the run waits or works" has "$(git -C "$W/w/alpha1" for-each-ref refs/idem/hub)" "$sha"
	wait_run alpha1
	check "idem wait ends 0" eq "$WAIT_RC" 0
	check "GitHub got progress pendings (1 to 5), not a flood" between "$(gh_posts alpha1 "$sha" pending)" 1 5
	check "GitHub got one success" eq "$(gh_posts alpha1 "$sha" success)" 1
	check "the pending names the tree" has "$(gh_line "$sha" pending)" "idem/1 tree=$tree"
	check "the success names the tree and the platform" has "$(gh_line "$sha" success)" "idem/1 tree=$tree img=$PLATFORM"
	check "the run file says pass" sh -c "grep -l $sha $IDEM_STATE_DIR/runs/*.json | xargs grep -q '\"outcome\": \"pass\"'"
	check "the pin is released after the run" wait_until 10 sh -c "test -z \"\$(git -C $W/w/alpha1 for-each-ref refs/idem/hub)\""
	check "the pass record is on disk" test -f "$W/w/alpha1/.git/idem/pass/$sha.json"
}

s_supersede() {
	say "supersede: a newer push of a branch replaces the run that works for it"
	commit alpha1 sup
	local first=$SHA f7=$S7
	push alpha1 sup
	sleep 10
	commit alpha1 sup "$first"
	local second=$SHA
	push alpha1 sup
	wait_run alpha1
	check "the newer run passed" eq "$WAIT_RC" 0
	S7=$f7
	wait_run alpha1
	check "idem wait on the older run says superseded" has "$WAIT_OUT" superseded
	check "the older commit got an error status naming the newer" has "$(gh_line "$first" error)" "superseded by ${second:0:7}"
	check "the older commit got no success" eq "$(gh_posts alpha1 "$first" success)" 0
	check "the newer commit got one success" eq "$(gh_posts alpha1 "$second" success)" 1
}

s_held() {
	say "held: a push to the default branch waits for the verdict, and the status is posted once"
	commit alpha1 main
	local sha=$SHA
	push alpha1 main
	check "the push waited and succeeded (exit $PUSH_RC, ${PUSH_SECS}s)" eq "$PUSH_RC" 0
	check "it took as long as the run" test "$PUSH_SECS" -ge 5
	check "main moved on the remote" eq "$(git -C "$W/o/alpha1.git" rev-parse refs/heads/main)" "$sha"
	sleep 3
	check "GitHub got exactly one success" eq "$(gh_posts alpha1 "$sha" success)" 1
}

s_heldfail() {
	say "heldfail: a failing push to the default branch is refused and the remote does not move"
	local before
	before=$(git -C "$W/o/alpha1.git" rev-parse refs/heads/main)
	commit alpha1 main origin/main "$GOOD_LINT" "$BAD_UNIT"
	push alpha1 main
	check "the push was refused" test "$PUSH_RC" -ne 0
	check "the remote's default branch did not move" eq "$(git -C "$W/o/alpha1.git" rev-parse refs/heads/main)" "$before"
	sleep 3
	# The refused commit never reaches the remote, so GitHub answers 422 (no such commit): the hub tried and keeps the post.
	check "the hub tried to post a failure" test "$(grep -cF "\"repo\":\"alpha/alpha1\",\"sha\":\"$SHA\",\"state\":\"failure\"" "$W/gh.log")" -ge 1
	(cd "$W/w/alpha1" && git checkout -q -B main origin/main)
}

s_failing() {
	say "failing: a failing job posts a failure and idem wait ends 1"
	commit alpha1 broken origin/main "$GOOD_LINT" "$BAD_UNIT"
	local sha=$SHA
	push alpha1 broken
	wait_run alpha1
	check "idem wait ends 1" eq "$WAIT_RC" 1
	check "GitHub got a failure naming the job" has "$(gh_line "$sha" failure)" 'failed: unit'
	check "GitHub got no success" eq "$(gh_posts alpha1 "$sha" success)" 0
}

s_cancel() {
	say "cancel: idem hub cancel stops a working run and removes its containers"
	commit alpha1 cancelme origin/main "$SLOW_LINT"
	push alpha1 cancelme
	check "the run starts working" wait_until 30 running alpha1
	check "its containers exist" some_containers "$HP"
	check "idem hub cancel exits 0" sh -c "cd $W/w/alpha1 && idem hub cancel $S7"
	wait_run alpha1
	check "idem wait ends 4" eq "$WAIT_RC" 4
	check "the containers are gone" wait_until 15 no_containers "$HP"
	check "GitHub got an error status that says cancelled" has "$(gh_line "$SHA" error)" cancelled
	check "GitHub got no success" eq "$(gh_posts alpha1 "$SHA" success)" 0
}

s_stopped() {
	say "stopped: with the hub down a push is refused, and IDEM_SYNC=1 gates it in the hook"
	check "the hub stops on SIGTERM" stop_hub
	check "no hub socket is left" test ! -S "$IDEM_STATE_DIR/hub.sock"
	commit alpha1 down
	push alpha1 down
	check "the push was refused" test "$PUSH_RC" -ne 0
	check "the message says the hub is not running" has "$PUSH_OUT" 'not running'
	check "nothing reached the remote" test -z "$(git -C "$W/o/alpha1.git" rev-parse -q --verify refs/heads/down)"
	local out rc
	out=$(cd "$W/w/alpha1" && IDEM_SYNC=1 git push origin down 2>&1)
	rc=$?
	check "IDEM_SYNC=1 git push works (exit $rc)" eq "$rc" 0
	check "it gated the commit in the hook" has "$out" 'idem: passed'
	check "the commit landed" eq "$(git -C "$W/o/alpha1.git" rev-parse refs/heads/down)" "$SHA"
	check "GitHub got the success" eq "$(gh_posts alpha1 "$SHA" success)" 1
	start_hub
}

s_kill9() {
	say "kill9: a hub killed mid-run restarts, requeues the run, reaps its containers, posts once"
	commit alpha1 killed
	push alpha1 killed
	local sha=$SHA old=$HP
	check "the run starts working" wait_until 30 running alpha1
	check "its containers exist" wait_until 20 some_containers "$old"
	kill -9 "$old"
	sleep 1
	check "the killed hub left containers behind (what a restart must reap)" some_containers "$old"
	start_hub
	wait_run alpha1
	check "idem wait ends 0 after the restart" eq "$WAIT_RC" 0
	check "the old hub's containers are gone" wait_until 15 no_containers "$old"
	sleep 2
	check "GitHub got progress pendings (1 to 5), not a flood" between "$(gh_posts alpha1 "$sha" pending)" 1 5
	check "GitHub got one success" eq "$(gh_posts alpha1 "$sha" success)" 1
}

s_term() {
	say "term: a hub told to stop while a run works leaves no containers, and the run is requeued"
	commit alpha1 stopme origin/main "$SLOW_LINT"
	local old=$HP
	push alpha1 stopme
	check "the run starts working" wait_until 30 running alpha1
	check "its containers exist" some_containers "$old"
	check "the hub stops within 30 s" stop_hub
	check "no container of that hub is left" wait_until 3 no_containers "$old"
	start_hub
	check "the run is requeued by the next hub" wait_until 20 queued alpha1
	(cd "$W/w/alpha1" && idem hub cancel "$S7" >/dev/null 2>&1)
	wait_run alpha1
	check "it can be cancelled (idem wait ends 4)" eq "$WAIT_RC" 4
	check "no container of the new hub is left" wait_until 15 no_containers "$HP"
}

s_late() {
	say "late: a push that lands after its run ended gets one success, not two"
	local hook=$W/o/alpha1.git/hooks/pre-receive
	printf '#!/bin/sh\necho "refused by the e2e test" >&2\nexit 1\n' > "$hook"
	chmod +x "$hook"
	commit alpha1 late
	local sha=$SHA
	push alpha1 late
	check "the remote refused the push" test "$PUSH_RC" -ne 0
	wait_run alpha1
	check "the run still ends 0" eq "$WAIT_RC" 0
	check "GitHub has no success for a commit it does not hold" eq "$(gh_posts alpha1 "$sha" success)" 0
	rm -f "$hook"
	push alpha1 late
	check "the second push landed" eq "$PUSH_RC" 0
	sleep 5
	check "GitHub got exactly one success" eq "$(gh_posts alpha1 "$sha" success)" 1
}

s_two() {
	say "two: two repos pushing at once both get their result"
	commit alpha1 both
	local a=$SHA a7=$S7
	commit alpha2 both
	local b=$SHA b7=$S7
	(cd "$W/w/alpha1" && git push -q origin both >/dev/null 2>&1) &
	local p1=$!
	(cd "$W/w/alpha2" && git push -q origin both >/dev/null 2>&1) &
	local p2=$!
	wait "$p1" "$p2"
	S7=$a7
	wait_run alpha1
	check "the first repo's run ends 0" eq "$WAIT_RC" 0
	S7=$b7
	wait_run alpha2
	check "the second repo's run ends 0" eq "$WAIT_RC" 0
	sleep 2
	check "the first repo got one success" eq "$(gh_posts alpha1 "$a" success)" 1
	check "the second repo got one success" eq "$(gh_posts alpha2 "$b" success)" 1
}

# --- run ------------------------------------------------------------------------------------------------------------

ALL="hello feature supersede held heldfail failing cancel stopped kill9 term late two"
PICK=${*:-$ALL}
for s in $PICK; do
	case " $ALL " in *" $s "*) ;; *) die "unknown scenario $s (have: $ALL)" ;; esac
done

"$W/fakegh" -addr 127.0.0.1:0 -addr-file "$W/gh.url" -log "$W/gh.log" \
	"alpha/alpha1=$W/o/alpha1.git" "alpha/alpha2=$W/o/alpha2.git" &
GHPID=$!
wait_until 10 test -s "$W/gh.url" || die "the fake GitHub did not start"
IDEM_GITHUB_API=$(cat "$W/gh.url")
export IDEM_GITHUB_API

mkrepo alpha1
mkrepo alpha2
start_hub
say "hub pid $HP, scratch $W, fake GitHub $IDEM_GITHUB_API"

for s in $PICK; do "s_$s"; done

say "end: nothing is left behind"
stop_hub
check "the hub process ended" test -z "$(pgrep -f "$W/bin/idem hub run")"
check "no hub socket or pid file is left" test ! -e "$IDEM_STATE_DIR/hub.sock" -a ! -e "$IDEM_STATE_DIR/hub.pid"
for p in $(sort -u "$W/pids"); do
	check "no container is left of the hub with pid $p" no_containers "$p"
done
check "no scheduler lease, ticket or lock is left" no_leases
check "no run is left queued or working" no_open_runs

if [ "$FAILS" -gt 0 ]; then
	say "hub-e2e: $FAILS check(s) failed (hub log: $W/hub.out; IDEM_E2E_KEEP=1 keeps it)"
	exit 1
fi
say "hub-e2e: all checks passed"
