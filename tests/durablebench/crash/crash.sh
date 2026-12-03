#!/bin/sh
# Power-loss reproduction for issue #3470, run inside a disposable PRIVILEGED
# Linux container (Docker Desktop VM), never on a host:
#
#   docker run --rm --privileged -v <dir with the crash binary and this script>:/b:ro alpine:latest sh /b/crash.sh
#
# A loop device holds an ext4 filesystem with the store on it. At the "power
# cut" the device-mapper table is switched to the error target, so writeback
# that had not happened (data only in the page cache) can no longer reach the
# medium; the writer is killed with SIGKILL. Then the old mount, device-mapper
# device and loop device are all torn down and the kernel caches are dropped,
# and the store is reopened through a NEW loop device and dm device from what
# the medium holds. Whatever a commit made durable (fsync) is there; the rest is
# gone, as after a power loss. (dm-flakey is not built into the Docker Desktop
# kernel; the error target is.)
#
# The run FAILS (exit 1) unless each of these holds before the remount:
#   - a canary written after the cut (content into a pre-created empty file) on a second, quiet filesystem that goes
#     through the same cut and teardown, never synced, is absent after the
#     remount (an unsynced write did not survive through any cache);
#   - umount succeeded (no -f, no -l, no "|| true"), and the mountpoint is not in
#     /proc/mounts;
#   - the old dm device and the old loop device are gone;
#   - drop_caches was written.
#
# usage: crash.sh [runs]   (default 3)   |   crash.sh --self-test
#
# CI mode (CRASH_CI=1, used by .github/workflows/power-cut.yml, run as root on a
# GitHub-hosted Ubuntu runner, which is ephemeral, instead of in a container):
# runs only
#   - the conduit-commons stores with their default options ("commons" mode,
#     what Conduit opens), which must lose NO acked position: the run fails on
#     a LOST verdict;
#   - two controls (badger default, sqlite normal: the non-durable settings
#     Conduit shipped before #3470), which must LOSE acked positions in at least
#     one cut over the run (a single cut can land right after a sync and lose
#     nothing): if a control never loses, the cut is not reaching the medium and
#     an all-OK result means nothing, so the run fails.
# BIN overrides the path of the crash binary.
#
# RUNS must be a positive integer, and the run fails unless it executed exactly
# RUNS x (cases per run) cases, so it can never be green having tested nothing.
# `crash.sh --self-test` checks both without root or devices.
set -eu
fail() { echo "FAIL: $*" >&2; exit 1; }

# valid_runs succeeds only for a positive decimal integer (no sign, no leading
# zero, no spaces, no empty string).
valid_runs() {
	case "$1" in
	'' | *[!0-9]* | 0*) return 1 ;;
	esac
	return 0
}

# check_count ran runs per_run fails unless exactly runs x per_run cases ran
# (and that product is positive).
check_count() {
	want=$(($2 * $3))
	[ "$want" -gt 0 ] || { echo "FAIL: expected case count $want is not positive" >&2; return 1; }
	[ "$1" -eq "$want" ] || { echo "FAIL: $1 cases ran, expected $2 runs x $3 = $want" >&2; return 1; }
	return 0
}

self_test() {
	for bad in abc 0 00 -1 1.5 '' ' 3' '3 ' 1e3 +2; do
		if valid_runs "$bad"; then echo "self-test FAIL: RUNS='$bad' accepted" >&2; exit 1; fi
	done
	for good in 1 3 10 25; do
		valid_runs "$good" || { echo "self-test FAIL: RUNS='$good' rejected" >&2; exit 1; }
	done
	check_count 0 3 6 2>/dev/null && { echo "self-test FAIL: zero cases accepted" >&2; exit 1; }
	check_count 17 3 6 2>/dev/null && { echo "self-test FAIL: short count accepted" >&2; exit 1; }
	check_count 19 3 6 2>/dev/null && { echo "self-test FAIL: long count accepted" >&2; exit 1; }
	check_count 0 0 6 2>/dev/null && { echo "self-test FAIL: zero expected accepted" >&2; exit 1; }
	check_count 18 3 6 || { echo "self-test FAIL: exact count rejected" >&2; exit 1; }
	# The command line itself: a bad RUNS must exit non-zero before anything
	# else runs (the validation is the first thing after this function).
	for bad in abc 0 -1 ''; do
		if sh "$0" "$bad" >/dev/null 2>&1; then echo "self-test FAIL: crash.sh '$bad' exited 0" >&2; exit 1; fi
	done
	echo "self-test ok"
	exit 0
}

