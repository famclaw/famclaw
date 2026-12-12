#!/usr/bin/env bash
# scripts/test-update-sh.sh
#
# Regression tests for the two defects in scripts/update.sh found during the
# v0.16.1 FamClaw update on a headless Mac over SSH:
#
#   Defect 1 (checksum gate): macOS's /sbin/sha256sum is the BSD variant,
#   which does not support `-c` stdin verification (prints usage, exits 1).
#   Preferring it unconditionally reported provably-good artifacts as
#   "Checksum mismatch". The fix detects coreutils (GNU/uutils) via
#   `--version` and otherwise falls back to `shasum -a 256 -c`.
#
#   Defect 2 (launchd domain): the updater hardcoded the gui/$(id -u) domain.
#   Headless Macs run famclaw as a system LaunchDaemon; over plain SSH the
#   gui domain is inaccessible, so `launchctl bootstrap` failed with error
#   125 and the script aborted after the binary swap. The fix detects the
#   domain from the plist location, sudo's only the system domain, and on
#   start failure prints an actionable hint instead of aborting silently.
#
# How: each case sources update.sh with FAMCLAW_UPDATE_SOURCE_ONLY=1 (the
# guard fires only when that var is set AND the file is genuinely sourced —
# BASH_SOURCE[0] != $0 — so neither the documented `curl … | bash` path nor a
# leaked env var can ever skip the update) inside a subshell with stubbed PATH
# tools (uname, launchctl, sudo, id, stat, sha256sum/shasum) and fake HOME /
# FAMCLAW_LAUNCHD_ROOT trees — no network, no root, and no real service is
# ever touched. Stubs call python3/tr by absolute path so isolated-PATH cases
# (S4, S5, E1-E3) work even when host tools of the same name exist.
#
# Cases beyond the two original defects pin the review findings: E1-E3
# (checksum gate fails closed on empty/malformed input; -c probe finds tools
# without --version), D8 (sudo validated once up front, no false rollback),
# D9-D10 (Label parsed from the plist, garbage never becomes the label),
# D11-D13 (a root-run updater targets the console user's gui domain, never
# gui/0; a non-root caller targets their OWN uid, never the console user's;
# the domain whose job is actually loaded wins over a stale plist
# location), D14 (the loaded-pass sudo probe never prompts mid-discovery —
# a non-interactive sudo -n check gates it, and degradation warns loudly),
# G3 (a leaked FAMCLAW_LAUNCHD_ROOT cannot redirect direct
# execution).
#
# Requires: bash, python3. Run: ./scripts/test-update-sh.sh
#
# Shellcheck notes: every case runs inside its own subshell and exports
# stub env vars (PATH, STUB_LOG, FAKE_*) there — the SC2030/SC2031 "local
# modification" warnings are the intended isolation mechanism. update.sh is
# sourced via a variable (SC1090) because its path is resolved at runtime.
# shellcheck disable=SC1090,SC2030,SC2031
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
UPDATE_SH="${SCRIPT_DIR}/update.sh"

if [ ! -f "$UPDATE_SH" ]; then
  echo "FAIL: update.sh not found at $UPDATE_SH" >&2
  exit 1
fi

REAL_PY="$(command -v python3 || true)"
REAL_TR="$(command -v tr || true)"
# G1/G2 run update.sh the way real invocations do (`bash` reading a script on
# stdin, as `curl … | bash` does; and direct file execution). Both cases
# restrict PATH to the stub dir, so resolve bash's own path first or the
# interpreter itself would be unreachable.
REAL_BASH="$(command -v bash || true)"
if [ -z "$REAL_PY" ]; then
  echo "FAIL: python3 is required (stub checksum verifiers delegate to it)" >&2
  exit 1
fi
if [ -z "$REAL_TR" ]; then
  echo "FAIL: tr is required for the uname stub environment" >&2
  exit 1
fi

