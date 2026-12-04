#!/usr/bin/env bash
# scripts/factory-self-heal.sh
#
# Factory-layer self-heal routine for the Paperclip software factory.
#
# It un-sticks the three failure modes that today require a human operator
# (see wiki: factory-recovery-runbook-20261204.md):
#
#   1. recover-error-agents   - an agent left in `error` after `lastRunStatus
#      == timed_out` with no live session for >=15 min: reset its runtime
#      session and wake it.
#   2. clear-empty-blocked    - an issue parked in `blocked`/`needs_attention`
#      with 0 unresolved blockers and no terminal blocker (self-block):
#      release it and re-todo it, re-assigning the last assignee.
#   3. cap-runaway-requeue    - an issue that has exceeded maxAttempts in the
#      last 2h with no done/merged PR: stop re-queueing it, mark it
#      needs_attention and notify the supervisor.
#
# Design constraints (bound this):
#   * Factory-layer only. It shells out to the board operator CLI; it never
#     patches `paperclipai/dist` (vendor-bundled, lost on upgrade).
#   * Bounded + idempotent. At most one auto-recovery per agent per
#     30 min (state dir timestamps). It acts no faster than the heartbeat.
#   * Dry-run first. By default it only *reports* what it would do. Pass
#     --apply to actually issue board writes.
#   * Log everything. Every decision and action is appended to the log.
#   * When uncertain, ESCALATE (needs_attention + supervisor note) instead of
#     acting.
#
# Usage:
#   scripts/factory-self-heal.sh [--dry-run|--apply] [--action {all|1|2|3}...]
#
# Config (env):
#   PAPERCLIP_API_URL      board base URL       (default http://127.0.0.1:18791)
#   PAPERCLIP_API_KEY      operator token       (required for any board call)
#   PAPERCLIP_CLI          board CLI command    (default: `paperclipai` on PATH;
#                                              override to a full path if needed)
#   SELF_HEAL_COMPANY_ID   company id           (required for `agent list`)
#   SELF_HEAL_STATE_DIR    idempotency state dir (default /var/tmp/factory-self-heal)
#   SELF_HEAL_LOG          log file            (default stderr path or state dir)
#   SELF_HEAL_MAX_ATTEMPTS re-queue cap per 2h (default 5)
#
# Requires: bash >= 4, jq.

set -euo pipefail

# ---------------------------------------------------------------------------
# Config
# ---------------------------------------------------------------------------
PAPERCLIP_API_URL="${PAPERCLIP_API_URL:-http://127.0.0.1:18791}"
# Board CLI: assume `paperclipai` is on PATH; operators override PAPERCLIP_CLI
# (e.g. via the systemd EnvironmentFile) when the binary lives elsewhere.
PAPERCLIP_CLI="${PAPERCLIP_CLI:-paperclipai}"
SELF_HEAL_COMPANY_ID="${SELF_HEAL_COMPANY_ID:-}"
SELF_HEAL_STATE_DIR="${SELF_HEAL_STATE_DIR:-/var/tmp/factory-self-heal}"
SELF_HEAL_MAX_ATTEMPTS="${SELF_HEAL_MAX_ATTEMPTS:-5}"

# Thresholds (minutes), overridable for tests/ops.
SELF_HEAL_SESSION_DEAD_MIN="${SELF_HEAL_SESSION_DEAD_MIN:-15}"     # no live session this long -> dead
SELF_HEAL_RECOVERY_COOLDOWN_MIN="${SELF_HEAL_RECOVERY_COOLDOWN_MIN:-30}" # 1 auto-recovery / agent / this window
SELF_HEAL_ATTEMPT_WINDOW_H="${SELF_HEAL_ATTEMPT_WINDOW_H:-2}"      # attempt counting window

DRY_RUN=1                 # 1 = report only (default), 0 = apply board writes
ACTIONS="all"             # comma list: all,1,2,3
NOW_EPOCH="$(date +%s)"   # wall clock anchor for ages; tests may override

