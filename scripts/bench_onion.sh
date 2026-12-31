#!/usr/bin/env bash
# Measures the main pages over Tor.
# usage: ./scripts/bench_onion.sh http://ADDRESS.onion [board-slug] [thread-id]
# Needs tor running locally and curl. TOR_SOCKS overrides the SOCKS address
# (default 127.0.0.1:9050; Tor Browser's own is 127.0.0.1:9150).
# Run it twice in a row: the first run also pays for building the
# rendezvous circuit to the onion service.
set -uo pipefail
BASE="${1:?usage: $0 http://ADDRESS.onion [board-slug] [thread-id]}"
BOARD="${2:-general}"
THREAD="${3:-1}"
SOCKS="${TOR_SOCKS:-127.0.0.1:9050}"

# --socks5-hostname lets Tor resolve the name. Not torsocks: curl 7.67+
# refuses to resolve .onion names itself (RFC 7686), even under torsocks.
# --compressed asks for gzip like a browser does; bytes are what crossed Tor.
tcurl() { curl --socks5-hostname "$SOCKS" -sS --compressed --max-time 120 "$@"; }

FMT='%{http_code} connect:%{time_connect} ttfb:%{time_starttransfer} total:%{time_total} bytes:%{size_download}\n'

for path in / "/b/$BOARD" "/t/$THREAD" "/t/$THREAD?p=2" /login /register; do
  for run in 1 2; do
    printf '%-40s run%s ' "$path" "$run"
    tcurl -o /dev/null -w "$FMT" "$BASE$path" || echo "(failed)"
  done
done