# --- test helpers -----------------------------------------------------------
pass=0
fail=0
ok()    { printf '  \033[32m✓\033[0m %s\n' "$1"; pass=$((pass + 1)); }
bad()   { printf '  \033[31m✗\033[0m %s\n' "$1" >&2; fail=$((fail + 1)); }
assert_eq()          { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', want '$3')"; fi; }
assert_zero()        { if [ "$2" -eq 0 ]; then ok "$1"; else bad "$1 (expected 0, got $2)"; fi; }
assert_contains()    { if grep -q "$2" "$3" 2>/dev/null; then ok "$1"; else bad "$1 (pattern '$2' not found in '$3')"; fi; }
assert_not_contains(){ if grep -q "$2" "$3" 2>/dev/null; then bad "$1 (unexpected pattern '$2' found in '$3')"; else ok "$1"; fi; }
assert_msg_contains(){ if printf '%s' "$3" | grep -q "$2" 2>/dev/null; then ok "$1"; else bad "$1 (pattern '$2' not found in message '$3')"; fi; }

CLEANUP=()
cleanup() {
  for p in "${CLEANUP[@]:-}"; do rm -rf "$p"; done
}
trap cleanup EXIT

STUB_ROOT="$(mktemp -d)"
CLEANUP+=("$STUB_ROOT")
mkdir -p "$STUB_ROOT/gnu" "$STUB_ROOT/bsd" "$STUB_ROOT/busybox" "$STUB_ROOT/base" \
         "$STUB_ROOT/empty-home" "$STUB_ROOT/empty-root"

# --- checksum-verifier stubs ------------------------------------------------
# The python verifier mirrors the real tools: reads "<hash>  <filename>"
# lines from stdin, exits 0 on match / 1 on mismatch. Heredocs below are
# unquoted so $REAL_PY / $PY_VERIFIER expand at generation time; \$ escapes
# keep the generated stubs' own variables literal.
read -r -d '' PY_VERIFIER <<'PYEOF' || true
import hashlib
import sys

ok = True
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    parts = line.split()
    if len(parts) < 2:
        ok = False
        continue
    try:
        with open(parts[-1], "rb") as fh:
            got = hashlib.sha256(fh.read()).hexdigest()
    except OSError:
        ok = False
        continue
    if got != parts[0]:
        ok = False
sys.exit(0 if ok else 1)
PYEOF

# The verifier lives in its own file so stubs can call it with the checksum
# lines still on stdin (`python3 - <<EOF` would consume stdin as the script).
VERIFY_PY="$STUB_ROOT/verify.py"
printf '%s\n' "$PY_VERIFIER" > "$VERIFY_PY"

# GNU coreutils sha256sum: --version mentions coreutils; -c verifies.
cat > "$STUB_ROOT/gnu/sha256sum" <<STUB
#!/bin/sh
echo "sha256sum \$*" >> "\${STUB_LOG:-/dev/null}"
case "\$*" in
  *--version*) echo "sha256sum (GNU coreutils) 9.4" ;;
  *-c*) "$REAL_PY" "$VERIFY_PY" ;;
  *) echo "usage: sha256sum [-hbsv] [FILE]..." >&2; exit 1 ;;
esac
STUB
chmod +x "$STUB_ROOT/gnu/sha256sum"

# shasum: supports `-a 256 -c` (the macOS fallback). Present in BOTH the gnu
# and bsd stub dirs so S1 can prove sha256sum is preferred and S2/S3 that the
# fallback engages.
cat > "$STUB_ROOT/gnu/shasum" <<STUB
#!/bin/sh
echo "shasum \$*" >> "\${STUB_LOG:-/dev/null}"
case "\$*" in
  *-c*) "$REAL_PY" "$VERIFY_PY" ;;
  *) echo "usage: shasum [-a algorithm] [file ...]" >&2; exit 1 ;;
esac
STUB
chmod +x "$STUB_ROOT/gnu/shasum"
cp "$STUB_ROOT/gnu/shasum" "$STUB_ROOT/bsd/shasum"

# BSD sha256sum (the macOS defect): no --version support, -c prints usage
# and exits 1 — exactly what /sbin/sha256sum does on macOS.
cat > "$STUB_ROOT/bsd/sha256sum" <<'STUB'
#!/bin/sh
echo "sha256sum $*" >> "${STUB_LOG:-/dev/null}"
echo "usage: sha256sum [-hbsv] [FILE]..." >&2
exit 1
STUB
chmod +x "$STUB_ROOT/bsd/sha256sum"

# BusyBox-style sha256sum: --version does NOT say coreutils, but -c works.
cat > "$STUB_ROOT/busybox/sha256sum" <<STUB
#!/bin/sh
echo "sha256sum \$*" >> "\${STUB_LOG:-/dev/null}"
case "\$*" in
  *--version*) echo "sha256sum from BusyBox v1.36.1" ;;
  *-c*) "$REAL_PY" "$VERIFY_PY" ;;
  *) echo "usage: sha256sum [-hbsv] [FILE]..." >&2; exit 1 ;;
esac
STUB
chmod +x "$STUB_ROOT/busybox/sha256sum"

# Isolated dir for S4: busybox sha256sum + only the tools update.sh needs at
# source time. No $PATH suffix, so a host sha256sum/shasum can never leak in.
mkdir -p "$STUB_ROOT/busybox-iso"
cp "$STUB_ROOT/busybox/sha256sum" "$STUB_ROOT/busybox-iso/"

# --- platform stubs ----------------------------------------------------------
cat > "$STUB_ROOT/base/uname" <<'STUB'
#!/bin/sh
case "$1" in
  -s) echo "${FAKE_UNAME_S:-Linux}" ;;
  -m) echo "${FAKE_UNAME_M:-x86_64}" ;;
  *) exit 64 ;;
esac
STUB
chmod +x "$STUB_ROOT/base/uname"

cat > "$STUB_ROOT/base/tr" <<STUB
#!/bin/sh
exec "$REAL_TR" "\$@"
STUB
chmod +x "$STUB_ROOT/base/tr"
cp "$STUB_ROOT/base/tr" "$STUB_ROOT/busybox-iso/tr"
cp "$STUB_ROOT/base/uname" "$STUB_ROOT/busybox-iso/uname"

