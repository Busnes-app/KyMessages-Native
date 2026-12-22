#!/usr/bin/env bash
# CI only: `playwright install --with-deps BROWSER...`, run in web/, with a time limit per attempt.
# An install takes 11-75 s; on some runners the Ubuntu mirror gives 50-100 kB/s and it takes 9-17
# minutes. A new attempt gets a new connection and keeps the packages already downloaded. All
# three together stay under 10 minutes.
set -euo pipefail

browsers="$HOME/.cache/ms-playwright"
mkdir -p "$browsers"
for limit in 120 120 300; do
  # A dpkg that was unpacking when the last limit ran out finishes on its own; until then it has the lock.
  # All as root: a limit set by the runner's user could not end apt at all.
  if timeout 60 bash -c 'until sudo dpkg --configure -a; do sleep 2; done' &&
    sudo env "PATH=$PATH" "PLAYWRIGHT_BROWSERS_PATH=$browsers" \
      timeout --kill-after=10 "$limit" node_modules/.bin/playwright install --with-deps "$@"; then
    sudo chown -R "$(id -u):$(id -g)" "$browsers"
    exit 0
  fi
  echo "::warning::playwright install did not finish (limit ${limit}s)"
done
exit 1
