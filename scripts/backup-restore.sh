#!/usr/bin/env bash
# FamClaw household-data backup and restore — cross-platform (Linux + macOS).
#
# Subcommands:
#   backup  --config <path> --db <path> --out <dir>
#       Creates <out>/famclaw-backup-<YYYYmmdd-HHMMSS>/ containing:
#         - famclaw.db   online WAL-safe SQLite snapshot (`sqlite3 .backup`),
#                        gated on `PRAGMA integrity_check` = ok (fail closed)
#         - config.yaml  copy of the config file, mode 0600
#         - SHA256SUMS   manifest ("<sha256>  <name>" per line), generated with
#                        sha256sum when available, else macOS-style `shasum -a 256`
#
#   verify  <backup-dir>
#       Verifies SHA256SUMS (fails closed on an empty or malformed manifest,
#       using the same `-c` probe logic as scripts/update.sh so the BSD
#       sha256sum variant that lacks `-c` is never trusted) and runs
#       `PRAGMA integrity_check` on the backed-up database.
#
#   restore --from <backup-dir> --config <path> --db <path> [--dry-run]
#       Verifies the backup first, then (unless --dry-run): saves a safety
#       `.pre-restore` copy of each existing target file, removes stale
#       `-wal`/`-shm` sidecar files of the target database, and swaps the
#       restored files in via a same-directory temp file + `mv` (atomic rename).
#
# Stop the famclaw service before running backup or restore; the WAL-safe
# `.backup` snapshot is consistent even while the service runs, but a restore
# under a live service would be raced by SQLite.
#
# Exit codes: 0 success, 1 operational failure, 2 usage error.

set -euo pipefail

usage() {
    cat <<'EOF'
Usage:
  backup-restore.sh backup  --config <path> --db <path> --out <dir>
  backup-restore.sh verify  <backup-dir>
  backup-restore.sh restore --from <backup-dir> --config <path> --db <path> [--dry-run]

Examples:
  backup-restore.sh backup --config config.yaml --db famclaw.db --out ~/backups
  backup-restore.sh verify ~/backups/famclaw-backup-20261217-120000
  backup-restore.sh restore --from ~/backups/famclaw-backup-20261217-120000 \
      --config config.yaml --db famclaw.db
EOF
}

require_cmd() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "error: required command '$1' not found on PATH" >&2
        exit 1
    fi
}

# ── Checksum tool selection ─────────────────────────────────────────────────
# Generation: prefer coreutils `sha256sum`; fall back to perl `shasum -a 256`
# (present on macOS, which ships no sha256sum by default). Both emit the
# standard "<hash>  <name>" manifest format.
sha256_gen() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$@"
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$@"
    else
        echo "error: no checksum tool available (checked sha256sum and shasum on PATH)" >&2
        return 1
    fi
}

# Verification uses the same two fail-closed gates as scripts/update.sh:
# (1) the manifest must hold at least one well-formed "<64-hex>  <file>"
# entry — both verifiers exit 0 on an EMPTY stdin, so an empty/truncated
# SHA256SUMS would otherwise pass as "verified"; (2) `-c` support is probed
# directly (`printf '' | tool -c` exits 0 exactly when -c works) instead of
# sniffing --version, because macOS's BSD sha256sum prints usage and exits 1.
verify_sums() {
    local dir="$1" sums="$1/SHA256SUMS" line hash entries=0 input="" NL=$'\n'
    if [ ! -f "$sums" ]; then
        echo "error: manifest not found: $sums" >&2
        return 1
    fi
    if [ ! -s "$sums" ]; then
        echo "error: SHA256SUMS is empty — refusing to pass an unverified backup" >&2
        return 1
    fi
    while IFS= read -r line || [ -n "$line" ]; do
        [ -n "$line" ] || continue
        input="${input:+$input$NL}$line"
        hash="${line%%[[:space:]]*}"
        if [ "${#hash}" -eq 64 ] && [ "$hash" = "${hash//[!0-9a-fA-F]/}" ]; then
            entries=$((entries + 1))
        fi
    done < "$sums"
    if [ "$entries" -eq 0 ]; then
        echo "error: SHA256SUMS holds no valid entries (malformed manifest)" >&2
        return 1
    fi
    if command -v sha256sum >/dev/null 2>&1 && printf '' | sha256sum -c >/dev/null 2>&1; then
        (cd "$dir" && printf '%s\n' "$input" | sha256sum -c)
    elif command -v shasum >/dev/null 2>&1; then
        (cd "$dir" && printf '%s\n' "$input" | shasum -a 256 -c)
    else
        echo "error: no checksum tool available (checked sha256sum -c and shasum -a 256 -c on PATH)" >&2
        return 1
    fi
}

# ── SQLite helpers ───────────────────────────────────────────────────────────
sqlite_ok() {
    local out
    if ! out=$(sqlite3 "$1" "PRAGMA integrity_check;" 2>&1); then
        echo "error: integrity_check failed on $1: $out" >&2
        return 1
    fi
    if [ "$out" != "ok" ]; then
        echo "error: integrity_check on $1 returned: $out" >&2
        return 1
    fi
}

