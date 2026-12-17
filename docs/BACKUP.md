# Household Data Backup and Restore

`scripts/backup-restore.sh` is a small, cross-platform (Linux + macOS) tool for
snapshotting and restoring the two files that hold a FamClaw installation's
state: the SQLite database (`famclaw.db`) and `config.yaml`.

For a broader operational runbook (what data matters, archiving, encryption at
rest), see [HOUSEHOLD_BACKUP_PROCEDURE.md](HOUSEHOLD_BACKUP_PROCEDURE.md).

## Requirements

- `sqlite3` CLI on `PATH` (used for the online WAL-safe `.backup` snapshot and
  `PRAGMA integrity_check`)
- A checksum tool: coreutils `sha256sum` is preferred; macOS's bundled
  `shasum -a 256` is used automatically when `sha256sum` is absent or lacks
  `-c` support
- `bash` and `python3` (python3 only for the test suite's stubs)

## Usage

Stop the FamClaw service before backing up or restoring. The `.backup`
snapshot is consistent even while the service runs, but a restore under a live
service would be raced by SQLite.

### Backup

```bash
scripts/backup-restore.sh backup --config config.yaml --db famclaw.db --out ~/backups
```

Creates `~/backups/famclaw-backup-<YYYYmmdd-HHMMSS>/` containing:

| File | Notes |
|---|---|
| `famclaw.db` | Online WAL-safe snapshot (`sqlite3 .backup`), gated on `PRAGMA integrity_check` = `ok`; mode `0600`. A failed or non-ok snapshot is discarded, never left half-written. |
| `config.yaml` | Copy of the config file, mode `0600`. |
| `SHA256SUMS` | Manifest in the standard `<sha256>  <name>` format. |

### Verify

```bash
scripts/backup-restore.sh verify ~/backups/famclaw-backup-20261217-120000
```

Fails closed on: a missing/empty/malformed `SHA256SUMS`, a checksum mismatch,
a missing manifest entry file, or a backed-up database whose
`integrity_check` is not `ok`.

### Restore

```bash
# Preview — makes no changes:
scripts/backup-restore.sh restore --from ~/backups/famclaw-backup-20261217-120000 \
    --config config.yaml --db famclaw.db --dry-run

# Real restore:
scripts/backup-restore.sh restore --from ~/backups/famclaw-backup-20261217-120000 \
    --config config.yaml --db famclaw.db
```

The restore verifies the backup first (a corrupt backup can never touch live
files), then for each target:

1. Saves a safety copy of the existing file as `<target>.pre-restore`
   (e.g. `famclaw.db.pre-restore`), preserving its mode via `cp -p`.
2. Removes stale `-wal`/`-shm` sidecar files of the target database (they
   would otherwise shadow the restored state). Real restore only — never in
   `--dry-run`.
3. Swaps the restored file in via a same-directory temp file + `mv` (an
   atomic rename), and sets mode `0600`.

Restart the FamClaw service after restoring.

## Exit codes

`0` success, `1` operational failure (verification, integrity, I/O),
`2` usage error.

## Tests

```bash
./scripts/test-backup-restore.sh
```

Runs the full suite in isolated temp workdirs with stubbed `sqlite3`,
`sha256sum`, and `shasum` (python3-backed), covering the happy path, WAL
capture, fail-closed verification (empty/malformed manifests, corrupted DB,
non-`ok` integrity), the BSD-`sha256sum`-without-`-c` fallback, dry-run
no-op guarantees, `.pre-restore` safety copies, and stale `-wal`/`-shm`
removal.