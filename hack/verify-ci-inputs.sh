#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
base="${1:-}"
# GitHub can report the old base SHA in the PR payload even though it
# checked out a newer synthetic merge commit. Diff its actual first parent.
if [[ "${GITHUB_EVENT_NAME:-}" == pull_request && "${GITHUB_REF:-}" == refs/pull/*/merge ]]; then
  base="$(git rev-parse HEAD^1)"
elif ! git cat-file -e "${base}^{commit}" 2>/dev/null; then
  base="$(git rev-parse HEAD^)"
fi
base="$(git merge-base "$base" HEAD)"

git diff --check "$base" HEAD

unformatted=()
while IFS= read -r -d '' file; do
  if [[ "$file" != vendor/* ]] && [[ -n "$(gofmt -l "$file")" ]]; then
    unformatted+=("$file")
  fi
done < <(git diff --diff-filter=ACMR --name-only -z "$base" HEAD -- '*.go')
if (( ${#unformatted[@]} )); then
  printf 'Run gofmt on:\n' >&2
  printf '%s\n' "${unformatted[@]}" >&2
  exit 1
fi

make verify-golang
hack/make-rules/version.sh >/dev/null
# The fork includes private modules in vendor/. Public PR runners can verify
# their checked-in dependency graph without fetching them from GitHub.
GOPROXY=off go list -mod=vendor -deps -test ./... >/dev/null

if [[ -n "$(git diff --name-only "$base" HEAD -- go.mod go.sum vendor LICENSES ':(glob)staging/**/go.mod' ':(glob)staging/**/go.sum')" ]]; then
  make verify-vendor verify-vendor-licenses
fi
if [[ -n "$(git diff --name-only "$base" HEAD -- pkg/apis/devices pkg/apis/apps pkg/apis/reliablesyncs pkg/apis/rules pkg/apis/policy pkg/apis/operations pkg/client build/crds)" ]]; then
  make verify-codegen verify-crds
fi
