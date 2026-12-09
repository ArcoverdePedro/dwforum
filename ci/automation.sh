#!/bin/sh
# GitLab automation run by the CI jobs that hold AUTOMATION_TOKEN.
#
#   dev-passed  dev is green: close the failure issue, open or update the
#               dev -> main MR (only if dev's tree differs from main's)
#   dev-failed  dev is red: open the failure issue, or comment on it
#   sync-dev    on main: bring main into dev (fast-forward or merge commit)
#
# Needs git, curl and jq. The token goes in a header, never in a URL or in
# the log; curl runs without -v.
set -eu

: "${AUTOMATION_TOKEN:?AUTOMATION_TOKEN is not set (masked, protected, environment scope automation)}"
ISSUE_TITLE="Testes da branch dev falharam"
PIPELINE="$CI_PIPELINE_URL"

# api METHOD PATH [JSON]: one call to this project's REST API.
api() {
  url="$CI_API_V4_URL/projects/$CI_PROJECT_ID$2"
  if [ $# -gt 2 ]; then
    printf '%s' "$3" | curl -sS --fail-with-body -X "$1" -H "PRIVATE-TOKEN: $AUTOMATION_TOKEN" \
      -H "Content-Type: application/json" --data-binary @- "$url"
  else
    curl -sS --fail-with-body -X "$1" -H "PRIVATE-TOKEN: $AUTOMATION_TOKEN" "$url"
  fi
}

# IID of the open failure issue, or nothing.
open_issue() {
  api GET "/issues?state=opened&in=title&search=$(jq -rn --arg s "$ISSUE_TITLE" '$s|@uri')" |
    jq -r --arg t "$ISSUE_TITLE" '[.[] | select(.title == $t)][0].iid // empty'
}

close_issue() {
  iid=$(open_issue)
  [ -n "$iid" ] || return 0
  api POST "/issues/$iid/notes" "$(jq -n --arg b "Voltou a passar: $PIPELINE ($CI_COMMIT_SHORT_SHA)." '{body: $b}')" >/dev/null
  api PUT "/issues/$iid" '{"state_event": "close"}' >/dev/null
  echo "closed issue #$iid"
}

# An older pipeline must not overwrite what a newer one reported.
require_dev_tip() {
  tip=$(api GET /repository/branches/dev | jq -r .commit.id)
  if [ "$tip" != "$CI_COMMIT_SHA" ]; then
    echo "dev moved on to $tip; its own pipeline will report"
    exit 0
  fi
}

dev_passed() {
  require_dev_tip
  close_issue
  git fetch --quiet origin +refs/heads/main:refs/remotes/origin/main
  # Compare trees, not commits: after a sync dev has merge commits that main
  # lacks, but nothing to review.
  if git diff --quiet origin/main HEAD; then
    echo "dev has the same files as main: no MR needed"
    return 0
  fi
  commits=$(git log --no-merges --format='- %h %s' origin/main..HEAD)
  body=$(cat <<EOF
Atualizações testadas na branch \`dev\`.

**Pipeline:** $PIPELINE

**Commits:**
$commits

---
- Use **merge commit** (não squash): a \`dev\` e a \`main\` precisam manter o mesmo histórico.
- Depois do merge, **atualize o servidor à mão**: \`cd /opt/dwforum && sudo git pull && sudo deploy/update.sh\`
EOF
)
  mr=$(api GET "/merge_requests?state=opened&source_branch=dev&target_branch=main" | jq -r '.[0].iid // empty')
  if [ -n "$mr" ]; then
    api PUT "/merge_requests/$mr" "$(jq -n --arg d "$body" '{description: $d}')" >/dev/null
    echo "updated MR !$mr"
  else
    mr=$(api POST /merge_requests "$(jq -n --arg d "$body" '{
      source_branch: "dev", target_branch: "main",
      title: "Atualizações da dev", description: $d,
      remove_source_branch: false, squash: false}')" | jq -r .iid)
    echo "opened MR !$mr"
  fi
}

dev_failed() {
  require_dev_tip
  text="O pipeline $PIPELINE falhou no commit $CI_COMMIT_SHORT_SHA ($CI_COMMIT_TITLE)."
  iid=$(open_issue)
  if [ -n "$iid" ]; then
    api POST "/issues/$iid/notes" "$(jq -n --arg b "Falhou de novo. $text" '{body: $b}')" >/dev/null
    echo "commented on issue #$iid"
  else
    iid=$(api POST /issues "$(jq -n --arg t "$ISSUE_TITLE" --arg d "$text

Enquanto esta issue estiver aberta, o MR \`dev → main\` não é atualizado. Ela fecha sozinha quando a \`dev\` voltar a passar." \
      '{title: $t, description: $d}')" | jq -r .iid)
    echo "opened issue #$iid"
  fi
}

# Pushes with the token. Credentials go in a header, so they are not stored
# in .git/config and do not show in the remote URL.
push() {
  auth=$(printf 'oauth2:%s' "$AUTOMATION_TOKEN" | base64 | tr -d '\n')
  git -c http.extraHeader="Authorization: Basic $auth" \
    push --quiet "$CI_SERVER_URL/$CI_PROJECT_PATH.git" "$@"
}

sync_dev() {
  main=$CI_COMMIT_SHA
  if ! git ls-remote --exit-code --heads origin dev >/dev/null; then
    # main was tested by this pipeline: nothing new to test on dev.
    push -o ci.skip "$main:refs/heads/dev"
    echo "created dev from main"
    return 0
  fi
  git fetch --quiet origin +refs/heads/dev:refs/remotes/origin/dev
  if git merge-base --is-ancestor "$main" origin/dev; then
    echo "dev already contains main"
  elif git merge-base --is-ancestor origin/dev "$main"; then
    # Usually right after the dev -> main MR is merged. The commit was just
    # tested on main, so skip the dev pipeline: this is where the cycle stops.
    push -o ci.skip "$main:refs/heads/dev"
    echo "fast-forwarded dev to main"
    close_issue
  else
    # Both moved: a real merge, pushed normally so dev tests the result.
    git config user.name "dwforum automation"
    git config user.email "automation@noreply.invalid"
    git checkout --quiet -B dev origin/dev
    if ! git merge --no-edit -m "Merge branch 'main' into dev" "$main"; then
      echo "main and dev conflict: merge main into dev by hand" >&2
      exit 1
    fi
    push HEAD:refs/heads/dev
    echo "merged main into dev"
  fi
}

case "${1:-}" in
  dev-passed) dev_passed ;;
  dev-failed) dev_failed ;;
  sync-dev) sync_dev ;;
  *) echo "usage: $0 dev-passed | dev-failed | sync-dev" >&2; exit 2 ;;
esac
