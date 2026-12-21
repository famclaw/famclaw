#!/usr/bin/env bash
# Fail if any tracked file looks like a backup/temp artifact.
#
# Editor and tool suffixes drift: a guard that only knows `.backup` let a
# `.backup2` file through once already. The pattern below is the single
# source of truth for what counts as a backup artifact, so the CI step and
# test-backup-files.sh can never diverge.
#
# Input: newline-separated repo-relative paths on stdin (e.g. `git ls-files`).
# Output: on failure, lists every offending path and exits 1.
#
# Matches (anchored at end of path, never crossing a `/`):
#   *.bak        *.bak.*      *.bak-*
#   *.backup     *.backup*    (covers .backup2, .backup-old, ...)
#   *.orig       *.old        *.tmp
set -uo pipefail

BAD_PATTERN='\.(bak(\.[^/]*)?|bak-[^/]*|backup[^/]*|old|orig|tmp)$'

bad=$(grep -E "$BAD_PATTERN" || true)
if [ -n "$bad" ]; then
  echo "FAIL: tracked backup/temp files must not be committed:"
  echo "$bad"
  exit 1
fi
exit 0