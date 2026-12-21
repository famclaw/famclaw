#!/usr/bin/env bash
# Table-driven test for check-backup-files.sh (issue #516).
#
# Positive patterns must fail the guard; negative patterns must pass. Also
# verifies the guard sees a real tracked backup file via `git ls-files`,
# the same way the CI "Reuse guard" step invokes it.
#
# Run: bash .github/scripts/test-backup-files.sh
set -uo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
GUARD="$SCRIPT_DIR/check-backup-files.sh"
[ -f "$GUARD" ] || { echo "FAIL guard script not found: $GUARD" >&2; exit 2; }

fail_count=0
fail() { echo "ASSERT FAIL: $1" >&2; fail_count=$((fail_count + 1)); }

# expect <want-exit> <description> <path>...
expect() {
  local want="$1" desc="$2"; shift 2
  local out rc
  out=$(printf '%s\n' "$@" | bash "$GUARD" 2>&1); rc=$?
  if [ "$rc" -ne "$want" ]; then
    fail "$desc: expected exit $want, got $rc (output: $out)"
  fi
}

# --- positive patterns: every one must fail ---
expect 1 "plain .bak"            "notes.bak"
expect 1 "dotted .bak suffix"    "notes.bak.1"
expect 1 "dashed .bak suffix"    "notes.bak-20241221"
expect 1 "plain .backup"         "data.backup"
expect 1 "numbered .backup2"     "data.backup2"
expect 1 "dashed .backup-old"    "data.backup-old"
expect 1 ".orig"                 "config.orig"
expect 1 ".old (pre-existing)"   "legacy.old"
expect 1 ".tmp (pre-existing)"   "scratch.tmp"
expect 1 "nested path .bak"      "docs/internal/notes.bak"
expect 1 "multiple offenders"    "a.bak" "b" "c.backup2" "d"

# --- negative patterns: none may fail ---
expect 0 "plain text file"       "notes.txt"
expect 0 "word continues: .bakery" "notes.bakery"
expect 0 "different suffix .bkp" "notes.bkp"
expect 0 "directory named backup" "dir/backup/file.txt"
expect 0 "name contains backup, no dot suffix" "backup_notes.md"
expect 0 "Go source"             "internal/agent/agent.go"
expect 0 "empty input"           ""

# --- multi-offender output must name every file ---
out=$(printf 'a.bak\nb.txt\nc.backup2\n' | bash "$GUARD" 2>&1)
grep -q "a.bak" <<<"$out" || fail "output missing offending path a.bak"
grep -q "c.backup2" <<<"$out" || fail "output missing offending path c.backup2"
grep -q "^b.txt$" <<<"$out" && fail "clean path b.txt wrongly listed"

# --- end-to-end: a real tracked backup file is caught via git ls-files ---
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q
git -C "$tmp" config user.email guard@test.local
git -C "$tmp" config user.name guard
echo ok > "$tmp/clean.txt"
echo junk > "$tmp/leaked.backup2"
git -C "$tmp" add -A
git -C "$tmp" commit -qm fixtures
out=$(cd "$tmp" && git ls-files | bash "$GUARD" 2>&1); rc=$?
[ "$rc" -eq 1 ] || fail "git ls-files end-to-end: expected exit 1, got $rc (output: $out)"
grep -q "leaked.backup2" <<<"$out" || fail "end-to-end output missing leaked.backup2"

# --- end-to-end negative: clean repo passes ---
rm "$tmp/leaked.backup2"
git -C "$tmp" rm -q --cached leaked.backup2 >/dev/null 2>&1 || true
out=$(cd "$tmp" && git ls-files | bash "$GUARD" 2>&1); rc=$?
[ "$rc" -eq 0 ] || fail "clean-repo end-to-end: expected exit 0, got $rc (output: $out)"

if [ "$fail_count" -eq 0 ]; then
  echo "OK - backup-file guard patterns verified (positive, negative, end-to-end)"
  exit 0
fi
echo "FAIL - $fail_count assertion(s) failed" >&2
exit 1