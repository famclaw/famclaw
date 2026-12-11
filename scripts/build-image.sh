#!/usr/bin/env bash
# Build a flashable Raspberry Pi SD card image containing FamClaw
# Usage: sudo ./build-image.sh <binary> <arch: arm64|armhf> <output.img> <version>
set -euo pipefail

BINARY="${1:?Usage: $0 <binary> <arch> <output.img> <version>}"
ARCH="${2:?}"
OUTPUT="${3:?}"
VERSION="${4:-dev}"

FAMCLAW_DIR="/opt/famclaw"
BASE_URL="https://downloads.raspberrypi.com/raspios_lite"

# Choose correct base image
case "$ARCH" in
  arm64) BASE_IMG_SHA256="6ac3a10a1f144c7e9d1f8e568d75ca809288280a593eb6ca053e49b539f465a4"; BASE_IMG_URL="${BASE_URL}_arm64/images/raspios_lite_arm64-2024-11-19/2024-11-19-raspios-bookworm-arm64-lite.img.xz" ;;
  armhf) BASE_IMG_SHA256="1dacc70cc09162c995020ac1739ee60e6843cf2bfb393654e694e3f017d781bb"; BASE_IMG_URL="${BASE_URL}_armhf/images/raspios_lite_armhf-2024-11-19/2024-11-19-raspios-bookworm-armhf-lite.img.xz" ;;
  *) echo "Unknown arch: $ARCH"; exit 1 ;;
esac

WORK_DIR=$(mktemp -d)
LOOP=""
ROOT_MOUNTED=0
BOOT_MOUNTED=0
cleanup() {
  local status=$?
  trap - EXIT
  set +e
  if (( status != 0 )) && [[ -n "$LOOP" ]]; then
    dump_block_diagnostics
  fi
  local cleanup_ok=1
  if (( BOOT_MOUNTED )); then umount "$MOUNT_BOOT" || cleanup_ok=0; fi
  if (( ROOT_MOUNTED )); then umount "$MOUNT_ROOT" || cleanup_ok=0; fi
  if [[ -n "$LOOP" ]]; then losetup -d "$LOOP" || cleanup_ok=0; fi
  if (( cleanup_ok )); then
    rm -rf -- "$WORK_DIR" || cleanup_ok=0
  fi
  # Preserve an existing error; cleanup failure must also block publication.
  if (( status == 0 && ! cleanup_ok )); then status=1; fi
  exit "$status"
}
trap cleanup EXIT

echo "════════════════════════════════════════════"
echo "  Building FamClaw $VERSION SD image"
echo "  Arch: $ARCH → $OUTPUT"
echo "════════════════════════════════════════════"

# Download base image
echo "→ Downloading Raspberry Pi OS Lite ($ARCH)…"
BASE_IMG="$WORK_DIR/base.img.xz"
curl -fsSL "$BASE_IMG_URL" -o "$BASE_IMG"
printf '%s  %s\n' "$BASE_IMG_SHA256" "$BASE_IMG" | sha256sum --check --status
xz -d "$BASE_IMG"
BASE_IMG="${BASE_IMG%.xz}"

# Resize image (+512MB for famclaw + models space hint)
echo "→ Extending image…"
dd if=/dev/zero bs=1M count=512 >> "$BASE_IMG"
cp "$BASE_IMG" "$OUTPUT"

# Loop-partition device nodes are created and removed asynchronously by
# udev while the kernel revalidates a resized partition table. On GitHub
# runners this raced the script: /dev/loop0p2 vanished between the size
# polls and e2fsck ("No such file or directory", release run 48668933226).
# All block-device access therefore goes through settle/wait/retry helpers.
DEVICE_WAIT_TIMEOUT=30
DEVICE_RETRIES=3

settle_udev() {
  if command -v udevadm >/dev/null 2>&1; then
    udevadm settle --timeout=5 >/dev/null 2>&1 || true
  fi
}

device_present() {
  blockdev --getsize64 "$1" >/dev/null 2>&1
}

dump_block_diagnostics() {
  echo "── diagnostics: loop device state ──" >&2
  losetup -l >&2 || true
  lsblk -o NAME,SIZE,TYPE >&2 || true
  ls -l /dev/loop* >&2 2>/dev/null || true
  dmesg 2>/dev/null | tail -n 25 >&2 || true
  echo "─────────────────────────────────────" >&2
}

