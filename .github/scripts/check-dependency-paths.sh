#!/usr/bin/env bash
# Fail if any tracked file imports a deprecated Go module path.
#
# Root cause of the 2026-12-28 Dependabot failure (run 52238760204): upstream
# renamed the playwright-go module from the "playwright-community" org path to
# github.com/mxschmitt/playwright-go, and new releases only exist under the
# new path. Any file still referencing the old org path pins us to the old
# version and makes Dependabot's updater fail with go_module_path_mismatch.
#
# Input: newline-separated repo-relative paths on stdin (e.g. `git ls-files`).
# Output: on failure, lists offending files and exits 1.
#
# The denylist lives in DEPRECATED_PATHS, built by string concatenation so
# this file never contains the literal it searches for and therefore never
# flags itself. Fixtures in test-dependency-paths.sh do the same.
set -uo pipefail

DEPRECATED_ORG="playwright"
DEPRECATED_PATHS=(
  "github.com/${DEPRECATED_ORG}-community/playwright-go"
)

mapfile -t files < <(grep -v '^$' || true)
if [ "${#files[@]}" -eq 0 ]; then
  echo "FAIL: no input paths on stdin" >&2
  exit 2
fi

missing=()
for f in "${files[@]}"; do
  [ -f "$f" ] || continue
  for pat in "${DEPRECATED_PATHS[@]}"; do
    if grep -qF "$pat" "$f"; then
      missing+=("$f")
      break
    fi
  done
done

if [ "${#missing[@]}" -gt 0 ]; then
  echo "FAIL: tracked files reference deprecated Go module paths (see DEPRECATED_PATHS in this script):"
  printf '%s\n' "${missing[@]}"
  exit 1
fi
exit 0
