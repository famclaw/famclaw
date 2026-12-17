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
#       `PRAGMA integrity_check` on the backed-up database. Fails closed if
#       either artifact is missing on disk or not covered by a manifest
#       entry (sqlite3 would otherwise silently create an empty DB for a
#       missing path and report integrity "ok").
#
#   restore --from <backup-dir> --config <path> --db <path> [--dry-run]
#       Verifies the backup first, then (unless --dry-run): saves safety
#       `.pre-restore` copies of each existing target file (the database's
#       `-wal` bytes are copied whenever they exist — even with no main DB
#       file, so an orphaned WAL's committed transactions are never dropped),
#       stages the restored content in same-directory temp files, and only
#       then removes the stale `-wal`/`-shm` sidecars and swaps the restored
#       files in via atomic `mv` (rename) — so a failure anywhere in the
#       sequence cannot lose live data. Refuses to proceed if `.pre-restore`
#       copies already exist, so a second restore never clobbers the first
#       restore's rollback state. When a `-wal` safety copy was taken, the
#       output names both files: rolling back requires copying the main file
#       AND the `-wal` together (the WAL holds recent committed transactions).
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
    # Resolve the source DB to an absolute path before the snapshot subshell
    # changes cwd into $dest (see below).
    db=$(cd "$(dirname "$db")" && pwd)/$(basename "$db")
    require_cmd sqlite3
    if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
        echo "error: no checksum tool available (checked sha256sum and shasum on PATH)" >&2
        exit 1
    fi
    mkdir -p "$out" || { echo "error: cannot create output directory: $out" >&2; exit 1; }

    ts=$(date +%Y%m%d-%H%M%S)
    dest="$out/famclaw-backup-$ts"
    # Second-resolution timestamps can collide (scheduled + manual run in the
    # same second). Claim the directory with a plain `mkdir` (no -p), which is
    # atomic: exactly one concurrent run wins, and the loser fails cleanly here
    # instead of writing into (or later rm -rf'ing) the winner's backup.
    if ! mkdir "$dest" 2>/dev/null; then
        if [ -e "$dest" ]; then
            echo "error: backup directory already exists: $dest" >&2
            echo "       (a backup for this second is already present — refusing to overwrite)" >&2
        else
            echo "error: cannot create backup directory: $dest" >&2
        fi
        exit 1
    fi

    # Online WAL-safe snapshot: `.backup` reads through the WAL, so a running
    # service does not corrupt the copy. Every failure path below discards
    # $dest so a half-written directory can never be verified or restored
    # later — a backup either is complete or does not exist.
    #
    # The snapshot runs in a subshell cd'd into $dest so the .backup destination
    # is the constant relative name 'famclaw.db': embedding $dest inside the
    # dot-command's quoted SQL string would break (or silently mis-route) when
    # the path contains an apostrophe, because the sqlite3 CLI tokenizer ends
    # the quoted literal at the first unescaped quote. A constant literal has
    # no quoting surface at all.
    if ! (cd "$dest" && sqlite3 "$db" ".backup 'famclaw.db'"); then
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

    if ! cp "$config" "$dest/config.yaml"; then
        rm -rf "$dest"
        echo "error: failed to copy config — discarded incomplete backup" >&2
        exit 1
    fi
    chmod 600 "$dest/config.yaml"

    if ! (cd "$dest" && sha256_gen famclaw.db config.yaml > SHA256SUMS); then
        rm -rf "$dest"
        echo "error: checksum manifest generation failed — discarded incomplete backup" >&2
        exit 1
    fi

    echo "Backup created: $dest"
    echo "  famclaw.db (integrity ok), config.yaml (0600), SHA256SUMS"
}

cmd_verify() {
    local dir="${1:-}" f spec
    if [ -z "$dir" ]; then
        echo "error: verify requires a backup directory" >&2
        usage >&2
        exit 2
    fi
    [ -d "$dir" ] || { echo "error: backup directory not found: $dir" >&2; return 1; }
    # Fail closed on missing artifacts: the sqlite3 CLI silently creates an
    # empty database for a nonexistent path, and integrity_check on that
    # fresh file returns "ok" — so a DB-less backup would otherwise verify
    # as OK. Both artifacts must exist on disk AND be covered by the
    # manifest (a truncated SHA256SUMS can still hold one valid entry).
    for f in "famclaw.db" "config.yaml"; do
        [ -f "$dir/$f" ] || { echo "error: backup missing $f: $dir/$f" >&2; return 1; }
    done
    verify_sums "$dir" || return 1
    for spec in 'famclaw\.db' 'config\.yaml'; do
        if ! grep -qE "^[0-9a-fA-F]{64}  ${spec}$" "$dir/SHA256SUMS"; then
            echo "error: SHA256SUMS has no entry for ${spec//\\./} — refusing to pass an uncovered backup" >&2
            return 1
        fi
    done
    require_cmd sqlite3
    sqlite_ok "$dir/famclaw.db" || return 1
    echo "OK: $dir passed checksum and integrity verification"
}

