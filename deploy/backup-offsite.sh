#!/bin/bash
# Encrypts the newest database backup and the .onion key to a public key, for
# another machine to fetch (README, "A copy off the server"). The private key
# must never be on this server: whoever breaks in could then read every copy.
#
# usage: deploy/backup-offsite.sh PUBLIC-KEY.asc OUTPUT-DIR
set -euo pipefail
if [ "$#" -ne 2 ]; then
  echo "usage: $0 PUBLIC-KEY.asc OUTPUT-DIR" >&2
  exit 2
fi
key=$(realpath -e -- "$1")
# What is written is already encrypted: the directory's group may read it, so
# the login that fetches it needs no root.
umask 027
mkdir -p -- "$2"
out=$(realpath -- "$2")
cd "$(dirname "$0")/.."

# One file per weekday, like the backups in the volume.
file="$out/dwforum-$(date +%u).tgz.gpg"
tmp="$file.tmp"
trap 'rm -f -- "$tmp"' EXIT

# The Tor image is already here: nothing to download, and no other image gets
# to see the key.
tor=$(docker compose ps -aq tor)
[ -n "$tor" ] || { echo "backup-offsite: no tor container: start the forum first" >&2; exit 1; }
image=$(docker inspect -f '{{.Image}}' "$tor")
project=${COMPOSE_PROJECT_NAME:-dwforum}
# Only the forum's directory of tor-data: Tor rewrites the rest as it runs, and
# makes it again by itself. pipefail: if tar fails, no file is left behind.
# shellcheck disable=SC2016 # expands inside the container
docker run --rm --network none --user 0 --entrypoint sh \
  -v "${project}_tor-data:/t:ro" -v "${project}_forum-data:/f:ro" "$image" \
  -euc 'test -s /t/forum/hs_ed25519_secret_key
        db=$(ls -t /f/backup-*.db | head -n 1)
        test -s "$db"
        tar cz /t/forum "$db"' |
  gpg --batch --yes --quiet --recipient-file "$key" --encrypt -o "$tmp"

mv -- "$tmp" "$file"
echo "encrypted backup written to $file"
