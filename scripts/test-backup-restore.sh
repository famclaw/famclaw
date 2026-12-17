#!/usr/bin/env bash
# scripts/test-backup-restore.sh
#
# Regression tests for scripts/backup-restore.sh (household-data backup &
# restore), following the harness style of scripts/test-update-sh.sh: every
# case runs in its own temp workdir with a RESTRICTED PATH containing a stub
# bin (symlinked real tools + fake sqlite3/sha256sum/shasum implementations
# backed by python3), so no case depends on host tools, needs root, or
# touches anything outside its own `mktemp -d` tree.
#
# What is pinned here:
#   A1  backup happy path: timestamped dir, config.yaml at mode 0600,
#       SHA256SUMS manifest, round-trip restore returns the data.
#   A2  backup fails closed when the snapshot's integrity_check is not "ok"
#       (and discards the incomplete backup directory).
#   A3  backup fails with a clear error when sqlite3 is not on PATH.
#   A4  backup rejects missing --config/--db/--out and unknown options.
#   A5  WAL safety: a source DB with an open WAL (uncheckpointed rows) is
#       fully captured by `.backup`.
#   A6  backup falls back to `shasum -a 256` when sha256sum is absent.
#   A7  same-second timestamp collision: the second backup refuses to
#       overwrite and the first backup survives intact.
#   A7b two backups started concurrently in the same second: the atomic
#       mkdir claim lets exactly one win, and the winner's backup verifies.
#   A8  backup fails closed BEFORE creating anything when neither sha256sum
#       nor shasum is on PATH (no leftover directory).
#   A9  failed config copy discards the half-written backup directory
#       (skipped gracefully when running as root, which bypasses 000 modes).
#   A10 --out path containing an apostrophe: the snapshot destination is a
#       constant relative name inside the claimed directory, so the CLI's
#       dot-command tokenizer cannot mis-route the backup.
#   B1  verify happy path.
#   B2  verify fails on a corrupted (byte-flipped) backed-up DB.
#   B3  verify fails closed on an EMPTY SHA256SUMS (both -c verifiers exit 0
#       on empty stdin, so the manifest must be gated before invoking them).
#   B4  verify fails closed on a MALFORMED SHA256SUMS (no valid 64-hex entry).
#   B5  verify fails when SHA256SUMS or the backup dir is missing.
#   B6  verify fails when the backed-up DB's integrity_check is not "ok"
#       even though checksums pass.
#   B7  verify skips a BSD-style sha256sum that lacks `-c` (probe, not
#       --version) and falls back to shasum -a 256.
#   B8  verify fails on a DB-less backup (sqlite3 would otherwise silently
#       create an empty DB and report integrity "ok").
#   B9  verify fails when SHA256SUMS covers only config.yaml (a truncated
#       manifest must not pass on its single valid entry).
#   C1  restore happy path: targets replaced, stale -wal/-shm removed (with
#       the -wal bytes preserved as .pre-restore), `.pre-restore` safety
#       copies hold the OLD content, modes 0600.
#   C2  restore --dry-run makes NO changes at all (contents, sidecars, and
#       no .pre-restore files created).
#   C3  restore fails closed on a corrupt backup and leaves targets untouched
#       (verification gate runs before any mutation).
#   C4  restore into a fresh location creates files without .pre-restore.
#   C5  failed staging (mktemp unavailable) leaves the live WAL/SHM and DB
#       untouched — sidecars are only removed after safety copies and staged
#       replacements exist.
#   C6  a second restore refuses when .pre-restore safety copies already
#       exist — the first restore's rollback state is never clobbered
#       (fires before any mutation; --dry-run reports the same refusal).
#   C7  when a -wal safety copy was taken, the restore output names both
#       files with the copy-back command — the WAL holds committed
#       transactions the main-file copy alone would drop.
#   C8  a -wal safety copy is taken even when no main DB file exists
#       (orphaned WAL): the bytes are preserved, reported, and the stale
#       sidecars are still removed; the restored DB is valid.
#
# Requires: bash, python3. Run: ./scripts/test-backup-restore.sh
#
# Shellcheck notes: cases only ever touch their own `mktemp -d` trees with
# controlled, space-free filenames, so `ls`-based counting/globbing is safe
# here (SC2010/SC2012 are disabled for that reason).
# shellcheck disable=SC2010,SC2012
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BACKUP_RESTORE="${SCRIPT_DIR}/backup-restore.sh"

if [ ! -f "$BACKUP_RESTORE" ]; then
  echo "FAIL: backup-restore.sh not found at $BACKUP_RESTORE" >&2
  exit 1
fi
REAL_PY="$(command -v python3 || true)"
if [ -z "$REAL_PY" ]; then
  echo "FAIL: python3 is required (stubs delegate to it)" >&2
  exit 1
fi

