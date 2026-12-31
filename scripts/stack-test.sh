#!/bin/sh
# Builds and starts the whole stack (docker-compose.yml) the way the server
# does, then checks it: both containers healthy, a page served through the
# Unix socket, a visitor who registers, posts and replies, a backup that
# restores, and the nightly deploy/update.sh. It uses its own compose project and
# volumes, so it never touches a forum running on the same machine.
#
# usage: scripts/stack-test.sh [DIR]
#   DIR: also save the two images there (forum.tar, tor.tar), for Trivy.
set -eu
cd "$(dirname "$0")/.."

export COMPOSE_PROJECT_NAME=dwforum-stacktest
export COMPOSE_FILE=docker-compose.yml:ci/stack-test/compose.yml
# Test admin, created by the forum on its first start.
export SUPERUSER=stacktest SUPERPASS=stacktest-only-password

dc() { docker compose "$@"; }
fail() { echo "stack-test: $*" >&2; exit 1; }

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "stack-test: FAILED; last logs:" >&2
    dc logs --no-color --tail 40 >&2 || true
  fi
  dc --profile test down --volumes --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp"
  exit "$status"
}
tmp=$(mktemp -d)
trap cleanup EXIT
trap 'exit 130' INT TERM

# GET / through the socket, as Tor does: must be 200 and list the default board.
check_page() {
  out=$(dc run --rm -T probe curl -sS --max-time 10 \
    --unix-socket /run/forum/forum.sock -w '\n%{http_code}' http://forum/)
  code=$(printf '%s\n' "$out" | tail -n 1)
  [ "$code" = 200 ] || fail "GET / returned $code"
  printf '%s\n' "$out" | grep -q 'General' || fail "GET / does not list the General board"
  echo "GET / -> 200, General listed"
}

# A visitor in the real container (ci/stack-test/visitor.sh).
visitor() { dc run --rm -T probe sh -s -- "$1" < ci/stack-test/visitor.sh || fail "visitor $1"; }

# Prints what -make-admin did: "created" or "existing".
make_admin() {
  out=$(dc exec -T forum /forum -make-admin "$1")
  case "$out" in
    *"account created"*) echo created ;;
    *"existing account"*) echo existing ;;
    *) fail "unexpected -make-admin output for $1" ;;
  esac
}

echo "--- build and start from scratch"
dc --profile test down --volumes --remove-orphans >/dev/null 2>&1 || true
# --wait fails unless every container reports healthy. Tor is healthy once it
# has written the onion hostname, which does not need the Tor network.
dc up -d --build --wait --wait-timeout 300
for s in forum tor; do
  h=$(docker inspect -f '{{.State.Health.Status}}' "$(dc ps -q "$s")")
  [ "$h" = healthy ] || fail "$s is $h"
  echo "$s: healthy"
done
check_page

echo "--- register, post, reply"
visitor post

echo "--- backup and restore"
# One account before the backup and one after: a real restore brings back the
# first and loses the second.
[ "$(make_admin before)" = created ] || fail "account 'before' already existed"
dc exec -T forum /forum -backup /data/stacktest-backup.db
[ "$(make_admin after)" = created ] || fail "account 'after' already existed"
dc stop forum
# Same steps as a manual restore: copy the backup over the database with the
# forum stopped, and drop the old WAL so it is not replayed onto the copy.
dc run --rm -T probe sh -c \
  'cp /data/stacktest-backup.db /data/forum.db && rm -f /data/forum.db-wal /data/forum.db-shm'
dc up -d --wait --wait-timeout 300
check_page
[ "$(make_admin before)" = existing ] || fail "restore lost the account made before the backup"
[ "$(make_admin after)" = created ] || fail "restore kept the account made after the backup"
visitor read
echo "restore: ok"

echo "--- backup and restore of the onion key"
# The README's commands, without gpg: the address must survive losing the
# volumes. The Tor image stands in for alpine, which it is built from.
onion() { dc exec -T tor cat /var/lib/tor/forum/hostname; }
vols() { docker run --rm -i --network none --user 0 --entrypoint sh \
  -v "${COMPOSE_PROJECT_NAME}_tor-data:/t" -v "${COMPOSE_PROJECT_NAME}_forum-data:/f" dwforum-stacktest-tor -c "$1"; }
address=$(onion)
dc exec -T forum /forum -backup /data/backup-1.db
# lose_and_restore FILE: empties both volumes and restores them from FILE.
lose_and_restore() {
  dc stop
  vols 'rm -rf /t/* /f/*'
  # shellcheck disable=SC2016 # expands inside the container
  vols 'tar xz -C / && cp -p "$(ls -t /f/backup-*.db | head -n 1)" /f/forum.db && rm -f /f/forum.db-wal /f/forum.db-shm' < "$1"
  dc up -d --wait --wait-timeout 300
  [ "$(onion)" = "$address" ] || fail "the restored key gives another address"
  visitor read
}
vols 'tar cz /t /f/backup-*.db' > "$tmp/manual.tgz"
lose_and_restore "$tmp/manual.tgz"
echo "onion key: ok"

echo "--- encrypted backup for another machine"
# "Another machine" is a gpg home that the script does not get to see.
mkdir -m 700 "$tmp/away" "$tmp/server"
away() { gpg --homedir "$tmp/away" --batch --quiet --pinentry-mode loopback --passphrase '' "$@"; }
away --quick-gen-key dwforum-backup default default never
away --armor --export dwforum-backup > "$tmp/backup.asc"
GNUPGHOME="$tmp/server" deploy/backup-offsite.sh "$tmp/backup.asc" "$tmp/out"
away -d "$tmp/out/dwforum-$(date +%u).tgz.gpg" > "$tmp/offsite.tgz"
lose_and_restore "$tmp/offsite.tgz"
echo "encrypted backup: ok"

echo "--- deploy/update.sh"
# The script the server runs every night: backup, rebuild, restart.
UPDATE_LOCAL_ONLY=1 deploy/update.sh
dc run --rm -T probe sh -c 'ls /data/backup-[1-7].db' || fail "update.sh made no backup"
visitor read
dc exec -T tor wget -qO- http://127.0.0.1:9035/metrics | grep -q '^tor_hs_intro_established_count' ||
  fail "Tor does not report the metric update.sh waits for"
echo "update: ok"

if [ $# -gt 0 ]; then
  mkdir -p "$1"
  for s in forum tor; do
    docker save -o "$1/$s.tar" "$COMPOSE_PROJECT_NAME-$s"
  done
  echo "images saved in $1"
fi
echo "stack-test: ok"