# Poll until the block-device node exists and is readable. The budget
# counts wall-clock seconds actually spent polling — including time
# blocked in `udevadm settle` (up to 5s per call when the udev queue is
# backed up) — so one call cannot silently stretch to minutes. On
# timeout, dump loop diagnostics and fail with an actionable message.
wait_for_device() {
  local dev="$1" desc="$2" waited=0 t0 elapsed
  settle_udev
  while ! device_present "$dev"; do
    if (( waited >= DEVICE_WAIT_TIMEOUT )); then
      dump_block_diagnostics
      echo "ERROR: $desc ($dev) did not become available within ${DEVICE_WAIT_TIMEOUT}s" >&2
      return 1
    fi
    t0=$SECONDS
    sleep 1
    settle_udev
    elapsed=$(( SECONDS - t0 ))
    if (( elapsed < 1 )); then elapsed=1; fi
    waited=$(( waited + elapsed ))
  done
}

# Bounded, fail-closed read of a block device's size. Defaulting to 0 on a
# transient blockdev failure would make the growth comparison see any
# unchanged size as growth and mask a no-op resizepart, so retry within
# DEVICE_WAIT_TIMEOUT wall-seconds and fail (return 1) if unreadable.
read_device_size() {
  local dev="$1" size waited=0 t0 elapsed
  while (( waited < DEVICE_WAIT_TIMEOUT )); do
    if size=$(blockdev --getsize64 "$dev" 2>/dev/null) && [[ "$size" =~ ^[0-9]+$ ]] && (( size > 0 )); then
      printf '%s' "$size"
      return 0
    fi
    t0=$SECONDS
    sleep 1
    settle_udev
    elapsed=$(( SECONDS - t0 ))
    if (( elapsed < 1 )); then elapsed=1; fi
    waited=$(( waited + elapsed ))
  done
  return 1
}

# Attach and expand the root partition to use the space appended above.
echo "→ Expanding root partition…"
LOOP=$(losetup -f --show -P "$OUTPUT")
settle_udev
partprobe "$LOOP"
settle_udev
BOOT_PART="${LOOP}p1"
ROOT_PART="${LOOP}p2"
wait_for_device "$ROOT_PART" "Root partition"
if ! old_partition_bytes=$(read_device_size "$ROOT_PART"); then
  dump_block_diagnostics
  echo "ERROR: could not read root partition size before resizepart" >&2
  exit 1
fi
parted -s "$LOOP" resizepart 2 100%
partprobe "$LOOP"
settle_udev
growth_waited=0
growth_t0=0
growth_elapsed=0
while :; do
  new_partition_bytes=$(blockdev --getsize64 "$ROOT_PART" 2>/dev/null || echo 0)
  if (( new_partition_bytes > old_partition_bytes )); then break; fi
  if (( growth_waited >= DEVICE_WAIT_TIMEOUT )); then
    dump_block_diagnostics
    echo "ERROR: root partition did not grow after resizepart (still $new_partition_bytes bytes, was $old_partition_bytes)" >&2
    exit 1
  fi
  growth_t0=$SECONDS
  sleep 1
  settle_udev
  growth_elapsed=$(( SECONDS - growth_t0 ))
  if (( growth_elapsed < 1 )); then growth_elapsed=1; fi
  growth_waited=$(( growth_waited + growth_elapsed ))
done

# e2fsck permits 0 (clean) or 1 (errors corrected); all other statuses fail.
# Status 8 (operational error, e.g. the device node vanished mid-run during a
# udev recreation race) is retried up to DEVICE_RETRIES regardless of whether
# the node is present again — by the time a presence check runs, udev has
# usually already re-created it, so gating retry on absence would break the
# loop and fail the build on a transient error. Other statuses fail closed.
echo "→ Checking root filesystem…"
fsck_status=8
for round in $(seq 1 "$DEVICE_RETRIES"); do
  wait_for_device "$ROOT_PART" "Root partition" || {
    echo "ERROR: $ROOT_PART unavailable for e2fsck retry (round $round/$DEVICE_RETRIES); aborting" >&2
    exit 1
  }
  if e2fsck -f -p "$ROOT_PART"; then
    fsck_status=0
    break
  else
    fsck_status=$?
  fi
  if (( fsck_status != 8 )); then break; fi
  echo "WARN: e2fsck operational error status 8 (round $round/$DEVICE_RETRIES); retrying in case of transient device vanish" >&2
done
if (( fsck_status != 0 && fsck_status != 1 )); then
  echo "ERROR: root filesystem check failed (e2fsck status $fsck_status)" >&2
  exit "$fsck_status"
fi
old_blocks=$(dumpe2fs -h "$ROOT_PART" 2>/dev/null | awk '/^Block count:/ {print $3}')
[[ "$old_blocks" =~ ^[0-9]+$ ]]
echo "→ Growing root filesystem…"
resize_status=1
for round in $(seq 1 "$DEVICE_RETRIES"); do
  wait_for_device "$ROOT_PART" "Root partition" || {
    echo "ERROR: $ROOT_PART unavailable for resize2fs retry (round $round/$DEVICE_RETRIES); aborting" >&2
    exit 1
  }
  if resize2fs "$ROOT_PART"; then
    resize_status=0
    break
  else
    resize_status=$?
  fi
  if (( round == DEVICE_RETRIES )); then break; fi
  echo "WARN: resize2fs failed status $resize_status (round $round/$DEVICE_RETRIES); retrying in case of transient device vanish" >&2
