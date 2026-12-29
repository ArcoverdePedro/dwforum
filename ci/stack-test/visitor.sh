#!/bin/sh
# What a visitor does, run by scripts/stack-test.sh inside the probe container
# against the real forum, through its Unix socket.
#   post  register, open a thread in the first board and reply to it
#   read  log in again and find that thread and the reply
set -eu
jar=$(mktemp)
name=visitor pass=visitor-only-password

fail() { echo "visitor: $*" >&2; exit 1; }
# req PATH [curl options]: follows redirects, fails on an HTTP error.
req() {
  path=$1
  shift
  curl -sS --fail -L --max-time 10 --unix-socket /run/forum/forum.sock \
    -b "$jar" -c "$jar" "$@" "http://forum$path"
}
# submit FORM_PAGE ACTION [fields]: opens the page for its CSRF token, posts.
submit() {
  page=$1 action=$2
  shift 2
  csrf=$(req "$page" | sed -n 's/.*name="csrf" value="\([^"]*\)".*/\1/p' | head -n 1)
  [ -n "$csrf" ] || fail "no CSRF token in $page"
  req "$action" --data-urlencode "csrf=$csrf" "$@"
}
link() { sed -n "s|.*href=\"\($1[^\"#?]*\)\".*|\1|p" | head -n 1; }

board=$(req / | link /b/)
[ -n "$board" ] || fail "no board on the front page"
case "$1" in
  post)
    submit /register /register --data-urlencode "name=$name" \
      --data-urlencode "password=$pass" --data-urlencode "password2=$pass" >/dev/null
    submit "$board" "$board" --data-urlencode "title=Stack thread" \
      --data-urlencode "body=First post" >/dev/null
    thread=$(req "$board" | link /t/)
    [ -n "$thread" ] || fail "the new thread is not listed"
    submit "$thread" "$thread" --data-urlencode "body=Second post" >/dev/null
    ;;
  read)
    submit /login /login --data-urlencode "name=$name" --data-urlencode "password=$pass" >/dev/null
    thread=$(req "$board" | link /t/)
    [ -n "$thread" ] || fail "the thread is gone"
    # Only a logged-in reader gets the reply form.
    req "$thread" | grep -q "action=\"$thread\"" || fail "not logged in"
    ;;
  *) fail "usage: post | read" ;;
esac
html=$(req "$thread")
for text in "Stack thread" "First post" "Second post"; do
  printf '%s\n' "$html" | grep -q "$text" || fail "'$text' missing in $thread"
done
echo "visitor $1: ok"
