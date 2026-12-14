#!/bin/sh
# GitHub automation run by .github/workflows/dev-flow.yml.
#
#   dev-passed SHA  tests passed on dev at SHA: close the failure issue, open
#                   or update the dev -> main PR (only if dev's tree differs
#                   from main's)
#   dev-failed SHA  tests failed on dev at SHA: open the failure issue, or
#                   comment on it
#   sync-dev SHA    tests passed on main at SHA: bring main into dev through
#                   a PR merged at once (creates dev the first time)
#   merge-dependabot BRANCH SHA
#                   tests passed on a PR from BRANCH at SHA: merge it into dev
#                   if Dependabot opened it and dependabot-automerge.yml
#                   labelled it automerge (GitHub Free has no auto-merge)
#   retest-dev      daily: run the tests on dev when its tip was not tested
#                   yet (merges done by GitHub's own token start no workflow),
#                   and every Thursday in any case
#
# Needs git, gh and jq (all on GitHub's runners), GH_TOKEN and GH_REPO.
set -eu

: "${GH_TOKEN:?GH_TOKEN is not set}"
: "${GH_REPO:?GH_REPO is not set}"
ISSUE_TITLE="Testes da branch dev falharam"
RUN_URL="${GITHUB_SERVER_URL:-https://github.com}/$GH_REPO/actions/runs/${RUN_ID:-$GITHUB_RUN_ID}"

# The branch's tip, or nothing if it does not exist. Only on success: on a
# 404, gh prints the error body to stdout and skips --jq.
branch_sha() {
  if sha=$(gh api "repos/$GH_REPO/branches/$1" --jq .commit.sha 2>/dev/null); then
    echo "$sha"
  fi
}

# Number of the open failure issue, or nothing.
open_issue() {
  gh issue list --state open --search "in:title \"$ISSUE_TITLE\"" --json number,title |
    jq -r --arg t "$ISSUE_TITLE" '[.[] | select(.title == $t)][0].number // empty'
}

close_issue() {
  n=$(open_issue)
  [ -n "$n" ] || return 0
  gh issue close "$n" --comment "Voltou a passar: $RUN_URL ($1)."
  echo "closed issue #$n"
}

# An older run must not overwrite what a newer one reported.
require_dev_tip() {
  tip=$(branch_sha dev)
  if [ "$tip" != "$1" ]; then
    echo "dev moved on to $tip; its own run will report"
    exit 0
  fi
}

fetch() { git fetch --quiet origin "+refs/heads/$1:refs/remotes/origin/$1"; }

