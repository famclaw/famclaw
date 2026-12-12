#!/usr/bin/env bash
# FamClaw updater — cross-platform (Linux systemd + macOS launchd).
#
# Downloads the latest release for the current OS/arch, verifies the goreleaser
# checksums.txt entry, extracts the tar.xz, swaps the binary atomically, and
# restarts the service via the platform's service manager. On startup failure
# within $TIMEOUT seconds, rolls back to the previous binary.
#
# Env overrides:
#   FAMCLAW_BIN     - target binary path (default: /usr/local/bin/famclaw)
#   FAMCLAW_VERSION - specific tag to install (default: latest)
#   TIMEOUT         - startup wait in seconds (default: 30)

set -euo pipefail

# ── Platform detection ───────────────────────────────────────────────────────
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
RAW_ARCH=$(uname -m)
case "$RAW_ARCH" in
    aarch64|arm64) ARCH="arm64" ;;
    armv7l)        ARCH="armv7" ;;
    x86_64|amd64)  ARCH="amd64" ;;
    *) echo "ERROR: unsupported architecture: $RAW_ARCH" >&2; exit 2 ;;
esac
case "$OS" in
    linux|darwin) ;;
    *) echo "ERROR: unsupported OS: $OS (this updater supports linux and darwin)" >&2; exit 2 ;;
esac

BINARY="${FAMCLAW_BIN:-/usr/local/bin/famclaw}"
TIMEOUT="${TIMEOUT:-30}"
VERSION="${FAMCLAW_VERSION:-latest}"

if [ "$VERSION" = "latest" ]; then
    RELEASE_BASE="https://github.com/famclaw/famclaw/releases/latest/download"
else
    RELEASE_BASE="https://github.com/famclaw/famclaw/releases/download/${VERSION}"
fi

ARTIFACT_BASE="famclaw-${OS}-${ARCH}"
ARTIFACT_ARCHIVE="${ARTIFACT_BASE}.tar.xz"

# True only when this script is genuinely being sourced under the test
# harness (FAMCLAW_UPDATE_SOURCE_ONLY=1 AND BASH_SOURCE[0] set and different
# from $0). The source-only early return and the FAMCLAW_LAUNCHD_ROOT seam
# below both gate on this, so a leaked env var in a real `curl … | bash` or
# direct execution is inert: it can never skip the update or redirect which
# plist gets sudo-loaded.
SOURCE_ONLY=false
if [ "${FAMCLAW_UPDATE_SOURCE_ONLY:-0}" = "1" ] \
   && [ -n "${BASH_SOURCE[0]:-}" ] && [ "${BASH_SOURCE[0]}" != "$0" ]; then
    SOURCE_ONLY=true
fi