# Atomic swap helpers live inline in cmd_restore so the sidecar-removal
# ordering stays explicit (safety copies → staging → sidecar removal → mv).
cmd_restore() {
    local from="" config="" db="" dry_run=false src_db src_cfg
    local db_dir cfg_dir tmp_db tmp_cfg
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

    # Safety copies are the ONLY rollback to the state before a previous
    # restore. Refuse to clobber existing .pre-restore files instead of
    # silently overwriting them — the operator moves them aside deliberately.
    # Checked before the dry-run branch (and before any mutation) so the
    # preview and the real run agree.
    local pre
    for pre in "$db.pre-restore" "$db-wal.pre-restore" "$config.pre-restore"; do
        if [ -e "$pre" ]; then
            echo "error: pre-restore safety copy already exists: $pre" >&2
            echo "       (left by a previous restore — move it aside first; refusing to clobber the rollback state)" >&2
            exit 1
        fi
    done

    if [ "$dry_run" = true ]; then
        echo "dry-run: backup at $from verified OK"
        if [ -f "$db" ]; then
            echo "dry-run: would save $db.pre-restore (plus -wal bytes, if any), then replace $db"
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

    # Ordering matters: safety copies must exist — and the replacement content
    # must be staged — BEFORE any sidecar is removed, so a failure anywhere in
    # this sequence (mktemp, disk full, cp error) cannot destroy the live WAL
    # and lose committed transactions. The -wal bytes are preserved alongside
    # the main file so the pre-restore state is never implicitly dropped.
    # Stale sidecars go only then: afterwards they would shadow the restored
    # database with pre-restore state.
    db_dir=$(dirname "$db")
    cfg_dir=$(dirname "$config")
    mkdir -p "$db_dir" "$cfg_dir"

    if [ -f "$db" ]; then
        cp -p "$db" "$db.pre-restore"
    fi
    # The -wal safety copy is taken independently of the main file: an
    # orphaned WAL (DB deleted/renamed by an operator or a prior failed
    # operation) still holds committed transactions, and the sidecar cleanup
    # below must not destroy bytes that have no other copy.
    if [ -f "$db-wal" ]; then
        cp -p "$db-wal" "$db-wal.pre-restore"
    fi
    if [ -f "$config" ]; then
        cp -p "$config" "$config.pre-restore"
    fi

    tmp_db=$(mktemp "$db_dir/.famclaw-restore.XXXXXX")
    # Clean up leftover staging files if anything below fails (including a
    # failed second mktemp); a successful `mv` already consumed them, so the
    # trap is a no-op on the happy path. The `:-` guards matter because the
    # EXIT trap outlives this function: after `return`, the locals are out of
    # scope and `set -u` would otherwise turn cleanup into an unbound-variable
    # error that masks the real exit status.
    trap 'rm -f "${tmp_db:-}"' EXIT
    tmp_cfg=$(mktemp "$cfg_dir/.famclaw-restore.XXXXXX")
    trap 'rm -f "${tmp_db:-}" "${tmp_cfg:-}"' EXIT
    cp "$src_db" "$tmp_db"
    cp "$src_cfg" "$tmp_cfg"

    rm -f "$db-wal" "$db-shm"
    mv -f "$tmp_db" "$db"
    chmod 600 "$db"
    mv -f "$tmp_cfg" "$config"
    chmod 600 "$config"

    echo "Restore complete from $from"
    if [ -f "$db.pre-restore" ]; then echo "  safety copy: $db.pre-restore"; fi
    if [ -f "$config.pre-restore" ]; then echo "  safety copy: $config.pre-restore"; fi
    # The -wal safety copy holds committed transactions that are NOT in
    # $db.pre-restore. Name both files explicitly: copying the main file back
    # alone would silently drop the WAL-resident ones.
    if [ -f "$db.pre-restore" ] && [ -f "$db-wal.pre-restore" ]; then
        echo "  rollback: to undo this restore, copy BOTH safety files back together:"
        echo "    cp -p '$db.pre-restore' '$db' && cp -p '$db-wal.pre-restore' '$db-wal'"
        echo "    (the -wal copy holds committed transactions; restoring the main file alone drops them)"
    elif [ -f "$db-wal.pre-restore" ]; then
        # Orphaned WAL: no main DB existed before this restore, so there is
        # nothing to pair it with — just say where the bytes were preserved.
        echo "  safety copy: $db-wal.pre-restore (pre-restore -wal bytes preserved; no main DB existed before this restore)"
    fi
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