dev_passed() {
  require_dev_tip "$1"
  close_issue "$1"
  fetch main
  fetch dev
  # Compare trees, not commits: after a sync dev has merge commits that main
  # lacks, but nothing to review.
  if git diff --quiet origin/main origin/dev; then
    echo "dev has the same files as main: no PR needed"
    return 0
  fi
  commits=$(git log --no-merges --format='- %h %s' origin/main..origin/dev)
  body=$(cat <<EOF
Atualizações testadas na branch \`dev\`.

**Testes:** $RUN_URL

**Commits:**
$commits

---
- Use **Create a merge commit** (não squash nem rebase): a \`dev\` e a \`main\` precisam manter o mesmo histórico.
- Depois do merge, **atualize o servidor à mão**: \`cd /opt/dwforum && sudo git pull && sudo deploy/update.sh\`
EOF
)
  pr=$(gh pr list --state open --base main --head dev --json number --jq '.[0].number // empty')
  if [ -n "$pr" ]; then
    gh pr edit "$pr" --body "$body" >/dev/null
    echo "updated PR #$pr"
  else
    gh pr create --base main --head dev --title "Atualizações da dev" --body "$body"
  fi
}

dev_failed() {
  require_dev_tip "$1"
  text="Os testes falharam na branch dev, commit $1: $RUN_URL"
  n=$(open_issue)
  if [ -n "$n" ]; then
    gh issue comment "$n" --body "Falhou de novo. $text"
    echo "commented on issue #$n"
  else
    gh issue create --title "$ISSUE_TITLE" --body "$text

Enquanto esta issue estiver aberta, o PR \`dev → main\` não é atualizado. Ela fecha sozinha quando a \`dev\` voltar a passar."
  fi
}

sync_dev() {
  main=$1
  if [ "$(branch_sha main)" != "$main" ]; then
    echo "main moved on; its own run will sync"
    return 0
  fi
  if [ -z "$(branch_sha dev)" ]; then
    gh api "repos/$GH_REPO/git/refs" -f ref=refs/heads/dev -f sha="$main" >/dev/null
    echo "created dev from main"
    return 0
  fi
  fetch dev
  if git merge-base --is-ancestor "$main" origin/dev; then
    echo "dev already contains main"
    return 0
  fi
  # Through a PR, not a push: dev only takes commits whose tests passed, and
  # these just passed on main.
  pr=$(gh pr list --state open --base dev --head main --json number --jq '.[0].number // empty')
  if [ -z "$pr" ]; then
    url=$(gh pr create --base dev --head main --title "Sincronizar main → dev" \
      --body "Traz para a \`dev\` o que entrou na \`main\`. Feito pela automação; testes da main: $RUN_URL")
    pr=${url##*/}
  fi
  if ! gh pr merge "$pr" --merge; then
    echo "could not merge PR #$pr (conflict?): merge main into dev by hand" >&2
    exit 1
  fi
  echo "merged main into dev (PR #$pr)"
}

merge_dependabot() {
  branch=$1 sha=$2
  # gh shows Dependabot as app/dependabot.
  pr=$(gh pr list --state open --base dev --head "$branch" --json number,headRefOid,author,labels |
    jq -r --arg sha "$sha" '[.[] | select(.author.login == "app/dependabot" or .author.login == "dependabot[bot]")
      | select(.headRefOid == $sha) | select(any(.labels[]; .name == "automerge"))][0].number // empty')
  if [ -z "$pr" ]; then
    echo "no open, labelled Dependabot PR into dev at $sha: nothing to merge"
    return 0
  fi
  # --match-head-commit: refused if a commit came in after these tests.
  gh pr merge "$pr" --merge --match-head-commit "$sha"
  echo "merged Dependabot PR #$pr into dev"
}

retest_dev() {
  dev=$(branch_sha dev)
  [ -n "$dev" ] || { echo "no dev branch yet"; return 0; }
  # Thursdays always: new CVEs and new Alpine packages appear without any
  # change in the repository.
  if [ "$(date -u +%u)" != 4 ]; then
    fetch main
    fetch dev
    if git diff --quiet origin/main origin/dev; then
      echo "dev has the same files as main, which is tested on every merge"
      return 0
    fi
    # A failed tip counts as tested too: it stays failed until dev changes,
    # and testing it again every day would only repeat the issue comment.
    # A cancelled run does not count.
    tested=$(gh run list --workflow tests.yml --branch dev --commit "$dev" --json conclusion \
      --jq '[.[] | select(.conclusion == "success" or .conclusion == "failure")] | length')
    if [ "$tested" -gt 0 ]; then
      echo "dev $dev was already tested"
      return 0
    fi
  fi
  gh workflow run tests.yml --ref dev
  echo "started the tests on dev $dev"
}

case "${1:-}" in
  dev-passed) dev_passed "$2" ;;
  dev-failed) dev_failed "$2" ;;
  sync-dev) sync_dev "$2" ;;
  merge-dependabot) merge_dependabot "$2" "$3" ;;
  retest-dev) retest_dev ;;
  *) echo "usage: $0 dev-passed SHA | dev-failed SHA | sync-dev SHA | merge-dependabot BRANCH SHA | retest-dev" >&2; exit 2 ;;
esac
