#!/usr/bin/env bash
# Table-driven test for check-dependency-paths.sh (Dependabot
# go_module_path_mismatch failure, run 52238760204).
#
# Verifies:
#  - a file referencing a deprecated module path fails the guard
#  - a file using only the current path passes
#  - an empty stdin fails (usage error)
#  - the current repo tree passes the guard (real regression check)
#
# The deprecated literal is built by concatenation (OLD_ORG) so neither this
# test nor the guard contains it verbatim and the repo-tree assertion cannot
# flag its own fixtures.
#
# Run: bash .github/scripts/test-dependency-paths.sh
set -uo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
GUARD="$SCRIPT_DIR/check-dependency-paths.sh"
[ -f "$GUARD" ] || { echo "FAIL guard script not found: $GUARD" >&2; exit 2; }

OLD_PW_ORG="playwright"
OLD_PW_PATH="github.com/${OLD_PW_ORG}-community/playwright-go"
NEW_PW_PATH="github.com/mxschmitt/playwright-go"

fail_count=0
fail() { echo "ASSERT FAIL: $1" >&2; fail_count=$((fail_count + 1)); }

TMPDIR_TEST=$(mktemp -d)
trap 'rm -rf "$TMPDIR_TEST"' EXIT

# expect <want-exit> <description> -- <content> (one fixture file "fixture.go")
expect() {
  local want="$1" desc="$2"; shift 3
  printf '%s\n' "$1" > "$TMPDIR_TEST/fixture.go"
  local out rc
  out=$(printf '%s\n' "$TMPDIR_TEST/fixture.go" | bash "$GUARD" 2>&1); rc=$?
  if [ "$rc" -ne "$want" ]; then
    fail "$desc: expected exit $want, got $rc (output: $out)"
  fi
}

# --- positive cases: deprecated paths must fail ---
expect 1 "old playwright import" \
  -- "package x

import _ \"$OLD_PW_PATH\""

expect 1 "deprecated path in a comment" \
  -- "// TODO: migrate from $OLD_PW_PATH"

# --- negative cases: current path must pass ---
expect 0 "current mxschmitt import" \
  -- "package x

import _ \"$NEW_PW_PATH\""

expect 0 "unrelated import" \
  -- "package x

import _ \"github.com/gorilla/websocket\""

# --- usage error: empty stdin ---
out=$(printf '' | bash "$GUARD" 2>&1); rc=$?
[ "$rc" -eq 2 ] || fail "empty stdin: expected exit 2, got $rc (output: $out)"

# --- real repo regression: the whole tracked tree must pass ---
repo_root=$(cd "$SCRIPT_DIR/../.." && pwd)
out=$( (cd "$repo_root" && git ls-files) | bash "$GUARD" 2>&1); rc=$?
[ "$rc" -eq 0 ] || fail "repo tree: guard failed (output: $out)"

if [ "$fail_count" -gt 0 ]; then
  echo "FAIL: $fail_count assertion(s) failed" >&2
  exit 1
fi
echo "test-dependency-paths: all assertions passed"