[ "${1:-}" = "--self-test" ] && self_test

RUNS=${1-3}
valid_runs "$RUNS" || fail "RUNS must be a positive integer, got '$RUNS' (usage: crash.sh [runs])"

if command -v apk >/dev/null 2>&1; then
	apk add -q lvm2 device-mapper e2fsprogs util-linux >/dev/null 2>&1
fi
BIN=${BIN:-/b/crash}
RAN=0
CTRL_LOST_BADGER=0
CTRL_LOST_SQLITE=0

# dm and loop devices belong to the VM kernel, not the container, so a run that
# failed midway leaves them behind. Remove only ours (named pl, pl2, cn, cn2, backed by
# disk.img and canary.img).
cleanup() {
	umount /mnt/pl 2>/dev/null || true
	umount /mnt/cn 2>/dev/null || true
	dmsetup remove -f pl 2>/dev/null || true
	dmsetup remove -f pl2 2>/dev/null || true
	dmsetup remove -f cn 2>/dev/null || true
	dmsetup remove -f cn2 2>/dev/null || true
	for d in $(losetup -a | grep 'disk.img\|canary.img' | cut -d: -f1); do losetup -d "$d" || true; done
}
cleanup
trap cleanup EXIT

# run_case store mode big seconds [expect]   expect: ok (fail on LOST), control
# (a non-durable setting; losses are counted, see the end of the script), none
# (default, report only)
run_case() {
	store=$1 mode=$2 big=$3 secs=$4 expect=${5:-none}
	rm -f /var/tmp/disk.img /var/tmp/ack.log /var/tmp/ack.log.ckpt
	truncate -s 512M /var/tmp/disk.img
	LOOP=$(losetup -f --show /var/tmp/disk.img)
	SECT=$(blockdev --getsz "$LOOP")
	dmsetup create pl --table "0 $SECT linear $LOOP 0"
	dmsetup mknodes
	mkfs.ext4 -q /dev/mapper/pl
	mkdir -p /mnt/pl
	mount -o errors=continue /dev/mapper/pl /mnt/pl
	mkdir -p /mnt/pl/db
	# A second, quiet filesystem for the cache-drop canary (see below). The
	# writer's filesystem cannot host it: its in-flight I/O hits the error
	# target and ext4 goes read-only.
	rm -f /var/tmp/canary.img
	truncate -s 32M /var/tmp/canary.img
	CLOOP=$(losetup -f --show /var/tmp/canary.img)
	CSECT=$(blockdev --getsz "$CLOOP")
	dmsetup create cn --table "0 $CSECT linear $CLOOP 0"
	dmsetup mknodes
	mkfs.ext4 -q /dev/mapper/cn
	mkdir -p /mnt/cn
	mount /dev/mapper/cn /mnt/cn
	: >/mnt/cn/canary
	sync
	bigflag=
	[ "$big" = big ] && bigflag=-big
	$BIN -cmd write -store "$store" -mode "$mode" $bigflag -dir /mnt/pl/db -ack /var/tmp/ack.log >/var/tmp/w.out 2>&1 &
	WPID=$!
	sleep "$secs"
	kill -0 $WPID 2>/dev/null || fail "writer exited early: $(cat /var/tmp/w.out)"

	# Freeze the writer so the filesystem is quiet (a live writer would hit the
	# error target and push ext4 read-only), cut the power, then write a canary
	# that is never synced. It can only be on the medium after the remount if a
	# cache survived the teardown.
	kill -STOP $WPID
	# Power cut on both devices: writes can no longer reach the medium.
	dmsetup suspend --noflush pl
	dmsetup load pl --table "0 $SECT error"
	dmsetup resume pl
	dmsetup suspend --noflush cn
	dmsetup load cn --table "0 $CSECT error"
	dmsetup resume cn
	echo canary >/mnt/cn/canary || fail "could not write the canary"
	kill -9 $WPID
	wait $WPID 2>/dev/null || true

	# Tear everything down. Plain umount: if the kernel cannot drop the mount
	# the run fails instead of carrying on with a possibly live cache.
	umount /mnt/pl || fail "umount failed (mount still alive)"
	umount /mnt/cn || fail "umount of canary fs failed"
	grep -q ' /mnt/pl \| /mnt/cn ' /proc/mounts && fail "old mount still present"
	dmsetup remove pl || fail "old dm device not removed"
	dmsetup remove cn || fail "old canary dm device not removed"
	dmsetup info pl >/dev/null 2>&1 && fail "old dm device still present"
	losetup -d "$LOOP" || fail "old loop device not detached"
	losetup -d "$CLOOP" || fail "old canary loop device not detached"
	losetup -a | grep -q "^$LOOP:\|^$CLOOP:" && fail "old loop device still present"
	echo 3 >/proc/sys/vm/drop_caches || fail "drop_caches not written"

	# Power back: a new loop and dm device over the same medium.
	LOOP2=$(losetup -f --show /var/tmp/disk.img)
	dmsetup create pl2 --table "0 $SECT linear $LOOP2 0"
	dmsetup mknodes
	mount /dev/mapper/pl2 /mnt/pl
	CLOOP2=$(losetup -f --show /var/tmp/canary.img)
	dmsetup create cn2 --table "0 $CSECT linear $CLOOP2 0"
	dmsetup mknodes
	mount /dev/mapper/cn2 /mnt/cn
	[ -s /mnt/cn/canary ] && fail "unsynced canary survived the power cut: the cache drop is not real"
	umount /mnt/cn
	dmsetup remove cn2
	losetup -d "$CLOOP2"
	printf '%-8s %-11s %-6s ' "$store" "$mode" "$big"
	vout=$($BIN -cmd verify -store "$store" -mode "$mode" -dir /mnt/pl/db -ack /var/tmp/ack.log) || fail "verify failed: $vout"
	echo "$vout"
	case "$expect:$vout" in
	ok:OK*) ;;
	ok:*) fail "$store $mode $big: acked position lost after the power cut: $vout" ;;
	# A control is one the non-durable setting CAN lose on; whether a given cut
	# loses depends on where the store's last sync fell (observed: sqlite normal
	# lost in 5 of 6 cuts on a hosted runner, one cut landed right after a WAL
	# sync). So a single control case may pass, but a control that never loses
	# over the whole run fails it (checked at the end).
	control:LOST*) if [ "$store" = badger ]; then CTRL_LOST_BADGER=$((CTRL_LOST_BADGER + 1)); else CTRL_LOST_SQLITE=$((CTRL_LOST_SQLITE + 1)); fi ;;
	control:*) ;;
	esac
	umount /mnt/pl
	dmsetup remove pl2
	losetup -d "$LOOP2"
	RAN=$((RAN + 1))
}