done
if (( resize_status != 0 )); then
  echo "ERROR: root filesystem resize failed (resize2fs status $resize_status)" >&2
  exit "$resize_status"
fi
new_blocks=$(dumpe2fs -h "$ROOT_PART" 2>/dev/null | awk '/^Block count:/ {print $3}')
[[ "$new_blocks" =~ ^[0-9]+$ ]]
if (( new_blocks <= old_blocks )); then
  echo "ERROR: filesystem did not grow ($old_blocks → $new_blocks blocks)" >&2
  exit 1
fi

MOUNT_ROOT="$WORK_DIR/root"
MOUNT_BOOT="$WORK_DIR/boot"
mkdir -p "$MOUNT_ROOT" "$MOUNT_BOOT"
wait_for_device "$ROOT_PART" "Root partition"
wait_for_device "$BOOT_PART" "Boot partition"
mount "$ROOT_PART" "$MOUNT_ROOT"
ROOT_MOUNTED=1
mount "$BOOT_PART" "$MOUNT_BOOT"
BOOT_MOUNTED=1

# Enable SSH by default
touch "$MOUNT_BOOT/ssh"

# Install famclaw binary
echo "→ Installing famclaw binary…"
install -m 755 "$BINARY" "$MOUNT_ROOT/usr/local/bin/famclaw"

# Create directory structure
mkdir -p "$MOUNT_ROOT$FAMCLAW_DIR"/{data,skills}

# Install default config
cat > "$MOUNT_ROOT$FAMCLAW_DIR/config.yaml" << 'YAML'
# FamClaw configuration
# Edit this file to add your family members and gateway tokens
# Full documentation: https://github.com/famclaw/famclaw/docs/

server:
  host: "0.0.0.0"
  port: 8080
  secret: "WILL_BE_GENERATED_ON_FIRST_BOOT"
  mdns_name: "famclaw"

llm:
  provider: "ollama"
  base_url: "http://localhost:11434"
  model: "WILL_BE_SET_ON_FIRST_BOOT"

users:
  - name: "parent"
    display_name: "Parent"
    role: "parent"
    color: "#6366f1"

storage:
  db_path: "/opt/famclaw/data/famclaw.db"

seccheck:
  sandbox: "auto"
YAML

# Install systemd service
cat > "$MOUNT_ROOT/etc/systemd/system/famclaw.service" << 'SERVICE'
[Unit]
Description=FamClaw Family AI Assistant
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=famclaw
Group=famclaw
WorkingDirectory=/opt/famclaw
EnvironmentFile=-/opt/famclaw/.env
ExecStart=/usr/local/bin/famclaw --config /opt/famclaw/config.yaml
Restart=on-failure
RestartSec=15
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
SERVICE

# Install firstboot service
install -m 755 "$(dirname "$0")/firstboot.sh" "$MOUNT_ROOT/usr/local/bin/famclaw-firstboot"
cat > "$MOUNT_ROOT/etc/systemd/system/famclaw-firstboot.service" << 'SERVICE'
[Unit]
Description=FamClaw First Boot Setup
After=network-online.target
Wants=network-online.target
ConditionPathExists=!/opt/famclaw/.firstboot-done

[Service]
Type=oneshot
ExecStart=/usr/local/bin/famclaw-firstboot
ExecStartPost=/bin/touch /opt/famclaw/.firstboot-done
RemainAfterExit=yes
StandardOutput=journal+console
StandardError=journal+console

[Install]
WantedBy=multi-user.target
SERVICE

# Enable services via symlink (same as systemctl enable)
WANTS="$MOUNT_ROOT/etc/systemd/system/multi-user.target.wants"
mkdir -p "$WANTS"
ln -sf /etc/systemd/system/famclaw-firstboot.service "$WANTS/famclaw-firstboot.service"
# famclaw.service started by firstboot after setup

# Create famclaw user
echo "famclaw:x:1001:1001:FamClaw,,,:/opt/famclaw:/bin/false" >> "$MOUNT_ROOT/etc/passwd"
echo "famclaw:x:1001:" >> "$MOUNT_ROOT/etc/group"
chown -R 1001:1001 "$MOUNT_ROOT$FAMCLAW_DIR"

# Write version file
echo "$VERSION" > "$MOUNT_ROOT$FAMCLAW_DIR/VERSION"

echo "→ Image built: $OUTPUT"
echo "   Size: $(du -sh "$OUTPUT" | cut -f1)"
echo "   Flash with: Raspberry Pi Imager → Use custom image"
