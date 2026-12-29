#!/bin/sh
# Backs up the database, rebuilds the images and restarts what changed.
# Run by forum-update.timer; safe to run by hand. It never talks to GitHub:
# new code and new base images arrive only with a manual `git pull` (README,
# "Aplicar no servidor"), after their PR was tested and merged into main.
set -eu
cd "$(dirname "$0")/.."

# One backup per weekday (backup-1.db … backup-7.db): a mistake noticed a few
# days late can still be undone.
# Skipped only when the forum is down; any other backup error stops the update,
# so the timer fails and the problem shows up in `systemctl --failed`.
if [ -n "$(docker compose ps -q --status running forum)" ]; then
  docker compose exec -T forum /forum -backup "/data/backup-$(date +%u).db"
else
  echo "backup skipped: forum not running"
fi
# The Dockerfiles pin their base images by digest, so --pull only fetches
# those exact images if missing: it does not bring newer ones (Dependabot does,
# through git). What a rebuild does bring is the newest Alpine packages, Tor
# included (`apk upgrade`, not version-pinned): Mondays from scratch, so those
# security fixes arrive within a week.
if [ "$(date +%u)" = 1 ]; then
  docker compose build --quiet --pull --no-cache
else
  docker compose build --quiet --pull
fi
# --wait fails if the containers do not become healthy, so a broken update
# shows up in `systemctl --failed` instead of going unnoticed.
docker compose up -d --remove-orphans --wait --wait-timeout 300

# scripts/stack-test.sh stops here: its result must not depend on the Tor
# network, and the prune would touch other projects' images.
[ -z "${UPDATE_LOCAL_ONLY:-}" ] || exit 0

docker image prune -f >/dev/null
# Healthy only means that Tor runs. Visitors can come in once it has
# introduction points, which takes seconds; give it 5 minutes.
i=0
until docker compose exec -T tor wget -qO- http://127.0.0.1:9035/metrics |
  awk '/^tor_hs_intro_established_count/ { n += $NF } END { exit !(n > 0) }'; do
  i=$((i + 1))
  if [ "$i" -ge 60 ]; then
    echo "update: Tor has no introduction points after 5 minutes: the .onion is unreachable" >&2
    exit 1
  fi
  sleep 5
done
