#!/bin/sh
# Starts Tor and prints the forum's .onion address in the logs, so
# `docker compose up` shows it. Tor creates the address (and its private key,
# kept in the tor-data volume) on the first start; later starts reuse it.
set -eu
f=/var/lib/tor/forum/hostname

(
  i=0
  while [ ! -s "$f" ] && [ "$i" -lt 300 ]; do
    sleep 1
    i=$((i + 1))
  done
  if [ -s "$f" ]; then
    printf '\n========================================================================\n'
    printf '  Forum online at:  http://%s\n' "$(cat "$f")"
    printf '  (open it in Tor Browser; the first time it may take 1-2 min to answer)\n'
    printf '========================================================================\n\n'
  else
    echo "start.sh: Tor did not create $f in 5 minutes" >&2
  fi
) &

# exec: Tor becomes the main process and receives docker's stop signal itself.
exec tor -f /etc/tor/torrc
