#!/usr/bin/env bash
# Builds a small, sparse lab guest image from a verified Ubuntu 24.04 (noble)
# cloud image in raw form, for the Cloud Hypervisor boot, crash and leak runs
# (test fixture only, development builds only):
#
#   lab-image.sh SRC_RAW OUT_RAW
#
# SRC_RAW must be verified: its sha256 is given in SRC_SHA256 or in
# SRC_RAW.sha256 (the first word of the file), and the script refuses to run
# when the image does not match. Nothing is downloaded.
#
# The image is edited offline through a loop device (no virt-customize, no
# qemu-nbd, no chroot, nothing run from the image):
#   - cloud-init: datasource_list [NoCloud, None] (no datasource probing),
#     growpart and resize_rootfs off, ed25519 host keys only; in the no-NIC
#     variant also network: {config: disabled};
#   - systemd: systemd-networkd-wait-online masked in the no-NIC variant, and
#     bounded (--any --timeout=WAIT_ONLINE_TIMEOUT) in the net variant;
#     snapd and its seeding, apt and other timers, multipathd and the Pro
#     client masked (none of them is needed by a lab guest, and snapd's
#     seeding delays cloud-config);
#   - an early readiness marker: vrtg-lab-ready.service, after basic.target,
#     writes one line to the serial console:
#       VRTG-LAB-READY variant=<v> uptime=<guest seconds> boot_id=<id>
#   - PRUNE=yes (default for the min variant): removes what a virtio guest
#     never reads (documentation, manual pages, firmware blobs, kernel driver
#     trees for hardware a VM does not have, snap seeds, apt caches, logs);
#   - fstrim through the loop device (freed blocks become holes), the root
#     filesystem shrunk to its minimum plus SLACK_MIB, its partition shrunk
#     (the root partition must be the last on the disk, as in the noble
#     cloud image), the file truncated and the backup GPT moved to its end.
#
# The result is written to OUT_RAW with OUT_RAW.sha256 next to it. Publish it
# with ./crash-matrix.sh image OUT_RAW NAME (the loopback image server must
# run: workload.sh starts it).
#
# Environment:
#   VARIANT     min (default: no NIC, no network waits) or net (networking
#               kept for the NIC test, network waits bounded)
#   PRUNE       yes|no (default yes for min, no for net)
#   SLACK_MIB   free space left in the root filesystem (default 384)
#   SALT        any string; written into the image (/etc/vrtg-lab-image), so
#               a rebuild with another SALT has another digest: a cold-cache
#               create sample without evicting the agent's cache
#   WAIT_ONLINE_TIMEOUT  net variant only (default 20 seconds)
#   ROOT_LABEL  the root filesystem's label (default cloudimg-rootfs)
#   WORK        scratch directory (default /var/tmp/vrtg-lab-image)
#
# Requirements in the test VM: util-linux (losetup, sfdisk, fstrim, lsblk),
# e2fsprogs 1.47 or newer (the noble image uses ext4 features older
# e2fsprogs refuse), python3. The test VM itself is Ubuntu 24.04 in the
# documented runs.
#
# Run as root INSIDE A DISPOSABLE TEST VM only: it attaches loop devices and
# mounts and resizes a filesystem.
set -euo pipefail

SRC=${1:?verified raw noble cloud image}
OUT=${2:?output raw image}
VARIANT=${VARIANT:-min}
case "$VARIANT" in
min) PRUNE=${PRUNE:-yes} ;;
net) PRUNE=${PRUNE:-no} ;;
*) echo "VARIANT must be min or net" >&2; exit 2 ;;
esac
SLACK_MIB=${SLACK_MIB:-384}
SALT=${SALT:-}
WAIT_ONLINE_TIMEOUT=${WAIT_ONLINE_TIMEOUT:-20}
ROOT_LABEL=${ROOT_LABEL:-cloudimg-rootfs}
WORK=${WORK:-/var/tmp/vrtg-lab-image}
HERE=$(cd "$(dirname "$0")" && pwd)
MNT=$WORK/mnt
TMP_OUT=$WORK/$(basename "$OUT").part
LOOP=

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
die() { echo "lab-image: $*" >&2; exit 1; }
alloc_mib() { echo $(($(stat -c %b "$1") * $(stat -c %B "$1") / 1048576)); }
virt_mib() { echo $(($(stat -c %s "$1") / 1048576)); }

cleanup() {
  mountpoint -q "$MNT" 2>/dev/null && umount "$MNT"
  [ -n "$LOOP" ] && losetup -d "$LOOP" 2>/dev/null
  LOOP=
}
trap cleanup EXIT

[ "$(id -u)" = 0 ] || die "run as root inside the disposable test VM"
for t in losetup sfdisk fstrim lsblk e2fsck resize2fs dumpe2fs python3 sha256sum; do
  command -v "$t" >/dev/null || die "$t is missing"
done

