#!/bin/sh
# Backs up the database, rebuilds the images and restarts what changed.
# Run by forum-update.timer; safe to run by hand. Without arguments it never
# talks to GitHub: new versions arrive only by hand (README, "Applying
# on the server"), with `git pull` or, with FORUM_USE_IMAGES=true in .env, with
#   deploy/update.sh pull   backup, download the ready-made images, restart
set -eu
cd "$(dirname "$0")/.."

use_images=false
if [ ! -f Dockerfile ] || grep -qsx 'FORUM_USE_IMAGES=true' .env; then use_images=true; fi
case "${1:-}" in
  "") ;;
  pull)
    # Otherwise tonight's timer would build the older code in this folder
    # over the images just downloaded.
    $use_images || { echo "update: set FORUM_USE_IMAGES=true in .env first" >&2; exit 1; }
    ;;
  *) echo "usage: $0 [pull]" >&2; exit 2 ;;
esac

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
if $use_images; then
  [ "${1:-}" != pull ] || docker compose pull --quiet
elif [ "$(date +%u)" = 1 ]; then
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