echo "kernel $(uname -r); canary, umount, dm/loop removal and drop_caches are asserted for every case"
i=1
while [ "$i" -le "$RUNS" ]; do
	echo "== run $i"
	if [ "${CRASH_CI:-}" = 1 ]; then
		run_case badger commons short 3 ok
		run_case badger commons big 10 ok
		run_case sqlite commons short 3 ok
		run_case sqlite commons big 10 ok
		run_case badger default short 3 control
		run_case sqlite normal short 3 control
		run_case sqlite normal short 3 control
		i=$((i + 1))
		continue
	fi
	for b in short big; do
		secs=3
		[ "$b" = big ] && secs=10
		run_case badger default $b $secs
		run_case badger syncwrites $b $secs
		run_case badger sync $b $secs
		run_case sqlite normal $b $secs
		run_case sqlite full $b $secs
	done
	i=$((i + 1))
done
# Cases per run: 7 in CI mode, otherwise 5 settings x (short, big).
PER_RUN=10
[ "${CRASH_CI:-}" = 1 ] && PER_RUN=7
check_count "$RAN" "$RUNS" "$PER_RUN" || exit 1
if [ "${CRASH_CI:-}" = 1 ]; then
	echo "controls that lost acked positions: badger default $CTRL_LOST_BADGER, sqlite normal $CTRL_LOST_SQLITE"
	[ "$CTRL_LOST_BADGER" -gt 0 ] || fail "the badger control (non-durable) never lost an acked position in $RUNS runs; the harness is not modelling a power loss"
	[ "$CTRL_LOST_SQLITE" -gt 0 ] || fail "the sqlite control (non-durable) never lost an acked position in $RUNS runs; the harness is not modelling a power loss"
fi
echo "all $RAN cases ran ($RUNS runs x $PER_RUN) with the cache-drop assertions holding"
