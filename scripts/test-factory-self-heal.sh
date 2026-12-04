#!/usr/bin/env bash
# scripts/test-factory-self-heal.sh
#
# Unit tests for the *pure decision functions* in scripts/factory-self-heal.sh.
# These are the correctness-critical bits of the factory self-heal: they decide,
# from a bounded set of observed board facts, whether a recovery action is safe
# to take. The board-reading/acting wrappers are thin and exercised live during
# the first dry run; the decisions are tested here, offline, no creds needed.
#
# The harness sources factory-self-heal.sh (its main() is guarded by the
# BASH_SOURCE check, so nothing runs against the board here).
#
# Run: ./scripts/test-factory-self-heal.sh   (Requires: bash, jq)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SOURCE_UNDER_TEST="${SCRIPT_DIR}/factory-self-heal.sh"

if [[ ! -f "$SOURCE_UNDER_TEST" ]]; then
  echo "FAIL: factory-self-heal.sh not found at $SOURCE_UNDER_TEST" >&2
  exit 1
fi

# shellcheck source=scripts/factory-self-heal.sh
source "$SOURCE_UNDER_TEST"

pass=0
fail=0
ok()  { printf '  \033[32m✓\033[0m %s\n' "$1"; pass=$((pass + 1)); }
bad() { printf '  \033[31m✗\033[0m %s\n' "$1" >&2; fail=$((fail + 1)); }
assert_eq() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', want '$3')"; fi; }
assert_contains() { # $1 desc, $2 file, $3 fixed pattern
  if grep -qF -- "$3" "$2" 2>/dev/null; then ok "$1"; else bad "$1 (missing '$3' in $2)"; fi
}

# Fix the thresholds so expectations are explicit & independent of env.
SELF_HEAL_SESSION_DEAD_MIN=15
SELF_HEAL_RECOVERY_COOLDOWN_MIN=30

echo "decide_error_recovery:"
# eligible: error + timed_out + dead >=15min + cooldown elapsed
assert_eq "recovers a dead timed-out error agent" \
  "$(decide_error_recovery error timed_out 20 40)" "reset-and-wake"
# not in error status
assert_eq "skips non-error agent" \
  "$(decide_error_recovery idle timed_out 20 40)" "skip:not-error"
# not a timeout
assert_eq "skips error agent whose last run was not a timeout" \
  "$(decide_error_recovery error failed 20 40)" "skip:not-timed-out"
# live session too recent
assert_eq "skips agent with a recent live session" \
  "$(decide_error_recovery error timed_out 5 40)" "skip:session-recent"
# within the 30-min recovery cooldown (bounded / idempotent)
assert_eq "skips agent inside the recovery cooldown" \
  "$(decide_error_recovery error timed_out 20 5)" "skip:in-recovery-cooldown"
# boundary: exactly 15 min dead is eligible; exactly 30 min cooldown is eligible
assert_eq "recovers at the 15min dead boundary" \
  "$(decide_error_recovery error timed_out 15 30)" "reset-and-wake"

echo "decide_empty_blocked:"
assert_eq "releases a self-blocked issue with 0 blockers & no terminal blocker" \
  "$(decide_empty_blocked needs_attention 0 null)" "release-and-retodo"
assert_eq "same for status blocked" \
  "$(decide_empty_blocked blocked 0 null)" "release-and-retodo"
assert_eq "skips issue that still has unresolved blockers" \
  "$(decide_empty_blocked needs_attention 2 null)" "skip:has-unresolved-blockers"
assert_eq "skips issue with a terminal blocker" \
  "$(decide_empty_blocked blocked 0 "auth-failed")" "skip:has-terminal-blocker"
assert_eq "skips non-blocked status" \
  "$(decide_empty_blocked in_progress 0 null)" "skip:not-blocked"

echo "decide_runaway:"
assert_eq "escalates when attempts exceed the cap with no done/merged PR" \
  "$(decide_runaway 6 false 5)" "needs-human-notify"
assert_eq "skips when a done/merged PR exists (work is actually landing)" \
  "$(decide_runaway 9 true 5)" "skip:has-done-or-merged-pr"
assert_eq "skips at exactly the cap (must be strictly >)" \
  "$(decide_runaway 5 false 5)" "skip:under-cap"
