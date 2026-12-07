#!/bin/sh
# A synthetic job for the soak test (soak_test.go). Plain POSIX sh, so busybox and the host's sh both run it.
#
# MODE
#   work   THREADS threads; each does UNITS units of CPU work and prints one line per unit. Exits 0.
#   spin   THREADS threads spin and print nothing after one start line. Runs until it is stopped.
#   sleep  prints one start line, then sleeps SLEEP seconds (default 600) using no CPU and printing nothing.
#   fail   one thread does FAILUNITS units (default 2), then exits 1.
# LOOP is the size of one unit (iterations of a shell loop). PIDFILE, when set, receives the script's pid.

MODE=${MODE:-work}
THREADS=${THREADS:-4}
UNITS=${UNITS:-100}
LOOP=${LOOP:-250000}
SLEEP=${SLEEP:-600}
FAILUNITS=${FAILUNITS:-2}

[ -n "$PIDFILE" ] && echo $$ >"$PIDFILE"

# Stop every process of the group on a signal, so a stopped job leaves nothing running.
trap 'trap - TERM INT; kill 0' TERM INT

unit() {
	i=0
	while [ "$i" -lt "$LOOP" ]; do
		i=$((i + 1))
	done
}

thread() {
	t=$1
	n=$2
	u=0
	while [ "$u" -lt "$n" ]; do
		unit
		u=$((u + 1))
		echo "thread $t unit $u/$n"
	done
}

case "$MODE" in
work)
	t=0
	while [ "$t" -lt "$THREADS" ]; do
		thread "$t" "$UNITS" &
		t=$((t + 1))
	done
	wait
	echo "work done: $THREADS threads, $UNITS units each"
	;;
spin)
	echo "spin start"
	t=0
	while [ "$t" -lt "$THREADS" ]; do
		while :; do :; done &
		t=$((t + 1))
	done
	wait
	;;
sleep)
	echo "sleep start"
	sleep "$SLEEP" &
	wait $!
	;;
fail)
	thread 0 "$FAILUNITS"
	echo "fail: exiting 1"
	exit 1
	;;
*)
	echo "unknown MODE $MODE" >&2
	exit 2
	;;
esac
