#!/bin/bash
# Usage: scripts/check-commits.sh <git-range>   e.g. origin/main..HEAD
set -u
range=${1:?usage: check-commits.sh <git-range>}
# "HEAD" alone would scan all of history; mean just the tip commit.
if [ "$range" = "HEAD" ] && git rev-parse -q --verify HEAD~1 >/dev/null 2>&1; then
  range="HEAD~1..HEAD"
fi
fail=0
while IFS= read -r subject; do
  [ -z "$subject" ] && continue
  if ! printf '%s' "$subject" | grep -Eq '^(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\([a-z0-9._/-]+\))?!?: .+'; then
    echo "NON-CONVENTIONAL: $subject"
    fail=1
  fi
done < <(git log --no-merges --format=%s "$range")
exit $fail
