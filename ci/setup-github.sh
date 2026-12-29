#!/bin/sh
# GitHub settings the automation needs (README, "Configuração no GitHub"). Run
# once from your machine, logged in to gh as the owner; running it again only
# puts back what changed.
#   ci/setup-github.sh               everything
#   ci/setup-github.sh --rotate-key  also replace the automation's key
set -eu
R=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
KEY_TITLE=dwforum-automation
api() { gh api "$@" >/dev/null; }

echo "--- $R: merges and Actions"
api -X PATCH "repos/$R" -F allow_merge_commit=true -F allow_squash_merge=false -F allow_rebase_merge=false
api -X PUT "repos/$R/actions/permissions/workflow" \
  -f default_workflow_permissions=read -F can_approve_pull_request_reviews=true
# Workflows of a stranger's PR run only after your click.
api -X PUT "repos/$R/actions/permissions/fork-pr-contributor-approval" -f approval_policy=all_external_contributors

echo "--- security features"
api -X PUT "repos/$R/vulnerability-alerts"
api -X PUT "repos/$R/automated-security-fixes"
api -X PUT "repos/$R/private-vulnerability-reporting"
api -X PATCH "repos/$R" --input - <<'JSON'
{"security_and_analysis": {"secret_scanning": {"status": "enabled"},
  "secret_scanning_push_protection": {"status": "enabled"}}}
JSON
api -X PATCH "repos/$R/code-scanning/default-setup" -f state=configured

echo "--- main and dev: no deletion, no force push"
if ! gh api "repos/$R/rulesets" --jq '.[].name' | grep -qx protect-history; then
  api -X POST "repos/$R/rulesets" --input - <<'JSON'
{"name": "protect-history", "target": "branch", "enforcement": "active",
 "conditions": {"ref_name": {"include": ["refs/heads/main", "refs/heads/dev"], "exclude": []}},
 "rules": [{"type": "deletion"}, {"type": "non_fast_forward"}]}
JSON
fi

echo "--- automation environment, readable only by jobs on main"
api -X PUT "repos/$R/environments/automation" --input - <<'JSON'
{"deployment_branch_policy": {"protected_branches": false, "custom_branch_policies": true}}
JSON
policies="repos/$R/environments/automation/deployment-branch-policies"
if ! gh api "$policies" --jq '.branch_policies[].name' | grep -qx main; then
  api -X POST "$policies" -f name=main -f type=branch
fi

old=$(gh api "repos/$R/keys" --jq ".[] | select(.title == \"$KEY_TITLE\") | .id")
if [ "${1:-}" = --rotate-key ] || [ -z "$old" ] ||
  ! gh secret list --env automation | grep -q '^AUTOMATION_KEY'; then
  echo "--- new deploy key (write)"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  ssh-keygen -q -t ed25519 -N '' -C "$KEY_TITLE" -f "$tmp/key"
  gh secret set AUTOMATION_KEY --env automation < "$tmp/key"
  api -X POST "repos/$R/keys" -f title="$KEY_TITLE" -f key="$(cat "$tmp/key.pub")" -F read_only=false
  for id in $old; do api -X DELETE "repos/$R/keys/$id"; done
fi
echo "setup: ok"