cat > "$STUB_ROOT/base/launchctl" <<'STUB'
#!/bin/sh
echo "launchctl $*" >> "${STUB_LOG:-/dev/null}"
# FAKE_LC_LOADED simulates which domain actually has the job loaded
# (e.g. "gui" or "system"); `print` in a non-loaded domain fails like real
# launchctl ("Could not find service", 113). Unset = every print succeeds
# (legacy behavior), so the loaded-job preference falls through to the
# first existing plist, exactly like the old location heuristic.
if [ "$1" = "print" ] && [ -n "${FAKE_LC_LOADED:-}" ]; then
  case ",${FAKE_LC_LOADED}," in
    *",${2%%/*},"*) exit 0 ;;
    *) exit 113 ;;
  esac
fi
exit "${FAKE_LC_RC:-0}"
STUB
chmod +x "$STUB_ROOT/base/launchctl"

# id/stat stubs (D11): simulate the updater running as root on a Mac with a
# console login user (`sudo ./update.sh`). The console-owner query
# `stat -f '%Su' /dev/console` is BSD-stat syntax (GNU stat errors on it —
# verified); the stub intercepts exactly that query, everything else passes
# through to the real tool resolved at generation time.
REAL_ID="$(command -v id || echo /usr/bin/id)"
REAL_STAT="$(command -v stat || echo /usr/bin/stat)"
mkdir -p "$STUB_ROOT/root-sim"
cat > "$STUB_ROOT/root-sim/id" <<STUB
#!/bin/sh
if [ "\$1" = "-u" ]; then
  if [ -n "\${2:-}" ]; then
    if [ -n "\${FAKE_CONSOLE_USER:-}" ] && [ "\$2" = "\$FAKE_CONSOLE_USER" ]; then
      echo "\${FAKE_CONSOLE_UID:-501}"
      exit 0
    fi
    echo "id: \$2: no such user" >&2
    exit 1
  fi
  if [ -n "\${FAKE_ID_UID:-}" ]; then
    echo "\$FAKE_ID_UID"
    exit 0
  fi
fi
exec "$REAL_ID" "\$@"
STUB
chmod +x "$STUB_ROOT/root-sim/id"
cat > "$STUB_ROOT/root-sim/stat" <<STUB
#!/bin/sh
if [ "\$1" = "-f" ] && [ "\$2" = "%Su" ] && [ "\$3" = "/dev/console" ]; then
  if [ -n "\${FAKE_CONSOLE_USER:-}" ]; then
    echo "\$FAKE_CONSOLE_USER"
    exit 0
  fi
  exit 1
fi
exec "$REAL_STAT" "\$@"
STUB
chmod +x "$STUB_ROOT/root-sim/stat"

cat > "$STUB_ROOT/base/sudo" <<'STUB'
#!/bin/sh
echo "sudo $*" >> "${STUB_LOG:-/dev/null}"
if [ "$1" = "-n" ]; then exit "${FAKE_SUDO_N_RC:-0}"; fi
if [ "$1" = "-v" ]; then exit "${FAKE_SUDO_V_RC:-0}"; fi
exec "$@"
STUB
chmod +x "$STUB_ROOT/base/sudo"

# sha256sum variant that supports `-c` but NOT `--version` (exits 1 on
# --version). The old --version-sniffing logic wrongly skipped such tools;
# E3 proves the direct `-c` probe still uses them.
mkdir -p "$STUB_ROOT/noversion"
cat > "$STUB_ROOT/noversion/sha256sum" <<STUB
#!/bin/sh
echo "sha256sum \$*" >> "\${STUB_LOG:-/dev/null}"
case "\$*" in
  *--version*) exit 1 ;;
  *-c*) "$REAL_PY" "$VERIFY_PY" ;;
  *) echo "usage: sha256sum [-hbsv] [FILE]..." >&2; exit 1 ;;
esac
STUB
chmod +x "$STUB_ROOT/noversion/sha256sum"

# A payload file whose real SHA256 the tests compute with python3.
ARTIFACT="$STUB_ROOT/artifact.bin"
printf 'famclaw-test-artifact-payload\n' > "$ARTIFACT"
GOOD_HASH="$("$REAL_PY" -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$ARTIFACT")"
BAD_HASH="0000000000000000000000000000000000000000000000000000000000000000"

# --- S1: GNU coreutils sha256sum is preferred; shasum must not be called -----
echo ""
echo "S1: GNU coreutils sha256sum preferred (shasum never called)"
LOG="$STUB_ROOT/s1.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/gnu:$STUB_ROOT/base:$PATH"
  export STUB_LOG="$LOG"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  printf '%s  %s\n' "$GOOD_HASH" "$ARTIFACT" | sha_verify
) || rc=$?
assert_zero "S1: good checksum verifies via coreutils sha256sum" "$rc"
assert_contains "S1: sha256sum -c was used" "^sha256sum -c" "$LOG"
assert_not_contains "S1: shasum was not called" "^shasum " "$LOG"