# ── Subcommands ──────────────────────────────────────────────────────────────
cmd_backup() {
    local config="" db="" out="" ts dest
    while [ $# -gt 0 ]; do
        case "$1" in
            --config) config="${2:?--config requires a value}"; shift 2 ;;
            --db)     db="${2:?--db requires a value}"; shift 2 ;;
            --out)    out="${2:?--out requires a value}"; shift 2 ;;
            *) echo "error: unknown backup option: $1" >&2; usage >&2; exit 2 ;;
        esac
    done
    if [ -z "$config" ] || [ -z "$db" ] || [ -z "$out" ]; then
        echo "error: backup requires --config, --db and --out" >&2
        usage >&2
        exit 2
    fi
    [ -f "$config" ] || { echo "error: config file not found: $config" >&2; exit 1; }
    [ -f "$db" ]     || { echo "error: database file not found: $db" >&2; exit 1; }
    require_cmd sqlite3
    mkdir -p "$out" || { echo "error: cannot create output directory: $out" >&2; exit 1; }

    ts=$(date +%Y%m%d-%H%M%S)
    dest="$out/famclaw-backup-$ts"
    mkdir -p "$dest"

    # Online WAL-safe snapshot: `.backup` reads through the WAL, so a running
    # service does not corrupt the copy. A failed or non-ok backup is removed
    # so a half-written directory can never be verified or restored later.
    if ! sqlite3 "$db" ".backup '$dest/famclaw.db'"; then
        rm -rf "$dest"
        echo "error: sqlite3 .backup failed — discarded incomplete backup" >&2
        exit 1
    fi
    if ! sqlite_ok "$dest/famclaw.db"; then
        rm -rf "$dest"
        echo "error: backup failed integrity_check — discarded incomplete backup" >&2
        exit 1
    fi
    chmod 600 "$dest/famclaw.db"

    cp "$config" "$dest/config.yaml"
    chmod 600 "$dest/config.yaml"

    (cd "$dest" && sha256_gen famclaw.db config.yaml > SHA256SUMS)

    echo "Backup created: $dest"
    echo "  famclaw.db (integrity ok), config.yaml (0600), SHA256SUMS"
}

cmd_verify() {
    local dir="${1:-}"
    if [ -z "$dir" ]; then
        echo "error: verify requires a backup directory" >&2
        usage >&2
        exit 2
    fi
    [ -d "$dir" ] || { echo "error: backup directory not found: $dir" >&2; return 1; }
    verify_sums "$dir" || return 1
    require_cmd sqlite3
    sqlite_ok "$dir/famclaw.db" || return 1
    echo "OK: $dir passed checksum and integrity verification"
}

# Atomic swap: stage the restored content in a temp file in the target's own
# directory (same filesystem, so `mv` is an atomic rename), after saving a
# `.pre-restore` safety copy of whatever was there.
swap_in() {
    local src="$1" dst="$2" dir tmp
    dir=$(dirname "$dst")
    mkdir -p "$dir"
    if [ -f "$dst" ]; then
        cp -p "$dst" "$dst.pre-restore"
    fi
    tmp=$(mktemp "$dir/.famclaw-restore.XXXXXX")
    cp "$src" "$tmp"
    mv -f "$tmp" "$dst"
    chmod 600 "$dst"
}

cmd_restore() {
    local from="" config="" db="" dry_run=false src_db src_cfg
    while [ $# -gt 0 ]; do
        case "$1" in
            --from)    from="${2:?--from requires a value}"; shift 2 ;;
            --config)  config="${2:?--config requires a value}"; shift 2 ;;
            --db)      db="${2:?--db requires a value}"; shift 2 ;;
            --dry-run) dry_run=true; shift ;;
            *) echo "error: unknown restore option: $1" >&2; usage >&2; exit 2 ;;
        esac
    done
    if [ -z "$from" ] || [ -z "$config" ] || [ -z "$db" ]; then
        echo "error: restore requires --from, --config and --db" >&2
        usage >&2
        exit 2
    fi
    [ -d "$from" ] || { echo "error: backup directory not found: $from" >&2; exit 1; }
    # The backup gate runs BEFORE any mutation, so a corrupt backup can never
    # touch live files.
    cmd_verify "$from" || { echo "error: backup verification failed — restore aborted" >&2; exit 1; }
    src_db="$from/famclaw.db"
    src_cfg="$from/config.yaml"
    [ -f "$src_db" ] || { echo "error: backup missing database: $src_db" >&2; exit 1; }
    [ -f "$src_cfg" ] || { echo "error: backup missing config: $src_cfg" >&2; exit 1; }

    if [ "$dry_run" = true ]; then
        echo "dry-run: backup at $from verified OK"
        if [ -f "$db" ]; then
            echo "dry-run: would save $db.pre-restore, then replace $db"
        else
            echo "dry-run: would create $db"
        fi
        echo "dry-run: would remove stale $db-wal / $db-shm"
        if [ -f "$config" ]; then
            echo "dry-run: would save $config.pre-restore, then replace $config"
        else
            echo "dry-run: would create $config"
        fi
        echo "dry-run: no changes made"
        return 0
    fi

    # Stale WAL/SHM sidecars must go only on a real restore: after the swap
    # they would shadow the restored database with pre-restore state.
    rm -f "$db-wal" "$db-shm"
    swap_in "$src_db" "$db"
    swap_in "$src_cfg" "$config"

    echo "Restore complete from $from"
    if [ -f "$db.pre-restore" ]; then echo "  safety copy: $db.pre-restore"; fi
    if [ -f "$config.pre-restore" ]; then echo "  safety copy: $config.pre-restore"; fi
    return 0
}

cmd="${1:-}"
if [ $# -gt 0 ]; then shift; fi
case "$cmd" in
    backup)  cmd_backup "$@" ;;
    verify)  cmd_verify "${1:-}" ;;
    restore) cmd_restore "$@" ;;
    ""|-h|--help|help) usage ;;
    *) echo "error: unknown subcommand: $cmd" >&2; usage >&2; exit 2 ;;
esac