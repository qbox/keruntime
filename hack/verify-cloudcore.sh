#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

viaduct=(github.com/kubeedge/viaduct/pkg/conn github.com/kubeedge/viaduct/pkg/server)
for package in "${viaduct[@]}"; do
  resolved="$(go list -mod=vendor -f '{{.Dir}}' "$package")"
  staged="staging/src/${package}"
  if ! [[ "$resolved" -ef "$staged" ]]; then
    printf 'expected %s to resolve to %s, got %s\n' "$package" "$staged" "$resolved" >&2
    exit 1
  fi
  printf 'verified %s uses the staging sources\n' "$package"
done

go build -mod=vendor ./cloud/...
# The separate cloud/test/integration suites need an API server, assets and CRDs.
# The vendor-backed EdgeCore v1alpha2 config test needs a host node-ID directory.
# Neither is part of this standalone CloudCore gate.
shared_packages="$(go list -mod=vendor ./pkg/... | grep -v '/edgecore/v1alpha2/validation$')"
go test -mod=vendor ./cloud/cmd/... ./cloud/pkg/... $shared_packages "${viaduct[@]}"
go vet -mod=vendor ./cloud/... ./pkg/... "${viaduct[@]}"