# --- S2: BSD sha256sum (no -c) falls back to shasum — defect 1 ---------------
echo ""
echo "S2: BSD sha256sum falls back to shasum -a 256 -c (defect 1)"
LOG="$STUB_ROOT/s2.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/bsd:$STUB_ROOT/base:$PATH"
  export STUB_LOG="$LOG"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  printf '%s  %s\n' "$GOOD_HASH" "$ARTIFACT" | sha_verify
) || rc=$?
assert_zero "S2: good checksum verifies via shasum fallback" "$rc"
assert_contains "S2: shasum -a 256 -c was used" "^shasum -a 256 -c" "$LOG"

# --- S3: the shasum fallback still detects a bad checksum --------------------
echo ""
echo "S3: shasum fallback detects a tampered checksum"
LOG="$STUB_ROOT/s3.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/bsd:$STUB_ROOT/base:$PATH"
  export STUB_LOG="$LOG"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  printf '%s  %s\n' "$BAD_HASH" "$ARTIFACT" | sha_verify
) || rc=$?
assert_eq "S3: bad checksum fails verification" "1" "$rc"

# --- S4: BusyBox sha256sum (supports -c, not coreutils) is used directly -----
echo ""
echo "S4: BusyBox-style sha256sum used when no shasum exists"
LOG="$STUB_ROOT/s4.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/busybox-iso"
  export STUB_LOG="$LOG"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  printf '%s  %s\n' "$GOOD_HASH" "$ARTIFACT" | sha_verify
) || rc=$?
assert_zero "S4: good checksum verifies via sha256sum -c" "$rc"
assert_contains "S4: sha256sum -c was used" "^sha256sum -c" "$LOG"

# --- S5: no checksum tool at all → clear error, non-zero ---------------------
echo ""
echo "S5: no checksum tool available"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/base"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    printf '%s  %s\n' "$GOOD_HASH" "$ARTIFACT" | sha_verify
  } 2>&1
)" || rc=$?
assert_eq "S5: sha_verify fails without any tool" "1" "$rc"
assert_msg_contains "S5: error explains no checksum tool" "no checksum tool available" "$err"

# --- E1: empty checksum stream fails closed (no vacuous pass) ----------------
# Both `sha256sum -c` and `shasum -a 256 -c` exit 0 on EMPTY stdin, so an
# empty/truncated stream would pass the gate for a completely unverified
# artifact. sha_verify must reject it before ever invoking a tool.
echo ""
echo "E1: empty checksum stream fails closed"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/gnu:$STUB_ROOT/base"
    export STUB_LOG="$STUB_ROOT/e1.log"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    printf '' | sha_verify
  } 2>&1
)" || rc=$?
assert_eq "E1: empty stdin returns 1" "1" "$rc"
assert_msg_contains "E1: error explains the empty stream" "no checksum entries" "$err"

# --- E2: malformed checksum entry fails closed -------------------------------
echo ""
echo "E2: malformed checksum entry fails closed"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/gnu:$STUB_ROOT/base"
    export STUB_LOG="$STUB_ROOT/e2.log"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    printf 'deadbeef  %s\n' "$ARTIFACT" | sha_verify
  } 2>&1
)" || rc=$?
assert_eq "E2: malformed entry returns 1" "1" "$rc"
assert_msg_contains "E2: error explains no valid entries" "no checksum entries" "$err"

# --- E3: -c-capable tool WITHOUT --version support is still used -------------
# The old --version-sniffing logic skipped sha256sum variants that lack
# --version (e.g. minimal/embedded builds) even when they support -c. The
# direct probe (`printf '' | sha256sum -c`) must find them.
echo ""
echo "E3: sha256sum without --version support is used via direct -c probe"
LOG="$STUB_ROOT/e3.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/noversion:$STUB_ROOT/base"
  export STUB_LOG="$LOG"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  printf '%s  %s\n' "$GOOD_HASH" "$ARTIFACT" | sha_verify
) || rc=$?
assert_zero "E3: good checksum verifies via the -c-capable tool" "$rc"
assert_contains "E3: sha256sum -c was used" "^sha256sum -c" "$LOG"

# --- D1: system LaunchDaemon detected → bootstrap system via sudo ------------
echo ""
echo "D1: system LaunchDaemon → sudo launchctl bootstrap system (defect 2)"
FAKE_ROOT="$STUB_ROOT/d1-root"
mkdir -p "$FAKE_ROOT/Library/LaunchDaemons"
cat > "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
  <dict>
    <key>Label</key><string>com.famclaw.famclaw</string>
    <key>ProgramArguments</key><array><string>/usr/local/bin/famclaw</string></array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
  </dict>
</plist>
PLIST
LOG="$STUB_ROOT/d1.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D1: service_start succeeds for the system domain" "$rc"
assert_contains "D1: bootstrap targeted the system domain" "launchctl bootstrap system $FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$LOG"
if [ "$(id -u)" -ne 0 ]; then
  assert_contains "D1: system domain invoked via sudo" "^sudo launchctl bootstrap system" "$LOG"
fi

