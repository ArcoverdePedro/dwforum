#!/bin/sh
# GitHub automation run by .github/workflows/dev-flow.yml.
#
#   after-tests BRANCH SHA success|failure
#       tests.yml finished on BRANCH at SHA:
#         dependabot/*  merge its PR
#         main          bring main into dev (creates dev the first time)
#         dev           passed: close the failure issue and, if a dev -> main
#                       PR is open, move main to SHA and publish a release;
#                       failed: open or update the failure issue
#   daily
#       retry Dependabot PRs left behind, open the monthly dev -> main PR when
#       due, run the tests on dev and act on the result as above
#
# Needs git, gh, jq and ssh (all on GitHub's runners), GH_TOKEN, GH_REPO, and
# AUTOMATION_KEY: the private half of the write deploy key (ci/setup-github.sh).
set -eu

: "${GH_TOKEN:?GH_TOKEN is not set}"
: "${GH_REPO:?GH_REPO is not set}"
: "${AUTOMATION_KEY:?AUTOMATION_KEY is not set: run ci/setup-github.sh once}"
ISSUE_TITLE="Tests on the dev branch failed"
SERVER="${GITHUB_SERVER_URL:-https://github.com}"
RUN_URL="$SERVER/$GH_REPO/actions/runs/${RUN_ID:-$GITHUB_RUN_ID}"
BOT="41898282+github-actions[bot]@users.noreply.github.com"
export GIT_AUTHOR_NAME="github-actions[bot]" GIT_AUTHOR_EMAIL="$BOT"
export GIT_COMMITTER_NAME="github-actions[bot]" GIT_COMMITTER_EMAIL="$BOT"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# push REFSPEC...: all or nothing, with the deploy key. Unlike GITHUB_TOKEN it
# may change workflow files, and what it pushes gets tested.
push() {
  if [ ! -f "$tmp/key" ]; then
    (umask 077 && printf '%s\n' "$AUTOMATION_KEY" > "$tmp/key")
    gh api meta --jq '.ssh_keys[] | "github.com " + .' > "$tmp/known_hosts"
  fi
  GIT_SSH_COMMAND="ssh -i $tmp/key -o IdentitiesOnly=yes -o UserKnownHostsFile=$tmp/known_hosts" \
    git push --quiet --atomic "git@github.com:$GH_REPO.git" "$@"
}

fetch() { git fetch --quiet origin "+refs/heads/$1:refs/remotes/origin/$1"; }
tip() { git rev-parse --verify --quiet "refs/remotes/origin/$1"; }
is_ancestor() { git merge-base --is-ancestor "$1" "$2"; }

# merge_into BASE SHA MESSAGE [git merge options]: merge SHA and push. Returns
# 1 on a conflict. Another job may push to BASE meanwhile: start again then.
merge_into() {
  base=$1 sha=$2 msg=$3
  shift 3
  for try in 1 2 3 4 5; do
    fetch "$base"
    if is_ancestor "$sha" "origin/$base"; then
      echo "$base already contains $sha"
      return 0
    fi
    rm -rf "$tmp/tree"
    git worktree prune
    git worktree add --quiet --detach "$tmp/tree" "origin/$base"
    git -C "$tmp/tree" merge --quiet "$@" -m "$msg" "$sha" || return 1
    if push "$(git -C "$tmp/tree" rev-parse HEAD):refs/heads/$base"; then
      echo "merged $sha into $base"
      return 0
    fi
    echo "push to $base refused (attempt $try)" >&2
    sleep $((try * 3))
  done
  echo "could not push to $base" >&2
  exit 1
}

# GitHub's API fails now and then (HTTP 502). Only for commands that just read.
retry() {
  for _ in 1 2 3 4 5; do
    "$@" && return 0
    sleep 20
  done
  return 1
}

# Number of the open PR from HEAD into BASE, or nothing.
open_pr() {
  gh pr list --state open --head "$1" --base "$2" --json number,isCrossRepository \
    --jq '[.[] | select(.isCrossRepository | not)][0].number // empty'
}

