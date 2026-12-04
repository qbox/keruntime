#!/usr/bin/env bash
set -euo pipefail

# The legacy EdgeCore uses CRI v1alpha2. Current runner Docker keeps its own
# containerd. Start a separate compatible daemon only for these test clients.
[[ "${GITHUB_ACTIONS:-}" == true ]]
[[ "$(uname -s)-$(uname -m)" == Linux-x86_64 ]]
"$(dirname "${BASH_SOURCE[0]}")/ci-edge-node-id.sh"

version=1.7.36
archive="containerd-${version}-linux-amd64.tar.gz"
digest=8397454e64fe81d893d26e10f8e393810c15c8ce5b50f6d34bbf1a4d87bfa023
directory="$(mktemp -d "${RUNNER_TEMP:?}/ke-cri.XXXXXX")"
socket="$directory/cri.sock"

curl --fail --silent --show-error --location --retry 3 \
  "https://github.com/containerd/containerd/releases/download/v${version}/${archive}" \
  --output "$directory/$archive"
printf '%s  %s\n' "$digest" "$directory/$archive" | sha256sum --check
tar -xzf "$directory/$archive" -C "$directory"

# Do not inherit the host's Docker-facing config, which may disable CRI.
printf 'version = 2\n' > "$directory/config.toml"
sudo systemd-run --unit=kubeedge-ci-containerd \
  --setenv="PATH=$directory/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
  "$directory/bin/containerd" --config "$directory/config.toml" --root "$directory/root" --state "$directory/state" --address "$socket"

for attempt in {1..30}; do
  if sudo "$directory/bin/ctr" --address "$socket" plugins ls |
      awk '$1=="io.containerd.grpc.v1" && $2=="cri" && $NF=="ok" {ok=1} END {exit !ok}'; then
    printf 'E2E_CRI_SOCKET=%s\n' "$socket" >> "${GITHUB_ENV:?}"
    exit 0
  fi
  sleep 1
done

sudo "$directory/bin/ctr" --address "$socket" plugins ls || true
sudo journalctl -u kubeedge-ci-containerd -n 60 --no-pager
exit 1