# --- D2: user LaunchAgent → bootstrap gui/<uid>, no sudo ---------------------
echo ""
echo "D2: user LaunchAgent → launchctl bootstrap gui/<uid> without sudo"
FAKE_HOME="$STUB_ROOT/d2-home"
mkdir -p "$FAKE_HOME/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME/Library/LaunchAgents/com.famclaw.famclaw.plist"
LOG="$STUB_ROOT/d2.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$FAKE_HOME" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D2: service_start succeeds for the gui domain" "$rc"
assert_contains "D2: bootstrap targeted gui/<uid>" "launchctl bootstrap gui/$(id -u) $FAKE_HOME/Library/LaunchAgents/com.famclaw.famclaw.plist" "$LOG"
if [ "$(id -u)" -ne 0 ]; then
  # The only sudo call permitted in a gui-domain run is the non-interactive
  # `-n` probe (D14); sudo must never wrap launchctl for the gui domain.
  assert_not_contains "D2: gui domain did not use sudo for launchctl" "^sudo launchctl" "$LOG"
fi

# --- D3: legacy com.famclaw.plist name is still detected ---------------------
echo ""
echo "D3: legacy com.famclaw.plist filename still detected"
FAKE_HOME3="$STUB_ROOT/d3-home"
mkdir -p "$FAKE_HOME3/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME3/Library/LaunchAgents/com.famclaw.plist"
LOG="$STUB_ROOT/d3.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$FAKE_HOME3" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D3: service_start succeeds for a legacy-named agent" "$rc"
assert_contains "D3: bootstrap targeted gui/<uid>" "launchctl bootstrap gui/$(id -u)" "$LOG"

# --- D4: launchctl bootstrap failure (error 125) propagates -------------------
echo ""
echo "D4: launchctl bootstrap error 125 propagates as non-zero rc"
LOG="$STUB_ROOT/d4.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG" FAKE_LC_RC=125
  export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_eq "D4: service_start returns launchctl's failure code" "125" "$rc"
assert_contains "D4: bootstrap was attempted in the system domain" "launchctl bootstrap system" "$LOG"

# --- D5: no plist anywhere → exit 3 with actionable guidance ------------------
echo ""
echo "D5: missing launchd plist exits 3 with guidance"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/base:$PATH"
    export FAKE_UNAME_S=Darwin
    export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  } 2>&1
)" || rc=$?
assert_eq "D5: sourcing exits 3 when no plist exists" "3" "$rc"
assert_msg_contains "D5: error names the missing plist" "plist for com.famclaw.famclaw not found" "$err"

# --- D6: FAMCLAW_LAUNCHD_ROOT without trailing slash is normalized -----------
echo ""
echo "D6: slash-less FAMCLAW_LAUNCHD_ROOT still detects the system daemon"
LOG="$STUB_ROOT/d6.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D6: service_start succeeds with a slash-less seam value" "$rc"
assert_contains "D6: bootstrap targeted the system domain" "launchctl bootstrap system $FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$LOG"

# --- D7: service control addresses the Label declared INSIDE the plist -------
echo ""
echo "D7: legacy plist with a differing Label is addressed by that declared label"
FAKE_HOME7="$STUB_ROOT/d7-home"
mkdir -p "$FAKE_HOME7/Library/LaunchAgents"
cat > "$FAKE_HOME7/Library/LaunchAgents/com.famclaw.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
  <dict>
    <key>Label</key><string>com.famclaw</string>
    <key>ProgramArguments</key><array><string>/usr/local/bin/famclaw</string></array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
  </dict>
</plist>
PLIST
LOG="$STUB_ROOT/d7.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$FAKE_HOME7" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_stop
  service_start
  service_active
) || rc=$?
assert_zero "D7: stop/start/active succeed for a legacy-labeled agent" "$rc"
assert_contains "D7: bootout targeted the declared label com.famclaw" "launchctl bootout gui/$(id -u)/com.famclaw$" "$LOG"
assert_contains "D7: the active check queried the declared label" "launchctl print gui/$(id -u)/com.famclaw$" "$LOG"
assert_not_contains "D7: nothing addressed the hardcoded label" "com.famclaw.famclaw" "$LOG"

# --- D8: sudo pre-check fails honestly instead of rolling back a good update --
# The verification loop spawns sudo per poll; an expired timestamp cache or no
# tty (cron) would fail EVERY poll and misclassify a running update as
# "failed to become active". ensure_sudo_access validates sudo ONCE up front
# and, when unavailable, reports honestly without rolling back.
echo ""
echo "D8: ensure_sudo_access reports unavailable sudo without rolling back"
if [ "$(id -u)" -ne 0 ]; then
  rc=0
  err="$(
    {
      export PATH="$STUB_ROOT/base:$PATH"
      export FAKE_UNAME_S=Darwin STUB_LOG="$STUB_ROOT/d8.log" FAKE_SUDO_V_RC=1
      export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT/"
      FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
      ensure_sudo_access
    } 2>&1
  )" || rc=$?
  assert_eq "D8: ensure_sudo_access returns 1 when sudo -v fails" "1" "$rc"
  assert_msg_contains "D8: message says the binary was NOT rolled back" "NOT rolled back" "$err"
  rc=0
  (
    export PATH="$STUB_ROOT/base:$PATH"
    export FAKE_UNAME_S=Darwin STUB_LOG="$STUB_ROOT/d8b.log"
    export HOME="$STUB_ROOT/empty-home" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT/"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    ensure_sudo_access
  ) || rc=$?
  assert_zero "D8: ensure_sudo_access passes when sudo works" "$rc"
  assert_contains "D8: sudo -v was probed once" "^sudo -v$" "$STUB_ROOT/d8b.log"