# 1. The source must be the verified image.
want=${SRC_SHA256:-}
[ -n "$want" ] || { [ -f "$SRC.sha256" ] && want=$(awk '{print $1; exit}' "$SRC.sha256"); }
[ -n "$want" ] || die "no checksum for $SRC: set SRC_SHA256 or write $SRC.sha256"
log "verifying $SRC"
echo "$want  $SRC" | sha256sum -c --quiet - || die "$SRC does not match its sha256"

install -d -m 0700 "$WORK" "$MNT"
rm -f "$TMP_OUT"
cp --sparse=always "$SRC" "$TMP_OUT"
log "source: virtual $(virt_mib "$TMP_OUT") MiB, allocated $(alloc_mib "$TMP_OUT") MiB"

# 2. The root partition, found on this loop device only (the test VM's own
#    root may carry the same label).
attach() {
  LOOP=$(losetup -f --show -P "$TMP_OUT")
  udevadm settle 2>/dev/null || true
  ROOT=$(lsblk -nrpo NAME,LABEL,FSTYPE "$LOOP" | awk -v l="$ROOT_LABEL" '$2 == l && $3 == "ext4" {print $1; exit}')
  [ -n "$ROOT" ] || die "no ext4 partition labelled $ROOT_LABEL on $LOOP"
}
detach() { losetup -d "$LOOP"; LOOP=; }
attach
ROOT_PARTN=$(cat "/sys/class/block/$(basename "$ROOT")/partition")
log "root filesystem: $ROOT (partition $ROOT_PARTN)"

# 3. The offline edits.
mount -t ext4 -o nosuid,nodev "$ROOT" "$MNT"
R=$MNT
[ -d "$R/etc/systemd/system" ] && [ -d "$R/etc/cloud/cloud.cfg.d" ] || die "$ROOT does not look like the noble root filesystem"
log "used before: $(df -m --output=used "$R" | tail -1) MiB"

mask() { local u; for u in "$@"; do ln -sfn /dev/null "$R/etc/systemd/system/$u"; done; }
mask snapd.service snapd.socket snapd.seeded.service snapd.apparmor.service snapd.autoimport.service \
  snapd.core-fixup.service snapd.recovery-chooser-trigger.service snapd.system-shutdown.service \
  apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service \
  motd-news.timer motd-news.service man-db.timer fwupd-refresh.timer e2scrub_all.timer e2scrub_reap.service \
  unattended-upgrades.service ua-timer.timer ua-reboot-cmds.service ubuntu-advantage.service \
  multipathd.service multipathd.socket ModemManager.service

cfg=$R/etc/cloud/cloud.cfg.d/99-vrtg-lab.cfg
{
  echo "# VirtRigaud lab image ($VARIANT): written by test/agent-lab/ch-boot/lab-image.sh"
  echo "datasource_list: [NoCloud, None]"
  echo "growpart: {mode: \"off\"}"
  echo "resize_rootfs: false"
  echo "ssh_genkeytypes: [ed25519]"
  [ "$VARIANT" = min ] && echo "network: {config: disabled}"
} > "$cfg"
chmod 0644 "$cfg"

if [ "$VARIANT" = min ]; then
  mask systemd-networkd-wait-online.service "systemd-networkd-wait-online@.service"
else
  d=$R/etc/systemd/system/systemd-networkd-wait-online.service.d
  install -d -m 0755 "$d"
  printf '[Service]\nExecStart=\nExecStart=/usr/lib/systemd/systemd-networkd-wait-online --any --timeout=%s\n' \
    "$WAIT_ONLINE_TIMEOUT" > "$d/10-vrtg-lab.conf"
  chmod 0644 "$d/10-vrtg-lab.conf"
fi

install -m 0755 /dev/stdin "$R/usr/local/sbin/vrtg-lab-ready" <<EOF
#!/bin/sh
# One readiness line on the serial console (VirtRigaud lab image).
read -r up _ < /proc/uptime
echo "VRTG-LAB-READY variant=$VARIANT uptime=\$up boot_id=\$(cat /proc/sys/kernel/random/boot_id)" > /dev/ttyS0
EOF
cat > "$R/etc/systemd/system/vrtg-lab-ready.service" <<'EOF'
[Unit]
Description=VirtRigaud lab readiness marker on the serial console
DefaultDependencies=no
After=basic.target
[Service]
Type=oneshot
ExecStart=/usr/local/sbin/vrtg-lab-ready
[Install]
WantedBy=multi-user.target
EOF
chmod 0644 "$R/etc/systemd/system/vrtg-lab-ready.service"
install -d -m 0755 "$R/etc/systemd/system/multi-user.target.wants"
ln -sfn ../vrtg-lab-ready.service "$R/etc/systemd/system/multi-user.target.wants/vrtg-lab-ready.service"

printf 'variant=%s\nsource_sha256=%s\nsalt=%s\n' "$VARIANT" "$want" "$SALT" > "$R/etc/vrtg-lab-image"
chmod 0644 "$R/etc/vrtg-lab-image"

