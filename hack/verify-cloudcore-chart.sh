#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
chart=manifests/charts/cloudcore
configmap=templates/configmap_cloudcore.yaml
hub=cloudCore.modules.cloudHub
catalog=(--set "$hub.domainCertificateSyncNamespace=cert-catalog")
sources=(--set "$hub.domainCertificateSyncSourceNamespaces[0]=app-certs")

render() {
  helm template smoke "$chart" --show-only "$configmap" "$@"
}

expect_failure() {
  local expected="$1" result
  shift
  if result="$(render "$@" 2>&1)"; then
    printf 'expected Helm to reject %s\n' "$*" >&2
    return 1
  fi
  if [[ "$result" != *"$expected"* ]]; then
    printf 'expected Helm error containing %s, got:\n%s\n' "$expected" "$result" >&2
    return 1
  fi
}

render >/dev/null
for quota in 0 32; do
  render "${catalog[@]}" "${sources[@]}" --set "$hub.domainCertificateSyncMaxRoutes=$quota" >/dev/null
done
expect_failure 'non-empty namespace list' "${catalog[@]}"
expect_failure 'non-empty namespace list' "${catalog[@]}" --set-string "$hub.domainCertificateSyncSourceNamespaces=app-certs"
expect_failure 'duplicate namespaces' "${catalog[@]}" "${sources[@]}" --set "$hub.domainCertificateSyncSourceNamespaces[1]=app-certs"
expect_failure 'DNS-1123 namespace labels' "${catalog[@]}" --set "$hub.domainCertificateSyncSourceNamespaces[0]=Invalid"
for quota in 31 -1 32.5 bad 9223372036854775808; do
  expect_failure 'zero or an integer of at least 32' "${catalog[@]}" "${sources[@]}" --set-string "$hub.domainCertificateSyncMaxRoutes=$quota"
done
printf 'CloudCore Helm configuration checks passed\n'
