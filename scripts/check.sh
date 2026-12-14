#!/usr/bin/env bash
# Static checks and unit tests. The pre-commit hook and the CI job `check`
# both run this script, so a commit that passes here passes there.
# Locally a missing tool is skipped with a warning; in CI (CI=true) it fails.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() { echo "check: $*" >&2; exit 1; }
have() {
  command -v "$1" >/dev/null && return 0
  [ "${CI:-}" = true ] && fail "$1 is not installed"
  echo "check: $1 not installed, skipping $2" >&2
  return 1
}

echo "--- no external URLs in pages"
# Pages must never load anything from outside the onion.
if grep -rnE 'https?://' templates static; then
  fail "external URL in templates/static"
fi

echo "--- no secrets or data files in git"
# Secrets, databases, onion keys and backups must never be committed.
forbidden='(^|/)(\.env|hostname|hs_ed25519_[a-z_]+)$|\.(db|db-wal|db-shm|db-journal|tgz|pem|key)$'
if git ls-files | grep -E "$forbidden"; then
  fail "the files above must not be in git"
fi

echo "--- shell scripts"
scripts=(scripts/*.sh ci/*.sh deploy/update.sh tor/start.sh .githooks/pre-commit)
for f in "${scripts[@]}"; do
  case "$(head -n1 "$f")" in
    *bash*) bash -n "$f" ;;
    *) sh -n "$f" ;;
  esac
done
if have shellcheck "shellcheck"; then
  shellcheck "${scripts[@]}"
fi

if have go "gofmt, go vet and tests"; then
  echo "--- gofmt"
  unformatted=$(gofmt -l .)
  [ -z "$unformatted" ] || fail "not gofmt-formatted: $unformatted"
  echo "--- go vet"
  go vet ./...
  echo "--- go test -race"
  # -race needs cgo (a C compiler).
  CGO_ENABLED=1 go test -race -count=1 ./...
fi
# CI runs golangci-lint in its own job (lint:go), with its own image.
if command -v golangci-lint >/dev/null; then
  echo "--- golangci-lint"
  golangci-lint run ./...
elif [ "${CI:-}" != true ]; then
  echo "check: golangci-lint not installed, skipping it" >&2
fi
echo "check: ok"