# Only our own: anyone can open an issue with that title in a public repository.
open_issue() {
  gh issue list --app github-actions --state open --limit 100 --json number,title |
    jq -r --arg t "$ISSUE_TITLE" '[.[] | select(.title == $t)][0].number // empty'
}

merge_dependabot() {
  branch=$1 sha=$2
  # gh shows Dependabot as app/dependabot. Same head as tested, or its own run
  # will come.
  pr=$(gh pr list --state open --head "$branch" --json number,title,headRefOid,baseRefName,author,isCrossRepository |
    jq -c --arg sha "$sha" '[.[] | select(.author.login == "app/dependabot" and .headRefOid == $sha
      and (.isCrossRepository | not) and (.baseRefName == "dev" or .baseRefName == "main"))][0] // empty')
  if [ -z "$pr" ]; then
    echo "no open Dependabot PR at $sha: nothing to merge"
    return 0
  fi
  n=$(printf '%s' "$pr" | jq -r .number)
  git fetch --quiet origin "$sha"
  if ! merge_into "$(printf '%s' "$pr" | jq -r .baseRefName)" "$sha" \
    "$(printf '%s' "$pr" | jq -r '"\(.title) (#\(.number))"')" --no-ff; then
    echo "PR #$n conflicts: Dependabot rebases it, and its new tests bring it back here"
    return 0
  fi
  # GitHub marks the PR merged by itself; only then is the branch useless.
  for _ in 1 2 3 4 5 6; do
    if [ "$(gh pr view "$n" --json state --jq .state)" = MERGED ]; then
      push ":refs/heads/$branch" || true
      return 0
    fi
    sleep 5
  done
}

# Dependabot PRs whose moment passed: tests green but not merged (a job here
# failed), or red only once (perhaps the network): one more try.
sweep_dependabot() {
  gh pr list --state open --author app/dependabot --limit 100 --json headRefName,headRefOid \
    --jq '.[] | "\(.headRefName) \(.headRefOid)"' > "$tmp/prs"
  while read -r branch sha; do
    run=$(gh run list --workflow tests.yml --commit "$sha" --event pull_request --limit 1 \
      --json databaseId,conclusion,attempt --jq '.[] | "\(.conclusion) \(.attempt) \(.databaseId)"')
    case "$run" in
      "success "*) merge_dependabot "$branch" "$sha" < /dev/null ;;
      "failure 1 "*) gh run rerun "${run##* }" --failed < /dev/null || true ;;
    esac
  done < "$tmp/prs"
}

sync_dev() {
  main=$1
  fetch main
  if [ "$(tip main)" != "$main" ]; then
    echo "main moved on; its own run will sync"
    return 0
  fi
  if ! fetch dev; then
    push "$main:refs/heads/dev"
    echo "created dev from main"
    return 0
  fi
  if ! merge_into dev "$main" "Merge main into dev"; then
    [ -n "$(open_pr main dev)" ] || gh pr create --base dev --head main --title "Sync main → dev" \
      --body "\`main\` and \`dev\` changed the same lines, and the automation does not resolve conflicts. Resolve them here and merge with **Create a merge commit**."
  fi
}

# Moves main to SHA, exactly the commit that was tested, and tags it.
promote() {
  sha=$1
  if ! is_ancestor origin/main "$sha"; then
    echo "dev lacks commits of main: bringing them in; the tests of that decide"
    sync_dev "$(tip main)"
    return 0
  fi
  # YYYY.MM.DD.N, N counting the releases of the day.
  git fetch --quiet --tags origin
  day=$(date -u +%Y.%m.%d)
  n=$(git tag --list "$day.*" | sed 's/.*\.//' | sort -n | tail -n 1)
  tag="$day.$((${n:-0} + 1))"
  push "$sha:refs/heads/main" "$sha:refs/tags/$tag"
  gh release create "$tag" --verify-tag --generate-notes --title "$tag"
  echo "main is now $sha ($tag)"
}