# ---------------------------------------------------------------------------
# Logging
# ---------------------------------------------------------------------------
log() {
  local msg="$1"
  local line
  line="$(printf '%s %s' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$msg")"
  printf '%s\n' "$line"
  if [[ -n "${SELF_HEAL_LOG:-}" && -w "${SELF_HEAL_LOG:-}" ]]; then
    printf '%s\n' "$line" >> "$SELF_HEAL_LOG" 2>/dev/null || true
  fi
}

# ---------------------------------------------------------------------------
# Board operator CLI wrapper
# ---------------------------------------------------------------------------
# Run a board command, filtering the CLI's upgrade/version noise from output.
# On failure (missing creds / bad command) this returns non-zero and the caller
# must treat it as "could not observe" (=> escalate, not guess).
pc() {
  local out
  if ! out="$("$PAPERCLIP_CLI" "$@" 2>&1)"; then
    log "board-call-failed: $*"
    return 1
  fi
  printf '%s\n' "$out" | grep -viE 'unsupported|upgrade|Restart|Running executable' || true
}

# Require that we actually have the creds/env to talk to the board.
require_board_env() {
  local missing=()
  [[ -n "${PAPERCLIP_API_KEY:-}" ]] || missing+=("PAPERCLIP_API_KEY")
  [[ -n "$SELF_HEAL_COMPANY_ID" ]] || missing+=("SELF_HEAL_COMPANY_ID")
  if (( ${#missing[@]} > 0 )); then
    log "board-env-missing: ${missing[*]}"
    return 1
  fi
  return 0
}

# ---------------------------------------------------------------------------
# Idempotency state (one auto-recovery / agent / cooldown window)
# ---------------------------------------------------------------------------
ensure_state_dir() {
  [[ -d "$SELF_HEAL_STATE_DIR" ]] || mkdir -p "$SELF_HEAL_STATE_DIR"
}

state_file() {
  printf '%s/agent-%s.last-recovery' "$SELF_HEAL_STATE_DIR" "$1"
}

# Minutes since an agent's last auto-recovery, or a large sentinel if never.
recovery_age_min() {
  local agent="$1" f now_age
  f="$(state_file "$agent")"
  if [[ ! -f "$f" ]]; then
    printf '999999'
    return 0
  fi
  now_age=$(( NOW_EPOCH - $(cat "$f") ))
  (( now_age < 0 )) && now_age=0
  printf '%d' $(( now_age / 60 ))
}

record_recovery() {
  local agent="$1"
  ensure_state_dir
  printf '%d' "$NOW_EPOCH" > "$(state_file "$agent")"
}

# ---------------------------------------------------------------------------
# Pure decision functions (side-effect-free; the unit-test target).
# Each prints exactly one decision token on stdout.
# ---------------------------------------------------------------------------

# decide_error_recovery <status> <lastRunStatus> <sessionDeadMin> <recoveryAgeMin>
# sessionDeadMin: minutes since the agent last had a live session.
# recoveryAgeMin: minutes since the last auto-recovery for this agent.
decide_error_recovery() {
  local status="$1" last_run="$2" session_dead_min="$3" recovery_age_min="$4"
  if [[ "$status" != "error" ]]; then
    printf 'skip:not-error\n'
    return 0
  fi
  if [[ "$last_run" != "timed_out" ]]; then
    printf 'skip:not-timed-out\n'
    return 0
  fi
  if (( session_dead_min < SELF_HEAL_SESSION_DEAD_MIN )); then
    printf 'skip:session-recent\n'
    return 0
  fi
  if (( recovery_age_min < SELF_HEAL_RECOVERY_COOLDOWN_MIN )); then
    printf 'skip:in-recovery-cooldown\n'
    return 0
  fi
  printf 'reset-and-wake\n'
}

# decide_empty_blocked <status> <unresolvedBlockerCount> <terminalBlocker>
# terminalBlocker: "null" when there is no terminal blocker.
decide_empty_blocked() {
  local status="$1" unresolved="$2" terminal="$3"
  if [[ "$status" != "blocked" && "$status" != "needs_attention" ]]; then
    printf 'skip:not-blocked\n'
    return 0
  fi
  if (( unresolved > 0 )); then
    printf 'skip:has-unresolved-blockers\n'
    return 0
  fi
  if [[ "$terminal" != "null" && -n "$terminal" ]]; then
    printf 'skip:has-terminal-blocker\n'
    return 0
  fi
  printf 'release-and-retodo\n'
}

# decide_runaway <attemptsInWindow> <hasDoneOrMergedPr> <maxAttempts>
# attemptsInWindow: attempt count within the recent window (e.g. last 2h).
# hasDoneOrMergedPr: "true"/"false".
decide_runaway() {
  local attempts="$1" has_pr="$2" max="$3"
  if [[ "$has_pr" == "true" ]]; then
    printf 'skip:has-done-or-merged-pr\n'
    return 0
  fi
  if (( attempts > max )); then
    printf 'needs-human-notify\n'
  else
    printf 'skip:under-cap\n'
  fi
}

# ---------------------------------------------------------------------------
# Action 1: recover error agents
# ---------------------------------------------------------------------------
action_recover_error_agents() {
  local agents_json a_id a_status a_last_run a_last_at a_dead
  agents_json="$(pc agent list -C "$SELF_HEAL_COMPANY_ID")" || return 0
  while IFS=$'\t' read -r a_id a_status a_last_run a_last_at; do
    [[ -n "$a_id" ]] || continue
    # Minutes since the agent last had a live session/heartbeat. Unknown ->
    # treat as long-dead so we still surface it in a dry run (then the
    # cooldown guard keeps apply bounded).
    a_dead=999999
    if [[ -n "$a_last_at" ]]; then
      local last_epoch
      last_epoch="$(date -d "$a_last_at" +%s 2>/dev/null || printf '0')"
      (( last_epoch > 0 )) && a_dead=$(( (NOW_EPOCH - last_epoch) / 60 ))
    fi
    local recovery_age decision
    recovery_age="$(recovery_age_min "$a_id")"
    decision="$(decide_error_recovery "$a_status" "$a_last_run" "$a_dead" "$recovery_age")"
    if [[ "$decision" == "skip:in-recovery-cooldown" ]]; then
      record_recovery_free "$a_id" 2>/dev/null || true
    fi
    log "recover-error-agent id=$a_id decision=$decision status=$a_status lastRun=$a_last_run deadMin=$a_dead cooldownAgeMin=$recovery_age"
    if [[ "$decision" == "reset-and-wake" && "$DRY_RUN" -eq 0 ]]; then
      if pc agent runtime-state:reset-session "$a_id" >/dev/null \
         && pc agent wake "$a_id" >/dev/null; then
        record_recovery "$a_id"
        log "APPLIED recover-error-agent id=$a_id (reset-session + wake)"
      else
        log "escalate: board write failed for agent $a_id"
      fi
    fi
  done < <(printf '%s\n' "$agents_json" | jq -r '
    (.agents // .)[]
    | [.id,
       (.status // "unknown"),
       (.lastRunStatus // "unknown"),
       ((.lastActivityAt // .lastRunAt // .lastHeartbeatAt // "") | tostring)]
    | @tsv' 2>/dev/null)
}

# no-op placeholder: keep the cooldown bookkeeping path explicit & test-safe.
record_recovery_free() { :; }

# ---------------------------------------------------------------------------
# Action 2: clear empty (self-blocked) issues
# ---------------------------------------------------------------------------
action_clear_empty_blocked() {
  local issues_json i_id i_status i_unresolved i_terminal i_assignee decision
  issues_json="$(pc issue list -C "$SELF_HEAL_COMPANY_ID")" || return 0
  while IFS=$'\t' read -r i_id i_status i_unresolved i_terminal i_assignee; do
    [[ -n "$i_id" ]] || continue
    decision="$(decide_empty_blocked "$i_status" "${i_unresolved:-0}" "${i_terminal:-null}")"
    log "clear-empty-blocked id=$i_id decision=$decision status=$i_status unresolved=${i_unresolved:-0} terminal=${i_terminal:-null}"
    if [[ "$decision" == "release-and-retodo" && "$DRY_RUN" -eq 0 ]]; then
      if pc issue release "$i_id" >/dev/null \
         && pc issue update "$i_id" --status todo ${i_assignee:+--assignee-agent-id "$i_assignee"} >/dev/null; then
        log "APPLIED clear-empty-blocked id=$i_id (release + re-todo)"
      else
        log "escalate: board write failed for issue $i_id"
      fi
    fi
  done < <(printf '%s' "$issues_json" | jq -r '
    (.issues // .)[]
    | select((.status // "") | IN("blocked","needs_attention"))
    | [(.identifier // .id),
       (.status // ""),
       ((.unresolvedBlockerCount // 0) | tostring),
       ((.terminalBlocker // "null") | tostring),
       ((.assigneeAgentId // .assignee.agentId // "") | tostring)]
    | @tsv' 2>/dev/null)
}

# ---------------------------------------------------------------------------
# Action 3: cap runaway re-queue
# ---------------------------------------------------------------------------
action_cap_runaway_requeue() {
  local issues_json i_id i_attempts i_has_pr i_status decision
  issues_json="$(pc issue list -C "$SELF_HEAL_COMPANY_ID")" || return 0
  while IFS=$'\t' read -r i_id i_attempts i_has_pr i_status; do
    [[ -n "$i_id" ]] || continue
    decision="$(decide_runaway "${i_attempts:-0}" "${i_has_pr:-false}" "$SELF_HEAL_MAX_ATTEMPTS")"
    log "cap-runaway id=$i_id decision=$decision attempts=${i_attempts:-0} hasPr=${i_has_pr:-false} status=$i_status"
    if [[ "$decision" == "needs-human-notify" && "$DRY_RUN" -eq 0 ]]; then
      if pc issue update "$i_id" --status needs_attention >/dev/null \
         && pc issue comment "$i_id" \
              --body "self-heal: runaway re-queue cap reached (${i_attempts} attempts in ${SELF_HEAL_ATTEMPT_WINDOW_H}h, no done/merged PR). Stopping auto re-queue; escalating to supervisor for manual review." \
              >/dev/null; then
        log "APPLIED cap-runaway id=$i_id (needs_attention + supervisor note)"
      else
        log "escalate: board write failed for issue $i_id"
      fi
    fi
  done < <(printf '%s' "$issues_json" | jq -r '
    (.issues // .)[]
    | select(.attempts // .requeueCount // null != null)
    | [(.identifier // .id),
       ((.attempts // .requeueCount // 0) | tostring),
       ((.hasDoneOrMergedPr // .prMerged // false) | tostring),
       (.status // "")]
    | @tsv' 2>/dev/null)
}

# ---------------------------------------------------------------------------
# Runner
# ---------------------------------------------------------------------------
run_actions() {
  case "$ACTIONS" in
    all|*) : ;;
  esac
  if [[ "$ACTIONS" == "all" || ",$ACTIONS," == *",1,"* ]]; then action_recover_error_agents; fi
  if [[ "$ACTIONS" == "all" || ",$ACTIONS," == *",2,"* ]]; then action_clear_empty_blocked; fi
  if [[ "$ACTIONS" == "all" || ",$ACTIONS," == *",3,"* ]]; then action_cap_runaway_requeue; fi
}

usage() {
  cat <<'EOF'
Usage: factory-self-heal.sh [options]
  --dry-run            report what would be done (default)
  --apply              actually issue board writes
  --action <list>      comma list of actions: all,1,2,3
  -h, --help           show this help
EOF
}

main() {
  while (( $# )); do
    case "$1" in
      --dry-run) DRY_RUN=1 ;;
      --apply) DRY_RUN=0 ;;
      --action) shift; ACTIONS="${1:-all}" ;;
      -h|--help) usage; exit 0 ;;
      *) usage >&2; exit 2 ;;
    esac
    shift
  done

  local mode
  if (( DRY_RUN )); then mode="dry-run"; else mode="APPLY"; fi
  log "self-heal start mode=$mode actions=$ACTIONS company=${SELF_HEAL_COMPANY_ID:-<unset>} maxAttempts=$SELF_HEAL_MAX_ATTEMPTS"

  if ! require_board_env; then
    log "self-heal aborted: missing board env (dry-run still needs PAPERCLIP_API_KEY + SELF_HEAL_COMPANY_ID to observe)"
    exit 3
  fi

  run_actions
  log "self-heal done mode=$mode"
}

# Only run main when executed directly (not when sourced by the test harness).
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