# --- test helpers -----------------------------------------------------------
pass=0
fail=0
ok()    { printf '  \033[32m✓\033[0m %s\n' "$1"; pass=$((pass + 1)); }
bad()   { printf '  \033[31m✗\033[0m %s\n' "$1" >&2; fail=$((fail + 1)); }
assert_eq()          { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', want '$3')"; fi; }
assert_zero()        { if [ "$2" -eq 0 ]; then ok "$1"; else bad "$1 (expected 0, got $2)"; fi; }
assert_nonzero()     { if [ "$2" -ne 0 ]; then ok "$1"; else bad "$1 (expected non-zero, got $2)"; fi; }

# POSIX-portable file mode ("600" on both GNU stat and BSD stat).
file_mode() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }

# Build a restricted-PATH bin dir: symlinks to the real tools the script
# under test needs, so stubs shadow only the names a case asks for. Cases
# add sqlite3/sha256sum/shasum stubs explicitly — nothing is inherited from
# the host PATH, so the suite is deterministic on Linux and macOS alike.
make_bindir() { # $1 = workdir → echoes bin dir
  local bin="$1/bin" t p
  mkdir -p "$bin"
  for t in bash python3 date mkdir cp rm mv chmod cat tr wc dirname basename mktemp grep; do
    if p=$(command -v "$t" 2>/dev/null); then ln -sf "$p" "$bin/$t"; fi
  done
  printf '%s' "$bin"
}

# Fake `sqlite3` CLI (subset): `.backup <dest>` uses the python sqlite3
# backup API (the same online/WAL-safe mechanism the real CLI uses);
# anything else is executed as SQL. Behavior knobs via env:
#   FAKE_SQLITE_BACKUP_FAIL=1  → .backup fails
#   FAKE_SQLITE_INTEGRITY=<x>  → integrity_check prints <x> instead of "ok"
write_sqlite_stub() { # $1 = bindir
  cat > "$1/sqlite_stub.py" <<'PY'
import os, sqlite3, sys

def cli_args(s):
    # Emulate the sqlite3 CLI dot-command tokenizer: whitespace separates
    # args, '...' sections are literal, and adjacent sections concatenate
    # into one arg — so an apostrophe inside a single-quoted path ends the
    # literal early. That is the real CLI's failure mode; A10 pins it.
    args, cur, have, i, n = [], [], False, 0, len(s)
    while i < n:
        c = s[i]
        if c.isspace():
            if have:
                args.append("".join(cur))
                cur, have = [], False
            i += 1
        elif c == "'":
            i += 1
            start = i
            while i < n and s[i] != "'":
                i += 1
            cur.append(s[start:i])
            have = True
            i += 1  # skip the closing quote if present
        else:
            cur.append(c)
            have = True
            i += 1
    if have:
        args.append("".join(cur))
    return args

db, op = sys.argv[1], sys.argv[2]
if op.startswith(".backup"):
    if os.environ.get("FAKE_SQLITE_BACKUP_FAIL") == "1":
        sys.stderr.write("stub: backup refused\n")
        sys.exit(1)
    args = cli_args(op[len(".backup"):].strip())
    if not args:
        sys.stderr.write("stub: .backup requires a destination\n")
        sys.exit(1)
    src = sqlite3.connect(db)
    try:
        dst = sqlite3.connect(args[0])
    except sqlite3.Error as e:
        sys.stderr.write("stub: %s\n" % e)
        src.close()
        sys.exit(1)
    src.backup(dst)
    dst.close()
    src.close()
    sys.exit(0)
con = sqlite3.connect(db)
try:
    if op.upper().startswith("PRAGMA INTEGRITY_CHECK"):
        forced = os.environ.get("FAKE_SQLITE_INTEGRITY")
        if forced is not None:
            print(forced)
            sys.exit(0)
    cur = con.execute(op)
    for row in cur.fetchall():
        print(row[0] if len(row) == 1 else str(row))
finally:
    con.close()
PY
  cat > "$1/sqlite3" <<'SH'
#!/usr/bin/env bash
exec python3 "$(dirname "${BASH_SOURCE[0]}")/sqlite_stub.py" "$@"
SH
  chmod +x "$1/sqlite3"
}

# Working coreutils-style `sha256sum` stub: generation and `-c` verification
# with the standard "<hash>  <name>" format.
write_sha256sum_stub() { # $1 = bindir
  cat > "$1/sha256sum_stub.py" <<'PY'
import hashlib, sys
def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()
args = sys.argv[1:]
if "-c" in args:
    args.remove("-c")
    okflag = True
    for line in sys.stdin.read().splitlines():
        if not line.strip():
            continue
        parts = line.split("  ", 1)
        if len(parts) != 2:
            okflag = False
            continue
        want, name = parts
        try:
            got = digest(name)
        except OSError:
            print("%s: FAILED open or read" % name)
            okflag = False
            continue
        if got == want:
            print("%s: OK" % name)
        else:
            print("%s: FAILED" % name)
            okflag = False
    sys.exit(0 if okflag else 1)
for f in args:
    if f == "--version":
        print("sha256sum (stub) 1.0")
        continue
    print("%s  %s" % (digest(f), f))
PY
  cat > "$1/sha256sum" <<'SH'
#!/usr/bin/env bash
exec python3 "$(dirname "${BASH_SOURCE[0]}")/sha256sum_stub.py" "$@"
SH
  chmod +x "$1/sha256sum"
}