if [ "$PRUNE" = yes ]; then
  log "largest trees before pruning:"
  du -xsm "$R"/usr/lib/firmware "$R"/usr/lib/modules "$R"/usr/share/doc "$R"/usr/share/man \
    "$R"/var/lib/snapd "$R"/var/lib/apt/lists "$R"/var/cache/apt 2>/dev/null | sort -rn || true
  # Removed trees, never system configuration: a virtio guest under Cloud
  # Hypervisor loads no firmware blob and none of these drivers.
  rm -rf "$R"/usr/lib/firmware/* "$R"/usr/share/doc/* "$R"/usr/share/man/* "$R"/usr/share/info/* \
    "$R"/var/lib/snapd/seed/* "$R"/var/lib/snapd/snaps/* "$R"/var/lib/apt/lists/* "$R"/var/cache/apt/*.bin \
    "$R"/var/cache/apt/archives/*.deb "$R"/var/log/*.log "$R"/var/log/installer
  for k in "$R"/usr/lib/modules/*/kernel/drivers; do
    [ -d "$k" ] || continue
    rm -rf "$k"/gpu "$k"/media "$k"/net/wireless "$k"/infiniband "$k"/staging "$k"/bluetooth \
      "$k"/isdn "$k"/sound "$k"/iio "$k"/hid "$k"/usb/serial "$k"/net/can "$k"/thunderbolt
  done
  rm -rf "$R"/usr/lib/modules/*/kernel/sound
fi
sync
log "used after: $(df -m --output=used "$R" | tail -1) MiB"
fstrim -v "$R"
umount "$MNT"

# 4. Shrink the root filesystem to its minimum plus SLACK_MIB.
e2fsck -fy "$ROOT" >/dev/null || [ $? -le 1 ] || die "e2fsck failed on $ROOT"
bs=$(dumpe2fs -h "$ROOT" 2>/dev/null | awk -F: '/^Block size/ {gsub(/ /,"",$2); print $2}')
cur=$(dumpe2fs -h "$ROOT" 2>/dev/null | awk -F: '/^Block count/ {gsub(/ /,"",$2); print $2}')
min=$(resize2fs -P "$ROOT" 2>/dev/null | awk -F: '/minimum size/ {gsub(/ /,"",$2); print $2}')
[ -n "$bs" ] && [ -n "$cur" ] && [ -n "$min" ] || die "cannot read the root filesystem's geometry"
target=$((min + SLACK_MIB * 1048576 / bs))
# Whole MiB, so the partition end stays aligned.
per_mib=$((1048576 / bs))
target=$(((target + per_mib - 1) / per_mib * per_mib))
if [ "$target" -lt "$cur" ]; then
  log "shrinking the root filesystem: $cur -> $target blocks of $bs bytes"
  resize2fs "$ROOT" "$target" >/dev/null
  e2fsck -fy "$ROOT" >/dev/null || [ $? -le 1 ] || die "e2fsck failed after the shrink"
  mount -t ext4 -o nosuid,nodev "$ROOT" "$MNT"
  fstrim -v "$MNT"
  umount "$MNT"
else
  # resize2fs's minimum is an estimate that can lie far above the used
  # blocks (the noble image: 1487 MiB used, a minimum of 2539 MiB in a
  # 2559 MiB filesystem). Nothing is shrunk then, and neither are the
  # partition and the file: the image keeps its virtual size.
  target=
  log "not shrinking: resize2fs's minimum ($min blocks) plus SLACK_MIB is not below the filesystem's $cur blocks; the disk keeps its size"
fi
detach

# 5. Shrink the root partition to the filesystem and the file to the last
#    partition (plus the backup GPT), keeping every identifier of the table.
if [ -z "$target" ]; then
  :
elif new_sectors=$(python3 -I "$HERE/lab-image-table.py" "$TMP_OUT" "$ROOT_PARTN" "$((target * bs / 512))" "$WORK/table.new"); then
  new_bytes=$((new_sectors * 512))
  if [ "$new_bytes" -lt "$(stat -c %s "$TMP_OUT")" ]; then
    truncate -s "$new_bytes" "$TMP_OUT"
    sfdisk --no-reread --no-tell-kernel -q "$TMP_OUT" < "$WORK/table.new"
  fi
else
  log "keeping the disk's size (the filesystem is shrunk, its partition is not)"
fi
sfdisk --verify "$TMP_OUT" >/dev/null || die "the shrunk partition table does not verify"

# 6. Check the result once more: the root filesystem is clean.
attach
e2fsck -fn "$ROOT" >/dev/null || die "the shrunk root filesystem does not check clean"
detach

mv -f "$TMP_OUT" "$OUT"
sum=$(sha256sum "$OUT" | cut -d' ' -f1)
printf '%s  %s\nsize %s\n' "$sum" "$(basename "$OUT")" "$(stat -c %s "$OUT")" > "$OUT.sha256"
log "lab image $OUT ($VARIANT): virtual $(virt_mib "$OUT") MiB, allocated $(alloc_mib "$OUT") MiB, sha256 $sum"
log "publish it: ./crash-matrix.sh image $OUT <VMImage name>"