assert_eq "skips below the cap" \
  "$(decide_runaway 3 false 5)" "skip:under-cap"
 assert_eq "honors a custom cap" \
   "$(decide_runaway 3 false 2)" "needs-human-notify"

# --- snapshot test: reader -> decider -> report pipeline (action 1) ---------
# Stubs the board client (`pc`) with a fixture agent list so we can prove the
# jq reader maps real-shape JSON onto the decision functions and the runner
# reports the right actions in dry-run, and issues the exact board writes in
# apply mode. No live board / creds required.
if command -v jq >/dev/null 2>&1; then
  SELF_HEAL_STATE_DIR="$(mktemp -d)"
  SELF_HEAL_LOG=""
  SELF_HEAL_COMPANY_ID="test-company"
  CALLS_FILE="$(mktemp)"
  recent_iso="$(date -u -d '-5 minutes' +%Y-%m-%dT%H:%M:%SZ)"
  old_iso="2020-01-01T00:00:00Z"
  FIXTURE_AGENTS="$(cat <<EOF
{"agents":[
 {"id":"agent-dead","status":"error","lastRunStatus":"timed_out","lastActivityAt":"$old_iso"},
 {"id":"agent-recent","status":"error","lastRunStatus":"timed_out","lastActivityAt":"$recent_iso"},
 {"id":"agent-idle","status":"idle","lastRunStatus":"timed_out","lastActivityAt":"$old_iso"}
]}
EOF
  )"

  # Board client stub: serve the fixture for `agent list`, record every write.
  pc() {
    if [[ "$1" == "agent" && "$2" == "list" ]]; then
      printf '%s\n' "$FIXTURE_AGENTS"
    else
      printf 'CALL\t%s\t%s\n' "${1:-}" "${2:-}" >> "$CALLS_FILE"
      return 0
    fi
  }

  # dry-run: correct decisions, and NO board writes issued.
  DRY_RUN=1
  out_file="$(mktemp)"
  action_recover_error_agents > "$out_file"
  assert_contains "dry-run: dead timed-out agent is flagged reset-and-wake" \
    "$out_file" 'id=agent-dead decision=reset-and-wake'
  assert_contains "dry-run: recent-session agent is skipped" \
    "$out_file" 'id=agent-recent decision=skip:session-recent'
  assert_contains "dry-run: idle agent is skipped (not-error)" \
    "$out_file" 'id=agent-idle decision=skip:not-error'
  if [[ -s "$CALLS_FILE" ]]; then
    bad "dry-run: unexpected board writes -> $(cat "$CALLS_FILE")"
  else
    ok "dry-run: no board writes issued"
  fi
  rm -f "$out_file"

  # apply: only the eligible agent is reset + woken; cooldown file written.
  DRY_RUN=0
  : > "$CALLS_FILE"
  action_recover_error_agents >/dev/null
  reset_count="$(grep -c 'runtime-state:reset-session' "$CALLS_FILE" 2>/dev/null || true)"
  wake_count="$(grep -c $'\tagent\twake' "$CALLS_FILE" 2>/dev/null || true)"
  assert_eq "apply: exactly one reset-session write" "${reset_count:-0}" "1"
  assert_eq "apply: exactly one wake write" "${wake_count:-0}" "1"
  if [[ -f "$SELF_HEAL_STATE_DIR/agent-agent-dead.last-recovery" ]]; then
    ok "apply: cooldown state recorded for the recovered agent"
  else
    bad "apply: no cooldown state recorded"
  fi
  # recent + idle agents must not have been touched
  if [[ -f "$SELF_HEAL_STATE_DIR/agent-agent-recent.last-recovery" \
     || -f "$SELF_HEAL_STATE_DIR/agent-agent-idle.last-recovery" ]]; then
    bad "apply: a skipped agent was touched"
  else
    ok "apply: skipped agents left untouched"
  fi

  rm -rf "$SELF_HEAL_STATE_DIR" "$CALLS_FILE"
else
  echo "  (skipping snapshot test: jq not available)"
fi

echo
if (( fail == 0 )); then
  printf '\033[32mAll %d assertions passed.\033[0m\n' "$pass"
  exit 0
else
  printf '\033[31m%d of %s assertions failed.\033[0m\n' "$fail" "$((pass + fail))" >&2
  exit 1
fi
