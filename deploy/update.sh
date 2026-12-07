#!/bin/sh
# Backs up the database, gets fresh images and restarts what changed.
# Run by forum-update.timer; safe to run by hand.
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
# Registry mode (docker-compose.registry.yml): pull the newest CI images.
docker compose pull --quiet --ignore-buildable
# Local mode: rebuild on fresh base images. Mondays from scratch, so Alpine and
# Tor security fixes arrive even when the base image did not change.
# (Registry mode has nothing to build, so this does nothing there.)
if [ "$(date +%u)" = 1 ]; then
  docker compose build --quiet --pull --no-cache
else
  docker compose build --quiet --pull
fi
# --wait fails if the containers do not become healthy, so a broken update
# shows up in `systemctl --failed` instead of going unnoticed.
docker compose up -d --remove-orphans --wait --wait-timeout 300
docker image prune -f >/dev/null