else
  ok "D8: skipped (running as root — no sudo pre-check needed)"
fi

# --- D9: a Label declared on the FOLLOWING line is still parsed --------------
echo ""
echo "D9: multi-line plist Label is parsed from the next line"
FAKE_HOME9="$STUB_ROOT/d9-home"
mkdir -p "$FAKE_HOME9/Library/LaunchAgents"
cat > "$FAKE_HOME9/Library/LaunchAgents/com.famclaw.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
  <dict>
    <key>Label</key>
    <string>com.famclaw.multi</string>
    <key>ProgramArguments</key><array><string>/usr/local/bin/famclaw</string></array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
  </dict>
</plist>
PLIST
LOG="$STUB_ROOT/d9.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$FAKE_HOME9" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_stop
  service_start
) || rc=$?
assert_zero "D9: service control succeeds for a multi-line-labeled agent" "$rc"
assert_contains "D9: bootout targeted the declared label" "launchctl bootout gui/$(id -u)/com.famclaw.multi$" "$LOG"

# --- D10: garbage after the Label key never becomes the service label --------
# The awk fallback reads the line AFTER <key>Label</key>; if that line is not
# a <string> element (malformed/odd plist), the label must fall back to the
# filename convention instead of treating the garbage as the label.
echo ""
echo "D10: non-string element after Label falls back to the filename convention"
FAKE_HOME10="$STUB_ROOT/d10-home"
mkdir -p "$FAKE_HOME10/Library/LaunchAgents"
cat > "$FAKE_HOME10/Library/LaunchAgents/com.famclaw.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
  <dict>
    <key>Label</key>
    <dict>
    <key>ProgramArguments</key><array><string>/usr/local/bin/famclaw</string></array>
    <key>RunAtLoad</key><true/>
  </dict>
</plist>
PLIST
LOG="$STUB_ROOT/d10.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export HOME="$FAKE_HOME10" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_stop
) || rc=$?
assert_zero "D10: service control succeeds via the filename convention" "$rc"
assert_contains "D10: bootout targeted the basename label" "launchctl bootout gui/$(id -u)/com.famclaw$" "$LOG"
assert_not_contains "D10: garbage <dict> never became the label" "<dict>" "$LOG"

# --- D11: root-run updater targets the console user's gui domain, not gui/0 ---
# `sudo ./update.sh` (or `sudo -i` first) makes id -u return 0. A user-agent
# install must NOT resolve to gui/0 — that is not a valid domain for the
# console user's job, `launchctl bootstrap gui/0` fails AFTER the binary
# swap, and the update is misreported. The gui uid is derived from the
# console login user instead (stat -f '%Su' /dev/console → id -u <user>).
echo ""
echo "D11: root-run updater bootstraps gui/<console-uid>, never gui/0"
FAKE_HOME11="$STUB_ROOT/d11-home"
mkdir -p "$FAKE_HOME11/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME11/Library/LaunchAgents/com.famclaw.famclaw.plist"
LOG="$STUB_ROOT/d11.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/root-sim:$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export FAKE_ID_UID=0 FAKE_CONSOLE_USER=alice FAKE_CONSOLE_UID=501
  export HOME="$FAKE_HOME11" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D11: service_start succeeds as root for a console-user agent" "$rc"
assert_contains "D11: bootstrap targeted gui/501 (the console user)" "launchctl bootstrap gui/501 $FAKE_HOME11/Library/LaunchAgents/com.famclaw.famclaw.plist" "$LOG"
assert_not_contains "D11: gui/0 was never targeted" "gui/0" "$LOG"

# --- D12: the LOADED job wins the domain pick, not the first plist found -----
# A machine can carry plists in both locations (leftover LaunchDaemon from an
# earlier attempt while the service really runs as a user LaunchAgent). The
# old first-match-by-location search managed the stale one: bootout/bootstrap
# the wrong job, report success, and leave the live process on the pre-update
# binary. The pick now prefers the domain whose job is actually loaded
# (launchctl print) and warns when both locations carry a plist.
echo ""
echo "D12: a stale plist in the other location does not win the domain pick"
FAKE_ROOT12="$STUB_ROOT/d12-root"
FAKE_HOME12="$STUB_ROOT/d12-home"
mkdir -p "$FAKE_ROOT12/Library/LaunchDaemons" "$FAKE_HOME12/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_ROOT12/Library/LaunchDaemons/com.famclaw.famclaw.plist"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME12/Library/LaunchAgents/com.famclaw.famclaw.plist"
LOG="$STUB_ROOT/d12.log"; : > "$LOG"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/base:$PATH"
    export FAKE_UNAME_S=Darwin STUB_LOG="$LOG" FAKE_LC_LOADED=gui
    export HOME="$FAKE_HOME12" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT12/"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    service_start
  } 2>&1
)" || rc=$?
assert_zero "D12: service_start succeeds for the loaded gui job" "$rc"
assert_contains "D12: bootstrap targeted the LOADED agent, not the stale daemon" "launchctl bootstrap gui/$(id -u) $FAKE_HOME12/Library/LaunchAgents/com.famclaw.famclaw.plist" "$LOG"
assert_not_contains "D12: the stale LaunchDaemon plist was not managed" "bootstrap system" "$LOG"
assert_msg_contains "D12: warning names the both-locations remnant" "BOTH LaunchDaemons and LaunchAgents" "$err"