# Fake `shasum` (perl-compatible subset): `-a 256` generation and `-c`
# verification, same manifest format. Used to exercise the macOS fallback.
write_shasum_stub() { # $1 = bindir
  cat > "$1/shasum_stub.py" <<'PY'
import hashlib, sys
args = sys.argv[1:]
check = False
files = []
i = 0
while i < len(args):
    a = args[i]
    if a == "-a":
        i += 1
    elif a == "-c":
        check = True
    elif not a.startswith("-"):
        files.append(a)
    i += 1

def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()

if check:
    okflag = True
    for line in sys.stdin.read().splitlines():
        if not line.strip():
            continue
        parts = line.split("  ", 1)
        if len(parts) != 2:
            okflag = False
            continue
        want, name = parts
        try:
            got = digest(name)
        except OSError:
            print("%s: FAILED open or read" % name)
            okflag = False
            continue
        if got == want:
            print("%s: OK" % name)
        else:
            print("%s: FAILED" % name)
            okflag = False
    sys.exit(0 if okflag else 1)
for f in files:
    print("%s  %s" % (digest(f), f))
PY
  cat > "$1/shasum" <<'SH'
#!/usr/bin/env bash
exec python3 "$(dirname "${BASH_SOURCE[0]}")/shasum_stub.py" "$@"
SH
  chmod +x "$1/shasum"
}

# BSD-style sha256sum that lacks `-c` (prints usage, exits 1) — the macOS
# defect-1 shape from scripts/update.sh history.
write_broken_sha256sum_stub() { # $1 = bindir
  cat > "$1/sha256sum" <<'SH'
#!/usr/bin/env bash
echo "Usage: sha256sum [FILE]..." >&2
exit 1
SH
  chmod +x "$1/sha256sum"
}

# Create a seeded famclaw-shaped DB.
mk_db() { # $1 = path
  python3 - "$1" <<'PY'
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
con.execute("CREATE TABLE members(name TEXT)")
con.execute("INSERT INTO members VALUES ('alice'), ('bob')")
con.commit()
con.close()
PY
}

db_count() { # $1 = path → row count of members
  python3 -c 'import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM members").fetchone()[0])' "$1"
}

# Run the script under test inside a case's restricted PATH.
run_br() { # $1 = bindir; rest = args; env prefixes pass through
  local bin="$1"; shift
  PATH="$bin" bash "$BACKUP_RESTORE" "$@"
}

echo "backup-restore.sh test suite"

# ── Group A: backup ──────────────────────────────────────────────────────────
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
BIN=$(make_bindir "$W")
write_sqlite_stub "$BIN"
write_sha256sum_stub "$BIN"
CFG="$W/config.yaml"; DB="$W/famclaw.db"
printf 'llm:\n  model: test\n' > "$CFG"; mk_db "$DB"

# A1 — happy path
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out" 2>&1) || rc=$?
assert_zero "A1 backup exits 0" "$rc"
B1=$(ls -d "$W/out"/famclaw-backup-* 2>/dev/null | head -1 || true)
assert_eq "A1 exactly one timestamped backup dir created" "$(ls -d "$W/out"/famclaw-backup-* 2>/dev/null | wc -l | tr -d ' ')" "1"
if [ -n "$B1" ]; then
  assert_eq "A1 config.yaml mode is 600" "$(file_mode "$B1/config.yaml")" "600"
  assert_eq "A1 manifest has 2 entries" "$(wc -l < "$B1/SHA256SUMS" | tr -d ' ')" "2"
  rc=0; run_br "$BIN" verify "$B1" >/dev/null 2>&1 || rc=$?
  assert_zero "A1 verify passes on fresh backup" "$rc"
  rc=0
  run_br "$BIN" restore --from "$B1" --config "$W/r-restore-cfg.yaml" --db "$W/r-restore.db" >/dev/null 2>&1 || rc=$?
  assert_zero "A1 round-trip restore exits 0" "$rc"
  assert_eq "A1 restored DB has original rows" "$(db_count "$W/r-restore.db")" "2"
else
  bad "A1 backup dir missing under $W/out"
fi

