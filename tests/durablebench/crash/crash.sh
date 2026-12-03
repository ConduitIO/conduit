#!/bin/sh
# Power-loss reproduction for issue #3470, run inside a disposable PRIVILEGED
# Linux container (Docker Desktop VM), never on a host:
#
#   docker run --rm --privileged -v <dir with the crash binary and this script>:/b:ro alpine:latest sh /b/crash.sh
#
# A loop device holds an ext4 filesystem with the store on it. At the "power
# cut" the device-mapper table is switched to the error target, so writeback
# that had not happened (data only in the page cache) can no longer reach the
# medium; the writer is killed with SIGKILL, the filesystem is force-unmounted,
# the table is switched back to the real device, and the store is reopened from
# what the medium holds. Whatever a commit made durable (fsync) is there; the
# rest is gone, as after a power loss. (dm-flakey is not built into the Docker
# Desktop kernel; the error target is.)
set -eu
apk add -q lvm2 device-mapper e2fsprogs util-linux >/dev/null 2>&1
BIN=/b/crash
run_case() {
	store=$1 mode=$2
	rm -f /var/tmp/disk.img /var/tmp/ack.log
	truncate -s 256M /var/tmp/disk.img
	LOOP=$(losetup -f --show /var/tmp/disk.img)
	SECT=$(blockdev --getsz "$LOOP")
	dmsetup create pl --table "0 $SECT linear $LOOP 0"
	dmsetup mknodes
	mkfs.ext4 -q /dev/mapper/pl
	mkdir -p /mnt/pl
	mount /dev/mapper/pl /mnt/pl
	mkdir -p /mnt/pl/db
	$BIN -cmd write -store "$store" -mode "$mode" -dir /mnt/pl/db -ack /var/tmp/ack.log >/var/tmp/w.out 2>&1 &
	WPID=$!
	sleep 3
	# power cut: writes can no longer reach the medium
	dmsetup suspend --noflush pl
	dmsetup load pl --table "0 $SECT error"
	dmsetup resume pl
	kill -9 $WPID 2>/dev/null || true
	wait $WPID 2>/dev/null || true
	umount -f -l /mnt/pl 2>/dev/null || true
	sleep 1
	# power back: the medium is whatever was written before the cut
	dmsetup suspend --noflush pl
	dmsetup load pl --table "0 $SECT linear $LOOP 0"
	dmsetup resume pl
	mount /dev/mapper/pl /mnt/pl
	printf '%-8s %-11s ' "$store" "$mode"
	$BIN -cmd verify -store "$store" -dir /mnt/pl/db -ack /var/tmp/ack.log
	umount /mnt/pl
	dmsetup remove -f pl
	losetup -d "$LOOP"
}
for i in 1 2 3; do
	echo "== run $i"
	run_case badger default
	run_case badger syncwrites
	run_case badger sync
	run_case sqlite normal
	run_case sqlite full
done
