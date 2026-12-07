#!/bin/sh
# Backs up the database, pulls the newest images and restarts what changed.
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
docker compose pull --quiet
# --wait fails if the containers do not become healthy, so a broken update
# shows up in `systemctl --failed` instead of going unnoticed.
docker compose up -d --remove-orphans --wait --wait-timeout 300
docker image prune -f >/dev/null