# --- D13: a NON-root caller targets their OWN gui uid, not the console user's -
# The console-user lookup exists only for the root-run case (D11). A family
# member updating over SSH whose account does NOT own the console session
# must still target gui/<own uid> — resolving to the console user's uid
# would try to load their agent into ANOTHER user's session, which cannot
# happen, and bootstrap would fail AFTER the binary swap.
echo ""
echo "D13: non-root updater targets gui/<own uid>, never the console user's"
FAKE_HOME13="$STUB_ROOT/d13-home"
mkdir -p "$FAKE_HOME13/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME13/Library/LaunchAgents/com.famclaw.famclaw.plist"
LOG="$STUB_ROOT/d13.log"; : > "$LOG"
rc=0
(
  export PATH="$STUB_ROOT/root-sim:$STUB_ROOT/base:$PATH"
  export FAKE_UNAME_S=Darwin STUB_LOG="$LOG"
  export FAKE_ID_UID=1001 FAKE_CONSOLE_USER=alice FAKE_CONSOLE_UID=501
  export HOME="$FAKE_HOME13" FAMCLAW_LAUNCHD_ROOT="$STUB_ROOT/empty-root/"
  FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
  service_start
) || rc=$?
assert_zero "D13: service_start succeeds for the invoking user's own agent" "$rc"
assert_contains "D13: bootstrap targeted gui/1001 (the invoking user)" "launchctl bootstrap gui/1001 $FAKE_HOME13/Library/LaunchAgents/com.famclaw.famclaw.plist" "$LOG"
assert_not_contains "D13: the console user's uid was never targeted" "gui/501" "$LOG"

# --- D14: discovery never prompts — sudo -n probe gates the loaded pass ------
# The loaded pass probes the system domain with sudo. If sudo needs a password
# (no cached credentials, e.g. a no-tty cron run), discovery must NOT prompt or
# fail invisibly: it skips the system-domain candidates up front and WARNS, so
# the degradation to the location heuristic is explicit. The gui-domain probe
# needs no sudo and still wins the pick when the live job is the agent.
echo ""
echo "D14: sudo unavailable → loaded pass skips system probe, warns, agent still wins"
FAKE_ROOT14="$STUB_ROOT/d14-root"
FAKE_HOME14="$STUB_ROOT/d14-home"
mkdir -p "$FAKE_ROOT14/Library/LaunchDaemons" "$FAKE_HOME14/Library/LaunchAgents"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_ROOT14/Library/LaunchDaemons/com.famclaw.famclaw.plist"
cp "$FAKE_ROOT/Library/LaunchDaemons/com.famclaw.famclaw.plist" "$FAKE_HOME14/Library/LaunchAgents/com.famclaw.famclaw.plist"
LOG="$STUB_ROOT/d14.log"; : > "$LOG"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/base:$PATH"
    export FAKE_UNAME_S=Darwin STUB_LOG="$LOG" FAKE_LC_LOADED=gui FAKE_SUDO_N_RC=1
    export HOME="$FAKE_HOME14" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT14/"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    service_start
  } 2>&1
)" || rc=$?
assert_zero "D14: service_start succeeds without any sudo password prompt" "$rc"
assert_contains "D14: bootstrap targeted the LOADED agent, not the stale daemon" "launchctl bootstrap gui/$(id -u) $FAKE_HOME14/Library/LaunchAgents/com.famclaw.famclaw.plist" "$LOG"
assert_not_contains "D14: discovery never invoked sudo launchctl (no mid-search prompt)" "^sudo launchctl" "$LOG"
assert_msg_contains "D14: the skipped loaded-job check is warned about, not silent" "loaded-job check for the system domain skipped" "$err"