# ── Platform-specific service control ────────────────────────────────────────
if [ "$OS" = "darwin" ]; then
    SERVICE_LABEL="com.famclaw.famclaw"

    # launchd has two domains relevant here: "system" (LaunchDaemons — run
    # headless, need root to load/unload) and "gui/<uid>" (per-user
    # LaunchAgents — need an active console login session; over plain SSH on
    # a machine with no GUI login the gui domain is inaccessible and
    # `bootstrap` fails with error 125). Detect which domain actually owns
    # the label instead of assuming the user agent: headless Macs run the
    # service as a system LaunchDaemon. The label-named plist is what
    # `make install-launchd` installs; the bare com.famclaw.plist is what
    # older installs have.
    #
    # FAMCLAW_LAUNCHD_ROOT is a test seam used by scripts/test-update-sh.sh
    # to simulate the system domain without root. It is honored ONLY in
    # source-only mode (see SOURCE_ONLY above), so an inherited value in a
    # real invocation can never redirect which plist gets sudo-loaded as
    # root. The value is normalized to end with exactly one slash, so a seam
    # set without one (e.g. /opt/famclaw) cannot concatenate into a bogus
    # "/opt/famclawLibrary/..." path and silently miss an existing plist.
    LAUNCHD_ROOT="/"
    if [ "$SOURCE_ONLY" = true ]; then
        LAUNCHD_ROOT="${FAMCLAW_LAUNCHD_ROOT:-/}"
    fi
    LAUNCHD_ROOT="${LAUNCHD_ROOT%/}/"

    # The gui domain belongs to a login session. A root-run updater (`sudo
    # -i`, or `sudo ./update.sh` because the install dir needs root) has id
    # -u yield 0, and gui/0 is not a valid domain for the console user's
    # job — `launchctl bootstrap gui/0` fails AFTER the binary swap, the
    # exact failure mode this updater must not have. So for ROOT runs only,
    # derive the uid from the console login user; fall back to id -u when
    # there is no console session (headless — the gui domain is unreachable
    # there anyway, error 125). A NON-root caller already has the right
    # domain: their own uid. Resolving to the console user's uid in that
    # case would target another user's session, which cannot load an agent
    # owned by a different user — `launchctl bootstrap gui/console-uid` on
    # such a plist fails after the swap (e.g. a family member updating over
    # SSH on a Mac whose console session belongs to another account).
    gui_uid() {
        local my_uid="" console_user="" uid=""
        my_uid=$(id -u 2>/dev/null || true)
        if [ "$my_uid" = "0" ]; then
            console_user=$(stat -f '%Su' /dev/console 2>/dev/null || true)
            if [ -n "$console_user" ] && [ "$console_user" != "root" ]; then
                uid=$(id -u "$console_user" 2>/dev/null || true)
                if [ -n "$uid" ]; then
                    printf '%s' "$uid"
                    return 0
                fi
            fi
        fi
        # Never fail the assignment under set -e when neither tool is
        # available (e.g. an isolated test PATH): an empty uid degrades to
        # the same "gui/" domain error the old code produced.
        printf '%s' "$my_uid"
        return 0
    }
    GUI_UID="$(gui_uid)"

    # launchd addresses jobs by the Label key INSIDE the plist, not by the
    # plist filename. Legacy installs may carry a plist whose Label differs
    # from the current one (e.g. com.famclaw), so re-derive SERVICE_LABEL
    # from the plist we actually found — otherwise service_stop/service_active
    # would address a label that does not exist, and a successful update
    # would be classified as "failed to become active" and rolled back.
    # Preference: plutil (always present on macOS), then an XML parse, then
    # the launchd filename==Label convention as a last resort.
    launchd_declared_label() {
        local plist="$1" label=""
        if command -v plutil >/dev/null 2>&1; then
            label=$(plutil -extract Label raw "$plist" 2>/dev/null || true)
        fi
        if [ -z "$label" ]; then
            label=$(awk '
                index($0, "<key>Label</key>") {
                    line = $0
                    sub(/.*<key>Label<\/key>/, "", line)
                    if (line ~ /<string>/) {
                        sub(/.*<string>/, "", line)
                        sub(/<\/string>.*/, "", line)
                        if (line != "") { print line; exit }
                    } else if ((getline line) > 0 && line ~ /<string>/) {
                        sub(/.*<string>/, "", line)
                        sub(/<\/string>.*/, "", line)
                        gsub(/^[ \t]+|[ \t]+$/, "", line)
                        if (line != "") { print line; exit }
                    }
                }' "$plist" 2>/dev/null || true)
        fi
        if [ -z "$label" ]; then
            label=$(basename "$plist" .plist)
        fi
        printf '%s' "$label"
    }

    launchd_domain_for() {
        case "$1" in
            */Library/LaunchDaemons/*) printf 'system' ;;
            *)                         printf 'gui/%s' "$GUI_UID" ;;
        esac
    }
    # Run launchctl in a domain: only the system domain needs sudo, and only
    # when the caller is not already root.
    launchd_run_in() {
        local domain="$1"; shift
        if [ "$domain" = "system" ] && [ "$(id -u)" -ne 0 ]; then
            sudo launchctl "$@"
        else
            launchctl "$@"
        fi
    }
    launchd_as_root() { launchd_run_in "$LAUNCHD_DOMAIN" "$@"; }
    # True when a job with this label is loaded in this domain — the ground
    # truth for which domain the service actually runs in.
    launchd_job_loaded() {
        launchd_run_in "$1" print "$1/$2" >/dev/null 2>&1
    }

    LAUNCHD_PLIST=""
    LAUNCHD_DOMAIN=""
    # Pick the plist to manage. First preference: the domain whose job is
    # ACTUALLY loaded (launchctl print). A machine can carry plists in both
    # locations — e.g. a leftover LaunchDaemon from an earlier attempt while
    # the service really runs as a user LaunchAgent (or vice versa after an
    # agent→daemon migration). First-match-by-location would then manage the
    # stale one: bootout/bootstrap the wrong job, report success because the
    # stale job was just loaded, and leave the process serving traffic on the
    # pre-update binary with no rollback and no warning. When neither job is
    # loaded (fresh install, bootout in progress), fall back to the location
    # heuristic — search order, system domain first.
    # Discovery must never prompt: the loaded pass probes the system domain
    # with sudo, and an interactive password prompt mid-search (or silent
    # failures on a no-tty cron/automation run) degrades the pick to the
    # location heuristic invisibly. Check ONCE, non-interactively, whether
    # sudo can authenticate without prompting; when it cannot, the loaded
    # pass skips system-domain candidates and we WARN below — ensure_sudo_access
    # later validates sudo again, with its own honest report, before the
    # post-swap verification.
    LOADED_PROBE_OK=0
    _probe_uid="$(id -u 2>/dev/null || true)"
    if [ "$_probe_uid" = "0" ] || sudo -n true 2>/dev/null; then
        LOADED_PROBE_OK=1
    fi
    for _pass in loaded first; do
        for _plist in \
            "${LAUNCHD_ROOT}Library/LaunchDaemons/${SERVICE_LABEL}.plist" \
            "${LAUNCHD_ROOT}Library/LaunchAgents/${SERVICE_LABEL}.plist" \
            "${HOME}/Library/LaunchAgents/${SERVICE_LABEL}.plist" \
            "${LAUNCHD_ROOT}Library/LaunchDaemons/com.famclaw.plist" \
            "${LAUNCHD_ROOT}Library/LaunchAgents/com.famclaw.plist" \
            "${HOME}/Library/LaunchAgents/com.famclaw.plist"; do
            [ -f "$_plist" ] || continue
            if [ "$_pass" = loaded ]; then
                if [ "$LOADED_PROBE_OK" != 1 ] && [ "$(launchd_domain_for "$_plist")" = "system" ]; then
                    continue
                fi
                launchd_job_loaded "$(launchd_domain_for "$_plist")" \
                    "$(launchd_declared_label "$_plist")" || continue
            fi
            LAUNCHD_PLIST="$_plist"
            LAUNCHD_DOMAIN="$(launchd_domain_for "$_plist")"
            break 2
        done
    done

    # A migration remnant (plists in BOTH locations) is exactly the condition
    # under which the wrong-domain pick happens; warn so the stale one gets
    # cleaned up instead of silently diverging from the live job.
    if [ -n "$LAUNCHD_PLIST" ]; then
        _has_daemon=0; _has_agent=0
        for _plist in "${LAUNCHD_ROOT}Library/LaunchDaemons/${SERVICE_LABEL}.plist" \
                      "${LAUNCHD_ROOT}Library/LaunchDaemons/com.famclaw.plist"; do
            [ -f "$_plist" ] && _has_daemon=1
        done
        for _plist in "${LAUNCHD_ROOT}Library/LaunchAgents/${SERVICE_LABEL}.plist" \
                      "${LAUNCHD_ROOT}Library/LaunchAgents/com.famclaw.plist" \
                      "${HOME}/Library/LaunchAgents/${SERVICE_LABEL}.plist" \
                      "${HOME}/Library/LaunchAgents/com.famclaw.plist"; do
            [ -f "$_plist" ] && _has_agent=1
        done
        if [ "$_has_daemon" = 1 ] && [ "$_has_agent" = 1 ]; then
            echo "  ⚠ plists exist in BOTH LaunchDaemons and LaunchAgents (migration remnant?);" >&2
            echo "    managing the ${LAUNCHD_DOMAIN} domain — the other location's job is left untouched." >&2
        fi
        if [ "$_has_daemon" = 1 ] && [ "$LOADED_PROBE_OK" != 1 ]; then
            echo "  ⚠ sudo needs a password here — loaded-job check for the system domain skipped;" >&2
            echo "    a stale LaunchDaemon plist would win over a live LaunchAgent (run 'sudo -v'" >&2
            echo "    first to cache credentials and enable the check)." >&2
        fi
    fi

    if [ -z "$LAUNCHD_PLIST" ]; then
        echo "ERROR: launchd plist for ${SERVICE_LABEL} not found (checked ${LAUNCHD_ROOT}Library/LaunchDaemons/, ${LAUNCHD_ROOT}Library/LaunchAgents/ and ${HOME}/Library/LaunchAgents/)" >&2
        echo "       Install it with 'make install-launchd' (substitutes FAMCLAW_DIR + CURRENT_USER in scripts/com.famclaw.plist)" >&2
        echo "       or move an existing ~/Library/LaunchAgents/com.famclaw.plist to ${SERVICE_LABEL}.plist." >&2
        exit 3
    fi

    # Re-derive the service label from the plist we actually found (see
    # launchd_declared_label above): launchd addresses jobs by the Label key
    # INSIDE the plist, and legacy installs may declare a different label.
    SERVICE_LABEL=$(launchd_declared_label "$LAUNCHD_PLIST")

    service_stop()   { launchd_as_root bootout "${LAUNCHD_DOMAIN}/${SERVICE_LABEL}" 2>/dev/null || true; }
    service_start()  { launchd_as_root bootstrap "$LAUNCHD_DOMAIN" "$LAUNCHD_PLIST"; }
    service_active() { launchd_as_root print "${LAUNCHD_DOMAIN}/${SERVICE_LABEL}" >/dev/null 2>&1; }
    service_restart_hint() {
        if [ "$LAUNCHD_DOMAIN" = "system" ]; then
            echo "    Manual restart: sudo launchctl kickstart -k ${LAUNCHD_DOMAIN}/${SERVICE_LABEL}"
            echo "    (or, if the job is unloaded: sudo launchctl bootstrap system ${LAUNCHD_PLIST})"
        else
            echo "    Manual restart: launchctl bootstrap ${LAUNCHD_DOMAIN} ${LAUNCHD_PLIST} (needs a console/GUI login session)"
        fi
    }
else
    SERVICE="${FAMCLAW_SERVICE:-famclaw}"
    SERVICE_LABEL="$SERVICE"

    service_stop()   { sudo systemctl stop "$SERVICE" 2>/dev/null || true; }
    service_start()  { sudo systemctl start "$SERVICE"; }
    service_active() { systemctl is-active --quiet "$SERVICE"; }
    service_restart_hint() { echo "    Manual restart: sudo systemctl start ${SERVICE}"; }
fi

# The startup-verification loop calls service_active up to TIMEOUT times, and
# each call for the system domain spawns a fresh sudo. If sudo cannot
# authenticate at that moment (expired timestamp cache, no tty under cron),
# EVERY poll would fail and a running update would be misclassified as
# "failed to become active" and rolled back. Validate sudo access ONCE before
# the loop; when unavailable, report honestly and leave the (successfully
# started) new binary in place instead of rolling back a good update.
ensure_sudo_access() {
    if [ "${LAUNCHD_DOMAIN:-}" = "system" ] && [ "$(id -u)" -ne 0 ]; then
        if ! sudo -v 2>/dev/null; then
            echo "  ⚠ sudo authentication unavailable — cannot verify the service became active." >&2
            echo "    The new binary IS installed and was started; it was NOT rolled back." >&2
            service_restart_hint >&2
            return 1
        fi
    fi
    return 0
}

# ── Checksum verifier selection ──────────────────────────────────────────────
# macOS's /sbin/sha256sum is the BSD variant, which does NOT support `-c`
# stdin verification (it prints usage and exits 1) — preferring it
# unconditionally reported provably-good artifacts as "Checksum mismatch".
# Both `sha256sum -c` and `shasum -a 256 -c` also exit 0 on EMPTY stdin, so
# an empty/truncated checksum stream would pass the gate for a completely
# unverified artifact. sha_verify therefore (1) buffers stdin and fails
# closed unless it holds at least one well-formed "<64-hex>  <file>" entry,
# and (2) probes `-c` support directly — `printf '' | tool -c` exits 0
# exactly when -c works — instead of sniffing `--version`, which wrongly
# skips implementations that support -c but lack --version. Verifier output
# is no longer discarded, so a mismatch reports which file failed.
sha_verify() {
    local NL=$'\n' input="" line hash entries=0
    while IFS= read -r line || [ -n "$line" ]; do
        [ -n "$line" ] || continue
        input="${input:+$input$NL}$line"
        hash="${line%%[[:space:]]*}"
        if [ "${#hash}" -eq 64 ] && [ "$hash" = "${hash//[!0-9a-fA-F]/}" ]; then
            entries=$((entries + 1))
        fi
    done
    if [ "$entries" -eq 0 ]; then
        echo "error: no checksum entries to verify (empty or malformed checksum stream)" >&2
        return 1
    fi
    if command -v sha256sum >/dev/null 2>&1 && printf '' | sha256sum -c >/dev/null 2>&1; then
        printf '%s\n' "$input" | sha256sum -c
    elif command -v shasum >/dev/null 2>&1; then
        printf '%s\n' "$input" | shasum -a 256 -c
    else
        echo "error: no checksum tool available (checked sha256sum -c and shasum -a 256 -c on PATH)" >&2
        return 1
    fi
}

# ── Source guard ─────────────────────────────────────────────────────────────
# scripts/test-update-sh.sh sources this file to exercise the service-control
# and checksum helpers; when sourced in source-only mode (SOURCE_ONLY, computed
# at the top of this file), stop here so the update flow does not run. The
# condition requires the env var AND a genuine source: a mis-detected "sourced"
# state would skip the entire update (the documented invocation is
# `curl … | bash`, whose stdin scripts leave BASH_SOURCE unset), and a bare
# `return 0` under an inherited env var would hard-error in a direct execution.
# Only the test harness sets FAMCLAW_UPDATE_SOURCE_ONLY=1; a leaked value in a
# real invocation is inert.
if [ "$SOURCE_ONLY" = true ]; then
    return 0
fi

# Need sudo to write the binary if the target dir isn't user-writable
if [ -w "$(dirname "$BINARY")" ]; then SUDO=""; else SUDO="sudo"; fi

echo "FamClaw updater"
echo "  Platform: ${OS}/${ARCH}"
echo "  Version:  ${VERSION}"
echo "  Binary:   ${BINARY}"
echo "  Service:  ${SERVICE_LABEL}"
echo

# ── Backup current binary ────────────────────────────────────────────────────
BACKUP="${TMPDIR:-/tmp}/famclaw-previous-$$"
if [ -f "$BINARY" ]; then
    cp "$BINARY" "$BACKUP"
    echo "  Backed up current binary to $BACKUP"
fi

# ── Download artifact + checksums ────────────────────────────────────────────
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

echo "  Downloading ${ARTIFACT_ARCHIVE}..."
curl -fsSL "${RELEASE_BASE}/${ARTIFACT_ARCHIVE}" -o "${TMP}/${ARTIFACT_ARCHIVE}"

echo "  Downloading checksums.txt..."
curl -fsSL "${RELEASE_BASE}/checksums.txt" -o "${TMP}/checksums.txt"

# ── Verify checksum (goreleaser convention: single checksums.txt with all hashes) ──
echo "  Verifying checksum..."
(
    cd "$TMP"
    # Extract just the line for our artifact and pipe it to the OS-appropriate verifier
    if awk -v f="$ARTIFACT_ARCHIVE" '$NF == f' checksums.txt | sha_verify; then
        echo "  ✓ Checksum verified"
    else
        echo "  ✗ Checksum mismatch — aborting" >&2
        exit 1
    fi
)

# ── Extract (tar.xz contains the famclaw binary + maybe LICENSE/README) ──────
echo "  Extracting archive..."
mkdir -p "${TMP}/extract"
tar -xJf "${TMP}/${ARTIFACT_ARCHIVE}" -C "${TMP}/extract"

NEW_BIN=$(find "${TMP}/extract" -name "famclaw" -type f -perm -u+x | head -1)
if [ -z "$NEW_BIN" ]; then
    # Fallback: file might not have +x on tar extract; pick the binary by name regardless
    NEW_BIN=$(find "${TMP}/extract" -name "famclaw" -type f | head -1)
fi
if [ -z "$NEW_BIN" ] || [ ! -f "$NEW_BIN" ]; then
    echo "ERROR: famclaw binary not found inside archive — extracted contents:" >&2
    find "${TMP}/extract" -maxdepth 3 >&2
    exit 1
fi
chmod +x "$NEW_BIN"

# ── Stop, install, start ─────────────────────────────────────────────────────
echo "  Stopping service..."
service_stop

echo "  Installing new binary to ${BINARY}..."
$SUDO mkdir -p "$(dirname "$BINARY")"
# Use atomic rename to avoid SIGKILL (exit 137) when binary is running
  TMP_PATH="$(dirname "$BINARY")/.famclaw.tmp.$$"
  $SUDO cp "$NEW_BIN" "$TMP_PATH"
  $SUDO mv -f "$TMP_PATH" "$BINARY"
$SUDO chmod +x "$BINARY"

echo "  Starting service..."
# A start failure must NOT abort under set -e before any rollback path runs
# (v0.16.1 Mac update: `launchctl bootstrap gui/501 ...` → error 125 over
# SSH killed the script after the binary swap, leaving the service down with
# no guidance). Report the failure with an actionable restart hint instead.
if ! service_start; then
    echo "  ⚠ Could not start ${SERVICE_LABEL} from this session — the new binary IS installed." >&2
    echo "    If the service is not running, restart it manually:" >&2
    service_restart_hint >&2
    if [ -f "$BACKUP" ]; then
        echo "    Previous binary backup: ${BACKUP}" >&2
    fi
    exit 1
fi

# ── Verify startup ───────────────────────────────────────────────────────────
if ! ensure_sudo_access; then
    exit 1
fi
echo "  Waiting up to ${TIMEOUT}s for service to become active..."
STARTED=false
for _ in $(seq 1 "$TIMEOUT"); do
    if service_active; then STARTED=true; break; fi
    sleep 1
done

if [ "$STARTED" = true ]; then
    VERSION_OUT=$("$BINARY" --version 2>&1 | head -1 || echo "unknown")
    echo
    echo "  ✓ Updated successfully — running version: $VERSION_OUT"
    exit 0
fi

# ── Rollback on failure ──────────────────────────────────────────────────────
echo
echo "  ✗ New binary failed to become active within ${TIMEOUT}s — rolling back..." >&2
if [ -f "$BACKUP" ]; then
    $SUDO cp "$BACKUP" "$BINARY"
    $SUDO chmod +x "$BINARY"
    # Guard against set -e: a failing restart here must still report, not abort.
    if service_start && service_active; then
        echo "  ↻ Rolled back to previous binary." >&2
    else
        echo "  ⚠ Rollback also failed — manual intervention needed." >&2
        service_restart_hint >&2
    fi
else
    echo "  ⚠ No backup available — manual intervention needed." >&2
fi
exit 1
