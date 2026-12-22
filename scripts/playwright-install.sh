#!/usr/bin/env bash
# CI only: `playwright install --with-deps BROWSER...`, run in web/, with a time limit per attempt.
# An install takes 11-75 s; on some runners the Azure mirror of Ubuntu gives 50-100 kB/s and it takes
# 9-17 minutes. From the second attempt on, archive.ubuntu.com is used. Packages already downloaded
# are kept. All three attempts together stay under 10 minutes.
set -euo pipefail

# Both are in the Actions cache.
browsers="$HOME/.cache/ms-playwright" debs="$HOME/.cache/playwright-debs"
archives=/var/cache/apt/archives
mkdir -p "$browsers" "$debs"
# In partial/ apt checks a package's hash and downloads a damaged one again; in archives/ itself it
# would only look at the size.
sudo mkdir -p "$archives/partial"
find "$debs" -name '*.deb' -exec sudo cp -p -t "$archives/partial" {} +
sudo find "$archives/partial" -name '*.deb' -exec chown _apt {} +

for limit in 120 120 300; do
  # A dpkg that was unpacking when the last limit ran out finishes on its own; until then it has the lock.
  # All as root: a limit set by the runner's user could not end apt at all.
  if timeout 60 bash -c 'until sudo dpkg --configure -a; do sleep 2; done' &&
    sudo env "PATH=$PATH" "PLAYWRIGHT_BROWSERS_PATH=$browsers" \
      timeout --kill-after=10 "$limit" node_modules/.bin/playwright install --with-deps "$@"; then
    find "$archives" -maxdepth 1 -name '*.deb' -exec cp -p -t "$debs" {} +
    sudo chown -R "$(id -u):$(id -g)" "$browsers"
    exit 0
  fi
  echo "::warning::playwright install did not finish (limit ${limit}s); next: archive.ubuntu.com"
  # The runner image names its mirror in apt-mirrors.txt, others in a sources file.
  sudo find /etc/apt -type f \( -name apt-mirrors.txt -o -name '*.list' -o -name '*.sources' \) \
    -exec sed -i -E 's#//(azure|us-east-2\.ec2)\.archive\.ubuntu\.com#//archive.ubuntu.com#' {} +
done
exit 1