# --- D14b: same, but the live job is the daemon → location fallback + warning -
# When sudo is unavailable AND the loaded agent is not the live job, the pick
# degrades to the location heuristic (daemon first). That must still select the
# daemon correctly AND warn — the failure mode this guards against is a SILENT
# degradation, not the fallback itself.
echo ""
echo "D14b: sudo unavailable + live daemon → location fallback picks daemon, warns"
LOG="$STUB_ROOT/d14b.log"; : > "$LOG"
rc=0
err="$(
  {
    export PATH="$STUB_ROOT/base:$PATH"
    export FAKE_UNAME_S=Darwin STUB_LOG="$LOG" FAKE_LC_LOADED=system FAKE_SUDO_N_RC=1
    export HOME="$FAKE_HOME14" FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT14/"
    FAMCLAW_UPDATE_SOURCE_ONLY=1 . "$UPDATE_SH"
    service_start
  } 2>&1
)" || rc=$?
assert_zero "D14b: service_start succeeds via the location fallback" "$rc"
assert_contains "D14b: bootstrap targeted the system domain (live job)" "^sudo launchctl bootstrap system" "$LOG"
assert_msg_contains "D14b: the skipped loaded-job check is warned about, not silent" "loaded-job check for the system domain skipped" "$err"

# --- G1: stdin execution (the documented `curl … | bash` path) runs the flow --
echo ""
echo "G1: stdin execution reaches the update flow — never a silent no-op"
rc=0
out="$(
  {
    export PATH="$STUB_ROOT/base"
    export FAKE_UNAME_S=Linux FAMCLAW_BIN="$STUB_ROOT/empty-home/famclaw"
    "$REAL_BASH" < "$UPDATE_SH"
  } 2>&1
)" || rc=$?
assert_msg_contains "G1: banner printed → the main flow ran, not a no-op" "FamClaw updater" "$out"
if [ "$rc" -ne 0 ]; then
  ok "G1: the flow aborts loudly at its first missing tool (none stubbed for the download step)"
else
  bad "G1: stdin run unexpectedly exited 0 — that would be the silent-no-op failure mode"
fi

# --- G2: a leaked FAMCLAW_UPDATE_SOURCE_ONLY must not break direct execution --
# Simulates the var being exported in an operator shell/profile (or inherited
# through `sudo -E`) when `bash scripts/update.sh` runs for real: the update
# must proceed, not abort on a sourced-script `return` error or skip silently.
echo ""
echo "G2: env var leaked into direct execution still runs the update flow"
rc=0
out="$(
  {
    export PATH="$STUB_ROOT/base"
    export FAKE_UNAME_S=Linux FAMCLAW_BIN="$STUB_ROOT/empty-home/famclaw"
    export FAMCLAW_UPDATE_SOURCE_ONLY=1
    "$REAL_BASH" "$UPDATE_SH"
  } 2>&1
)" || rc=$?
assert_msg_contains "G2: banner printed → main flow ran despite the leaked env var" "FamClaw updater" "$out"
case "$out" in
  *"from a function or sourced script"*)
    bad "G2: direct run hit the sourced-script return error — the guard misfired" ;;
  *)
    ok "G2: no sourced-script return error leaked into the run" ;;
esac
if [ "$rc" -ne 0 ]; then
  ok "G2: the flow aborts loudly at its first missing tool (as in G1)"
else
  bad "G2: direct run unexpectedly exited 0"
fi

# --- G3: a leaked FAMCLAW_LAUNCHD_ROOT must not redirect direct execution -----
# The seam is honored ONLY in source-only mode. If an operator shell (or
# `sudo -E`) leaks it into a real `bash scripts/update.sh`, the plist search
# must use the REAL root — never a stray directory that could point sudo at an
# attacker-chosen plist. On hosts without the real system plist installed the
# run must exit 3 naming the real root; on hosts WITH it (a real Mac with
# famclaw installed) the run proceeds and aborts at the first unstubbed tool,
# so the redirect assertion is skipped there.
echo ""
echo "G3: leaked FAMCLAW_LAUNCHD_ROOT is ignored in direct execution"
rc=0
out="$(
  {
    export PATH="$STUB_ROOT/base"
    export FAKE_UNAME_S=Darwin FAMCLAW_BIN="$STUB_ROOT/empty-home/famclaw"
    export HOME="$STUB_ROOT/empty-home"
    export FAMCLAW_UPDATE_SOURCE_ONLY=1 FAMCLAW_LAUNCHD_ROOT="$FAKE_ROOT/"
    "$REAL_BASH" "$UPDATE_SH"
  } 2>&1
)" || rc=$?
if [ -f /Library/LaunchDaemons/com.famclaw.famclaw.plist ]; then
  if [ "$rc" -ne 0 ]; then
    ok "G3: host has the real system plist; run aborts loudly at its first missing tool"
  else
    bad "G3: direct run unexpectedly exited 0"
  fi
else
  assert_eq "G3: direct run exits 3 — the leaked seam was ignored" "3" "$rc"
  assert_msg_contains "G3: error names the REAL root, not the seam" "checked /Library/LaunchDaemons/" "$out"
  case "$out" in
    *"$FAKE_ROOT"*) bad "G3: leaked FAMCLAW_LAUNCHD_ROOT surfaced in output" ;;
    *) ok "G3: leaked FAMCLAW_LAUNCHD_ROOT never surfaced" ;;
  esac
fi

# --- Summary ------------------------------------------------------------------
echo ""
echo "────────────────────────────────────────────────────"
echo " update.sh regression tests: ${pass} passed, ${fail} failed"
echo "────────────────────────────────────────────────────"
if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "ALL PASS"