dev_passed() {
  n=$(open_issue)
  [ -z "$n" ] || gh issue close "$n" --comment "Passing again: $RUN_URL ($1)."
  fetch main
  if [ -n "$(open_pr dev main)" ]; then
    promote "$1"
  else
    echo "dev passed; no dev -> main PR open, so it waits for the monthly one"
  fi
}

dev_failed() {
  body="The tests failed on the dev branch, commit $1: $RUN_URL

Until \`dev\` passes again, nothing from it goes to \`main\`. This issue closes by itself."
  n=$(open_issue)
  # Edited, not commented on: one notification per problem, not one per day.
  if [ -n "$n" ]; then
    gh issue edit "$n" --body "$body"
  else
    gh issue create --title "$ISSUE_TITLE" --body "$body"
  fi
}

dev_result() {
  fetch dev
  # An older run must not overwrite what a newer one reported.
  if [ "$(tip dev)" != "$1" ]; then
    echo "dev moved on; its own run will report"
    return 0
  fi
  case "$2" in
    success) dev_passed "$1" ;;
    failure) dev_failed "$1" ;;
    *) echo "tests on dev ended as '$2': a newer run took over" ;;
  esac
}

# Once per calendar month, on the first day dev has something new. The last
# release tells when that was, so a schedule GitHub skipped loses nothing.
open_monthly_pr() {
  if git diff --quiet origin/main origin/dev; then
    echo "dev has the same files as main"
    return 0
  fi
  git fetch --quiet --tags origin
  if [ -n "$(git tag --list "*$(date -u +%Y.%m).*")" ]; then
    echo "main was already updated this month"
    return 0
  fi
  [ -z "$(open_pr dev main)" ] || return 0
  gh pr create --base main --head dev --title "Monthly update: dev → main" --body "Opened by the automation, which now tests all of \`dev\`.

- **Passed:** \`main\` moves to the tested commit, this PR closes as *merged* and a release comes out listing what changed.
- **Failed:** this PR stays open. Fix \`dev\`; as soon as its tests pass, the rest happens by itself.

If you would rather have nothing go to \`main\` now, close the PR (it is opened again the next day)."
}

daily() {
  # In a public repository GitHub turns schedules off after 60 days without
  # activity; enabling the workflow again restarts that count.
  gh api -X PUT "repos/$GH_REPO/actions/workflows/dev-flow.yml/enable"
  sweep_dependabot
  fetch main
  fetch dev || { sync_dev "$(tip main)"; return 0; }
  open_monthly_pr

  # Waited for here: a run started with GITHUB_TOKEN triggers no workflow_run
  # when it ends.
  runs() { gh run list --workflow tests.yml --branch dev --event workflow_dispatch --limit 1 --json databaseId --jq '.[0].databaseId // 0'; }
  last=$(retry runs)
  gh workflow run tests.yml --ref dev
  id=$last
  for _ in 1 2 3 4 5 6 7 8 9 10 11 12; do
    sleep 5
    id=$(retry runs)
    [ "$id" = "$last" ] || break
  done
  [ "$id" != "$last" ] || { echo "the tests on dev did not start" >&2; exit 1; }
  retry gh run watch "$id" --interval 20 >/dev/null
  RUN_URL="$SERVER/$GH_REPO/actions/runs/$id"
  result=$(retry gh run view "$id" --json headSha,conclusion --jq '"\(.headSha) \(.conclusion)"')
  echo "tests on dev: $result ($RUN_URL)"
  dev_result "${result% *}" "${result#* }"
}

after_tests() {
  case "$1 $3" in
    "dev "*) dev_result "$2" "$3" ;;
    "main success") sync_dev "$2" ;;
    "dependabot/"*" success") merge_dependabot "$1" "$2" ;;
    *) echo "nothing to do for $1: $3" ;;
  esac
}

case "${1:-}" in
  after-tests) after_tests "$2" "$3" "$4" ;;
  daily) daily ;;
  *) echo "usage: $0 after-tests BRANCH SHA RESULT | daily" >&2; exit 2 ;;
esac