# A2 — integrity_check not "ok" → fail closed, no leftover backup dir
rc=0
FAKE_SQLITE_INTEGRITY="malformed" run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out2" >/dev/null 2>&1 || rc=$?
assert_nonzero "A2 backup fails closed on bad integrity_check" "$rc"
assert_eq "A2 incomplete backup dir discarded" "$(ls "$W/out2" 2>/dev/null | wc -l | tr -d ' ')" "0"

# A2b — .backup itself failing → fail closed
rc=0
FAKE_SQLITE_BACKUP_FAIL=1 run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out2b" >/dev/null 2>&1 || rc=$?
assert_nonzero "A2b backup fails when .backup fails" "$rc"
assert_eq "A2b incomplete backup dir discarded" "$(ls "$W/out2b" 2>/dev/null | wc -l | tr -d ' ')" "0"

# A3 — sqlite3 not on PATH
mv "$BIN/sqlite3" "$W/sqlite3.hidden"
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out3" 2>&1) || rc=$?
assert_nonzero "A3 backup fails without sqlite3" "$rc"
if printf '%s' "$out" | grep -q "sqlite3"; then ok "A3 error names sqlite3"; else bad "A3 error names sqlite3"; fi
mv "$W/sqlite3.hidden" "$BIN/sqlite3"

# A4 — usage errors
rc=0; run_br "$BIN" backup --config "$CFG" >/dev/null 2>&1 || rc=$?
assert_eq "A4 missing --db/--out is a usage error (rc=2)" "$rc" "2"
rc=0; run_br "$BIN" frobnicate >/dev/null 2>&1 || rc=$?
assert_eq "A4 unknown subcommand is a usage error (rc=2)" "$rc" "2"
rc=0
run_br "$BIN" backup --config "$W/nope.yaml" --db "$DB" --out "$W/out4" >/dev/null 2>&1 || rc=$?
assert_nonzero "A4 missing config file fails" "$rc"

