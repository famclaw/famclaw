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

A backup is all-or-nothing: any failure (missing checksum tool, failed copy,
failed manifest generation) discards the half-written directory, so an
incomplete backup can never be verified or restored later. If a directory for
the current second already exists (two backups within the same second), the
new run refuses to start rather than overwriting the earlier one — the claim
is an atomic `mkdir`, so two runs started in the same second can never both
write into the same directory. Retry once the clock moves on.

### Verify

```bash
scripts/backup-restore.sh verify ~/backups/famclaw-backup-20261217-120000
```

Fails closed on: a missing/empty/malformed `SHA256SUMS`, a checksum mismatch,
a missing manifest entry file, a backup missing `famclaw.db` or `config.yaml`
(on disk or in the manifest — the `sqlite3` CLI would otherwise silently
create an empty DB and report integrity `ok`), or a backed-up database whose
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

1. Saves safety copies of the existing files as `<target>.pre-restore`
   (e.g. `famclaw.db.pre-restore`), preserving their modes via `cp -p`. The
   database's `-wal` bytes are preserved alongside (`famclaw.db-wal.pre-restore`)
   whenever they exist — even if no main database file is present, so an
   orphaned WAL's committed transactions are never destroyed — and are never
   implicitly dropped from the pre-restore state.
2. Stages the restored content in same-directory temp files.
3. Only then removes the stale `-wal`/`-shm` sidecar files of the target
   database (they would otherwise shadow the restored state). Real restore
   only — never in `--dry-run`. Because sidecars go last, a failure anywhere
   above (staging, disk full) leaves the live database and its WAL untouched.
4. Swaps the staged files in via atomic `mv` (rename) and sets mode `0600`.

If a `.pre-restore` safety copy from a previous restore already exists, the
restore refuses to proceed rather than clobbering it — that copy is the only
rollback to the state before the previous restore. Move it aside deliberately
before restoring again. (`--dry-run` reports the same refusal.)

**Rolling back:** when the restore saved a `-wal` safety copy
(`famclaw.db-wal.pre-restore`), the pre-restore database's most recent
committed transactions live in that file, not in `famclaw.db.pre-restore`.
Copy the pair together — `famclaw.db.pre-restore` over the database and
`famclaw.db-wal.pre-restore` over its `-wal` (SQLite rebuilds the `-shm`).
Copying the main file alone silently drops the WAL-resident transactions.
The restore prints this instruction with the exact paths whenever a `-wal`
copy was taken. (If no main database existed before the restore — an
orphaned WAL — there is nothing to pair it with; the restore says where the
WAL bytes were preserved instead.)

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
capture, fail-closed verification (empty/malformed manifests, DB-less backups,
uncovered manifests, corrupted DB, non-`ok` integrity), the BSD-`sha256sum`-without-`-c`
fallback, same-second collision refusal (including two concurrent runs, where
exactly one must win), backups into out-paths containing apostrophes,
discarded half-written backups, dry-run no-op guarantees, `.pre-restore`
safety copies (including `-wal` bytes), refusal to clobber an existing
safety copy on a second restore, the rollback instruction naming both
safety files when a `-wal` copy is taken, stale `-wal`/`-shm` removal, and
live-data preservation when restore staging fails.