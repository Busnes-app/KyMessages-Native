#!/usr/bin/env bash
# The publishers refuse a commit unless every CI job they name passed on it.
# Every job in ci.yml must be in each publisher's REQUIRED list, or a failing job could ship.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
# The first "name:" inside each job is its check name.
jobs=$(awk '/^jobs:/{j=1;next} j && /^  [a-z0-9_-]+:$/{want=1;next} want && /^    name: /{sub(/^    name: */,""); print; want=0}' "$root/.github/workflows/ci.yml")
for wf in release-image.yml publish-main.yml; do
  required=$(awk '/REQUIRED: \|/{r=1;next} r && /^ {12}[^ ]/{sub(/^ +/,""); print; next} r{exit}' "$root/.github/workflows/$wf")
  [ -n "$jobs" ] && [ -n "$required" ] || { echo "could not read the job lists ($wf)" >&2; exit 1; }
  missing=$(comm -23 <(sort <<<"$jobs") <(sort <<<"$required"))
  if [ -n "$missing" ]; then
    echo "CI jobs missing from $wf REQUIRED:" >&2; echo "$missing" >&2; exit 1
  fi
  echo "$wf REQUIRED covers all $(wc -l <<<"$jobs") CI jobs"
done