# A5 — WAL safety: rows committed to an open WAL are captured by .backup
WALD="$W/wal"; mkdir -p "$WALD"
mk_db "$WALD/live.db"
python3 -c "
import sqlite3, time, sys
con = sqlite3.connect(sys.argv[1], isolation_level=None)
con.execute('PRAGMA journal_mode=WAL')
con.execute(\"INSERT INTO members VALUES ('carol')\")
time.sleep(20)
" "$WALD/live.db" &
HOLDER=$!
sleep 1
rc=0
run_br "$BIN" backup --config "$CFG" --db "$WALD/live.db" --out "$WALD/out" >/dev/null 2>&1 || rc=$?
assert_zero "A5 backup with open WAL exits 0" "$rc"
kill $HOLDER 2>/dev/null || true; wait $HOLDER 2>/dev/null || true
WKB=$(ls -d "$WALD/out"/famclaw-backup-* 2>/dev/null | head -1 || true)
if [ -n "$WKB" ]; then
  assert_eq "A5 uncheckpointed WAL rows captured in backup" "$(db_count "$WKB/famclaw.db")" "3"
else
  bad "A5 backup dir missing under $WALD/out"
fi

# A6 — shasum fallback when sha256sum is absent (the macOS default shape)
rm -f "$BIN/sha256sum"
write_shasum_stub "$BIN"
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out6" 2>&1) || rc=$?
assert_zero "A6 backup via shasum fallback exits 0" "$rc"
B6=$(ls -d "$W/out6"/famclaw-backup-* 2>/dev/null | head -1 || true)
rc=0; run_br "$BIN" verify "${B6:-/nonexistent}" >/dev/null 2>&1 || rc=$?
assert_zero "A6 verify via shasum fallback exits 0" "$rc"
# canonical BIN again: working sha256sum + shasum + sqlite3
write_sha256sum_stub "$BIN"

# A7 — same-second collision: second backup refuses, first survives
rm "$BIN/date"
cat > "$BIN/date" <<'SH'
#!/usr/bin/env bash
echo "20261217-000000"
SH
chmod +x "$BIN/date"
rc=0
run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out7" >/dev/null 2>&1 || rc=$?
assert_zero "A7 first backup (fixed clock) exits 0" "$rc"
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out7" 2>&1) || rc=$?
assert_nonzero "A7 colliding second backup fails" "$rc"
if printf '%s' "$out" | grep -qi "already exists"; then ok "A7 collision error explains itself"; else bad "A7 collision error explains itself"; fi
assert_eq "A7 exactly one backup dir remains" "$(ls -d "$W/out7"/famclaw-backup-* 2>/dev/null | wc -l | tr -d ' ')" "1"
B7=$(ls -d "$W/out7"/famclaw-backup-* 2>/dev/null | head -1 || true)
rc=0; run_br "$BIN" verify "${B7:-/nonexistent}" >/dev/null 2>&1 || rc=$?
assert_zero "A7 first backup still verifies" "$rc"
ln -sf "$(command -v date)" "$BIN/date"

# A7b — two backups started concurrently in the SAME second: the plain-mkdir
# claim is atomic, so exactly one run wins; the loser exits non-zero without
# writing (or removing) anything in the winner's directory.
rm "$BIN/date"
cat > "$BIN/date" <<'SH'
#!/usr/bin/env bash
echo "20261217-000001"
SH
chmod +x "$BIN/date"
rc1=0; rc2=0
run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out7b" >/dev/null 2>&1 & p1=$!
run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out7b" >/dev/null 2>&1 & p2=$!
wait "$p1" || rc1=$?
wait "$p2" || rc2=$?
wins=$(( (rc1 == 0) + (rc2 == 0) ))
assert_eq "A7b exactly one concurrent backup wins" "$wins" "1"
assert_eq "A7b exactly one backup dir remains" "$(ls -d "$W/out7b"/famclaw-backup-* 2>/dev/null | wc -l | tr -d ' ')" "1"
B7B=$(ls -d "$W/out7b"/famclaw-backup-* 2>/dev/null | head -1 || true)
rc=0; run_br "$BIN" verify "${B7B:-/nonexistent}" >/dev/null 2>&1 || rc=$?
assert_zero "A7b winning backup verifies intact" "$rc"
ln -sf "$(command -v date)" "$BIN/date"

# A8 — no checksum tool on PATH: fail before creating anything
mv "$BIN/sha256sum" "$W/sha256sum.hidden"
mv "$BIN/shasum" "$W/shasum.hidden"
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out8" 2>&1) || rc=$?
assert_nonzero "A8 backup fails without any checksum tool" "$rc"
if printf '%s' "$out" | grep -qi "checksum"; then ok "A8 error names the missing checksum tool"; else bad "A8 error names the missing checksum tool"; fi
assert_eq "A8 nothing created without a checksum tool" "$(ls "$W/out8" 2>/dev/null | wc -l | tr -d ' ')" "0"
mv "$W/sha256sum.hidden" "$BIN/sha256sum"
mv "$W/shasum.hidden" "$BIN/shasum"

# A9 — failed config copy discards the half-written backup (root bypasses
# 000 modes, so the case is skipped there rather than false-failing)
if [ "$(id -u)" -ne 0 ]; then
  chmod 000 "$CFG"
  rc=0
  out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/out9" 2>&1) || rc=$?
  chmod 644 "$CFG"
  assert_nonzero "A9 backup fails when config copy fails" "$rc"
  if printf '%s' "$out" | grep -qi "discarded"; then ok "A9 error explains the discard"; else bad "A9 error explains the discard"; fi
  assert_eq "A9 half-written backup discarded" "$(ls "$W/out9" 2>/dev/null | wc -l | tr -d ' ')" "0"
else
  echo "  (skipped) A9 config-copy failure case — running as root"
fi

# A10 — --out path containing an apostrophe. The old code embedded the
# destination inside the .backup dot-command's quoted SQL string; the sqlite3
# CLI tokenizer ends the literal at the first apostrophe (and concatenates
# adjacent fragments), so the backup would be silently mis-routed. The
# snapshot must use a constant relative destination inside the claimed dir.
rc=0
out=$(run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$W/O'Brien/backups" 2>&1) || rc=$?
assert_zero "A10 backup into apostrophe out-path exits 0" "$rc"
B10=$(ls -d "$W/O'Brien"/backups/famclaw-backup-* 2>/dev/null | head -1 || true)
if [ -n "$B10" ]; then
  rc=0; run_br "$BIN" verify "$B10" >/dev/null 2>&1 || rc=$?
  assert_zero "A10 verify passes on apostrophe-path backup" "$rc"
else
  bad "A10 backup dir missing under apostrophe out-path"
fi

# ── Group B: verify ──────────────────────────────────────────────────────────
rc=0; run_br "$BIN" verify "${B6:-/nonexistent}" >/dev/null 2>&1 || rc=$?
assert_zero "B1 verify exits 0 on good backup" "$rc"

B2D=${B6:-/nonexistent}
cp "$B2D/famclaw.db" "$W/b2.db.good"
printf 'CORRUPTED' >> "$B2D/famclaw.db"
rc=0; run_br "$BIN" verify "$B2D" >/dev/null 2>&1 || rc=$?
assert_nonzero "B2 verify fails on corrupted DB bytes" "$rc"
cp "$W/b2.db.good" "$B2D/famclaw.db"

B3D="$W/b3"; mkdir -p "$B3D"
cp "$B2D/famclaw.db" "$B2D/config.yaml" "$B2D/SHA256SUMS" "$B3D/"
: > "$B3D/SHA256SUMS"
rc=0
out=$(run_br "$BIN" verify "$B3D" 2>&1) || rc=$?
assert_nonzero "B3 verify exits non-zero on empty manifest" "$rc"
if printf '%s' "$out" | grep -qi "empty"; then ok "B3 error explains empty manifest"; else bad "B3 error explains empty manifest"; fi

B4D="$W/b4"; mkdir -p "$B4D"
cp "$B2D/famclaw.db" "$B2D/config.yaml" "$B2D/SHA256SUMS" "$B4D/"
printf 'not a checksum line\njust garbage\n' > "$B4D/SHA256SUMS"
rc=0
out=$(run_br "$BIN" verify "$B4D" 2>&1) || rc=$?
assert_nonzero "B4 verify exits non-zero on malformed manifest" "$rc"
if printf '%s' "$out" | grep -qiE "malformed|no valid"; then ok "B4 error explains malformed manifest"; else bad "B4 error explains malformed manifest"; fi

B5D="$W/b5"; mkdir -p "$B5D"
cp "$B2D/famclaw.db" "$B2D/config.yaml" "$B2D/SHA256SUMS" "$B5D/"
rm -f "$B5D/SHA256SUMS"
rc=0; run_br "$BIN" verify "$B5D" >/dev/null 2>&1 || rc=$?
assert_nonzero "B5 verify fails without SHA256SUMS" "$rc"
rc=0; run_br "$BIN" verify "$W/does-not-exist" >/dev/null 2>&1 || rc=$?
assert_nonzero "B5 verify fails on missing backup dir" "$rc"

# B6 — checksums OK but integrity_check reports failure
B6D="$W/b6"; mkdir -p "$B6D"
cp "$B2D/famclaw.db" "$B2D/config.yaml" "$B2D/SHA256SUMS" "$B6D/"
rc=0
FAKE_SQLITE_INTEGRITY="database disk image is malformed" run_br "$BIN" verify "$B6D" >/dev/null 2>&1 || rc=$?
assert_nonzero "B6 verify fails when integrity_check is not ok" "$rc"

# B7 — BSD-style sha256sum without -c must be skipped in favour of shasum
write_broken_sha256sum_stub "$BIN"
rc=0; run_br "$BIN" verify "$B6D" >/dev/null 2>&1 || rc=$?
assert_zero "B7 verify works past a sha256sum lacking -c" "$rc"
write_sha256sum_stub "$BIN"

# B8 — DB-less backup must NOT verify OK: sqlite3 silently creates an empty
# DB for a missing path, so the file must be checked before integrity_check.
B8D="$W/b8"; mkdir -p "$B8D"
cp "$B2D/config.yaml" "$B2D/SHA256SUMS" "$B8D/"
rc=0
out=$(run_br "$BIN" verify "$B8D" 2>&1) || rc=$?
assert_nonzero "B8 verify fails on backup missing famclaw.db" "$rc"
if printf '%s' "$out" | grep -qi "missing"; then ok "B8 error explains the missing DB"; else bad "B8 error explains the missing DB"; fi

# B9 — manifest that covers only config.yaml must not pass: the ≥1-entry
# check alone would accept a truncated SHA256SUMS.
B9D="$W/b9"; mkdir -p "$B9D"
cp "$B2D/famclaw.db" "$B2D/config.yaml" "$B9D/"
( cd "$B9D" && "$BIN/sha256sum" config.yaml ) > "$B9D/SHA256SUMS"
rc=0
out=$(run_br "$BIN" verify "$B9D" 2>&1) || rc=$?
assert_nonzero "B9 verify fails when manifest omits famclaw.db" "$rc"
if printf '%s' "$out" | grep -qi "no entry"; then ok "B9 error explains uncovered manifest"; else bad "B9 error explains uncovered manifest"; fi

# ── Group C: restore ─────────────────────────────────────────────────────────
SRC="$W/src"; mkdir -p "$SRC"
rc=0; run_br "$BIN" backup --config "$CFG" --db "$DB" --out "$SRC" >/dev/null 2>&1 || rc=$?
assert_zero "C0 setup backup exits 0" "$rc"
SB=$(ls -d "$SRC"/famclaw-backup-* 2>/dev/null | head -1 || true)

# C1 — happy path with pre-existing targets and stale sidecars
RT="$W/rt"; mkdir -p "$RT"
printf 'OLD-CONFIG\n' > "$RT/config.yaml"
mk_db "$RT/famclaw.db"
printf 'STALE-WAL' > "$RT/famclaw.db-wal"
printf 'STALE-SHM' > "$RT/famclaw.db-shm"
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$RT/config.yaml" --db "$RT/famclaw.db" 2>&1) || rc=$?
assert_zero "C1 restore exits 0" "$rc"
assert_eq "C1 config replaced from backup" "$(cat "$RT/config.yaml")" "$(cat "$CFG")"
assert_eq "C1 restored DB readable (2 rows)" "$(db_count "$RT/famclaw.db")" "2"
assert_eq "C1 old config kept as .pre-restore" "$(cat "$RT/config.yaml.pre-restore")" "OLD-CONFIG"
assert_eq "C1 old DB kept as .pre-restore" "$(db_count "$RT/famclaw.db.pre-restore")" "2"
assert_eq "C1 stale -wal removed" "$([ -f "$RT/famclaw.db-wal" ] && echo yes || echo no)" "no"
assert_eq "C1 stale -shm removed" "$([ -f "$RT/famclaw.db-shm" ] && echo yes || echo no)" "no"
assert_eq "C1 -wal bytes preserved as .pre-restore" "$(cat "$RT/famclaw.db-wal.pre-restore" 2>/dev/null || echo missing)" "STALE-WAL"
assert_eq "C1 restored files are 0600" "$(file_mode "$RT/famclaw.db")$(file_mode "$RT/config.yaml")" "600600"

# C2 — dry-run makes no changes
DT="$W/dry"; mkdir -p "$DT"
printf 'DRY-CONFIG\n' > "$DT/config.yaml"
mk_db "$DT/famclaw.db"
printf 'STALE' > "$DT/famclaw.db-wal"
before=$(cat "$DT/config.yaml"; ls "$DT" | sort)
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$DT/config.yaml" --db "$DT/famclaw.db" --dry-run 2>&1) || rc=$?
assert_zero "C2 dry-run exits 0" "$rc"
if printf '%s' "$out" | grep -q "dry-run"; then ok "C2 dry-run announces intent"; else bad "C2 dry-run announces intent"; fi
after=$(cat "$DT/config.yaml"; ls "$DT" | sort)
assert_eq "C2 dry-run left everything untouched" "$after" "$before"
assert_eq "C2 dry-run created no .pre-restore" "$(ls "$DT" | grep -c pre-restore || true)" "0"

# C3 — corrupt backup fails closed before any mutation
CB="$W/corrupt"; cp -r "${SB:-/nonexistent}" "$CB" 2>/dev/null || true
printf 'CORRUPT' >> "$CB/famclaw.db"
CT="$W/ct"; mkdir -p "$CT"
printf 'KEEP-ME\n' > "$CT/config.yaml"
mk_db "$CT/famclaw.db"
rc=0
run_br "$BIN" restore --from "$CB" --config "$CT/config.yaml" --db "$CT/famclaw.db" >/dev/null 2>&1 || rc=$?
assert_nonzero "C3 restore fails on corrupt backup" "$rc"
assert_eq "C3 config untouched" "$(cat "$CT/config.yaml")" "KEEP-ME"
assert_eq "C3 no .pre-restore on failed restore" "$(ls "$CT" | grep -c pre-restore || true)" "0"

# C4 — fresh location: files created, no .pre-restore
NT="$W/fresh"
rc=0
run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$NT/config.yaml" --db "$NT/famclaw.db" >/dev/null 2>&1 || rc=$?
assert_zero "C4 restore into fresh location exits 0" "$rc"
assert_eq "C4 fresh config created" "$(cat "$NT/config.yaml")" "$(cat "$CFG")"
assert_eq "C4 no .pre-restore files" "$(ls "$NT" | grep -c pre-restore || true)" "0"

# C5 — staging failure (mktemp unavailable) must not destroy live data:
# sidecars are removed only AFTER safety copies exist and replacements are
# staged, so a failed mktemp leaves everything as it was.
rm "$BIN/mktemp"
cat > "$BIN/mktemp" <<'SH'
#!/usr/bin/env bash
echo "stub: mktemp unavailable" >&2
exit 1
SH
chmod +x "$BIN/mktemp"
CT5="$W/ct5"; mkdir -p "$CT5"
printf 'KEEP-ME\n' > "$CT5/config.yaml"
mk_db "$CT5/famclaw.db"
printf 'LIVE-WAL' > "$CT5/famclaw.db-wal"
printf 'LIVE-SHM' > "$CT5/famclaw.db-shm"
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$CT5/config.yaml" --db "$CT5/famclaw.db" 2>&1) || rc=$?
ln -sf "$(command -v mktemp)" "$BIN/mktemp"
assert_nonzero "C5 restore fails when staging is impossible" "$rc"
assert_eq "C5 live -wal untouched" "$(cat "$CT5/famclaw.db-wal" 2>/dev/null || echo missing)" "LIVE-WAL"
assert_eq "C5 live -shm untouched" "$([ -f "$CT5/famclaw.db-shm" ] && echo yes || echo no)" "yes"
assert_eq "C5 live DB untouched" "$(db_count "$CT5/famclaw.db")" "2"
assert_eq "C5 config untouched" "$(cat "$CT5/config.yaml")" "KEEP-ME"
assert_eq "C5 safety copies taken before staging" "$([ -f "$CT5/famclaw.db.pre-restore" ] && echo yes || echo no)" "yes"
assert_eq "C5 no leftover staging files" "$(ls -A "$CT5" | grep -c "famclaw-restore" || true)" "0"

# C6 — a second restore must refuse to clobber the first restore's safety
# copies: they are the only rollback to the pre-first-restore state. The
# refusal fires before ANY mutation, and --dry-run reports the same gate.
CT6="$W/ct6"; mkdir -p "$CT6"
printf 'LIVE-CONFIG\n' > "$CT6/config.yaml"
mk_db "$CT6/famclaw.db"
printf 'FIRST-SAFETY\n' > "$CT6/config.yaml.pre-restore"
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$CT6/config.yaml" --db "$CT6/famclaw.db" 2>&1) || rc=$?
assert_nonzero "C6 restore refuses when a safety copy exists" "$rc"
if printf '%s' "$out" | grep -qi "already exists"; then ok "C6 error names the existing safety copy"; else bad "C6 error names the existing safety copy"; fi
assert_eq "C6 first safety copy untouched" "$(cat "$CT6/config.yaml.pre-restore")" "FIRST-SAFETY"
assert_eq "C6 live config untouched" "$(cat "$CT6/config.yaml")" "LIVE-CONFIG"
assert_eq "C6 live DB untouched" "$(db_count "$CT6/famclaw.db")" "2"
rc=0
run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$CT6/config.yaml" --db "$CT6/famclaw.db" --dry-run >/dev/null 2>&1 || rc=$?
assert_nonzero "C6 dry-run reports the same refusal" "$rc"
assert_eq "C6 no staging leftovers" "$(ls -A "$CT6" | grep -c "famclaw-restore" || true)" "0"

# C7 — when a -wal safety copy was taken, the restore output must name both
# files in an explicit rollback instruction: copying the main DB back alone
# would silently drop transactions still living in the WAL.
CT7="$W/ct7"; mkdir -p "$CT7"
printf 'LIVE-CONFIG\n' > "$CT7/config.yaml"
mk_db "$CT7/famclaw.db"
printf 'WAL-BYTES\n' > "$CT7/famclaw.db-wal"
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$CT7/config.yaml" --db "$CT7/famclaw.db" 2>&1) || rc=$?
assert_zero "C7 restore with a WAL safety copy exits 0" "$rc"
if printf '%s' "$out" | grep -q "rollback"; then ok "C7 output announces the rollback"; else bad "C7 output announces the rollback"; fi
if printf '%s' "$out" | grep -qF "$CT7/famclaw.db-wal.pre-restore"; then ok "C7 instruction names the -wal safety copy"; else bad "C7 instruction names the -wal safety copy"; fi
if printf '%s' "$out" | grep -qF "cp -p '$CT7/famclaw.db.pre-restore' '$CT7/famclaw.db'"; then ok "C7 instruction gives the copy-back command"; else bad "C7 instruction gives the copy-back command"; fi

# C8 — a -wal safety copy is taken even when no main DB file exists
# (orphaned WAL from an operator delete/rename or a prior failed operation):
# the bytes must be preserved and reported, the stale sidecars still removed,
# and the restored database must be valid.
CT8="$W/ct8"; mkdir -p "$CT8"
printf 'LIVE-CONFIG\n' > "$CT8/config.yaml"
printf 'ORPHAN-WAL\n' > "$CT8/famclaw.db-wal"
printf 'ORPHAN-SHM\n' > "$CT8/famclaw.db-shm"
rc=0
out=$(run_br "$BIN" restore --from "${SB:-/nonexistent}" --config "$CT8/config.yaml" --db "$CT8/famclaw.db" 2>&1) || rc=$?
assert_zero "C8 restore with orphaned WAL exits 0" "$rc"
assert_eq "C8 orphaned WAL bytes preserved" "$(cat "$CT8/famclaw.db-wal.pre-restore" 2>/dev/null || echo missing)" "ORPHAN-WAL"
if printf '%s' "$out" | grep -qF "$CT8/famclaw.db-wal.pre-restore"; then ok "C8 output reports the preserved WAL copy"; else bad "C8 output reports the preserved WAL copy"; fi
assert_eq "C8 stale live -wal removed" "$([ -f "$CT8/famclaw.db-wal" ] && echo yes || echo no)" "no"
assert_eq "C8 stale live -shm removed" "$([ -f "$CT8/famclaw.db-shm" ] && echo yes || echo no)" "no"
assert_eq "C8 restored DB readable (2 rows)" "$(db_count "$CT8/famclaw.db")" "2"

# ── Summary ──────────────────────────────────────────────────────────────────
echo
echo "passed: $pass  failed: $fail"
if [ "$fail" -ne 0 ]; then exit 1; fi
exit 0