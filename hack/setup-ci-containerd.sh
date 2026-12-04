#!/usr/bin/env bash
set -euo pipefail

: "${RUNNER_TEMP:?Run this script on a GitHub-hosted test runner}"
: "${GITHUB_ENV:?GitHub Actions environment file required}"
test "$(uname -sm)" = 'Linux x86_64'

# EdgeCore and keadm still use CRI v1alpha2. Keep their test daemon separate
# from the runner's current containerd, which Docker and kind continue to use.
dir="$(mktemp -d "$RUNNER_TEMP/keruntime-cri.XXXXXX")"
socket=/run/keruntime-ci/containerd.sock
version=1.7.36
archive="containerd-$version-linux-amd64.tar.gz"
curl -fsSL --retry 3 "https://github.com/containerd/containerd/releases/download/v$version/$archive" -o "$dir/$archive"
printf '8397454e64fe81d893d26e10f8e393810c15c8ce5b50f6d34bbf1a4d87bfa023  %s\n' "$dir/$archive" | sha256sum -c -
tar -xzf "$dir/$archive" -C "$dir"

cni=cni-plugins-linux-amd64-v1.6.2.tgz
curl -fsSL --retry 3 "https://github.com/containernetworking/plugins/releases/download/v1.6.2/$cni" -o "$dir/$cni"
printf 'b8e811578fb66023f90d2e238d80cec3bdfca4b44049af74c374d4fae0f9c090  %s\n' "$dir/$cni" | sha256sum -c -
sudo install -d /opt/cni/bin /run/keruntime-ci
sudo tar -xzf "$dir/$cni" -C /opt/cni/bin
mkdir -p "$dir/cni"
cat > "$dir/cni/10-keruntime.conflist" <<'CONFIG'
{
  "cniVersion": "0.4.0",
  "name": "keruntime-ci",
  "plugins": [
    {"type": "bridge", "bridge": "keci0", "isGateway": true, "ipMasq": true,
     "ipam": {"type": "host-local", "subnet": "10.88.0.0/16",
              "routes": [{"dst": "0.0.0.0/0"}]}},
    {"type": "portmap", "capabilities": {"portMappings": true}}
  ]
}
CONFIG
cat > "$dir/containerd.toml" <<CONFIG
version = 2
[plugins."io.containerd.grpc.v1.cri".cni]
  conf_dir = "$dir/cni"
[plugins."io.containerd.grpc.v1.cri".containerd]
  default_runtime_name = "runc"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
  # The legacy keadm bootstrap requests a cgroupfs path before EdgeCore starts.
  SystemdCgroup = false
CONFIG

# The vendored node-ID provider uses this path before EdgeCore reads its
# configuration. Give test binaries a readable identity on the CI runner.
printf 'ci-edge-node\n' > "$dir/nodeid"
sudo install -D -m 0644 "$dir/nodeid" /home/qboxserver/.miku-nodeid
sudo systemd-run --unit=keruntime-test-containerd --property=Delegate=yes \
  --setenv="PATH=$dir/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
  "$dir/bin/containerd" --config "$dir/containerd.toml" --root "$dir/root" \
  --state /run/keruntime-ci/state --address "$socket"

for attempt in {1..30}; do
  if sudo "$dir/bin/ctr" --address "$socket" plugins ls 2>/dev/null |
    grep -Eq '^io\.containerd\.grpc\.v1[[:space:]]+cri[[:space:]].*[[:space:]]ok[[:space:]]*$'; then
    printf 'KUBEEDGE_CI_CONTAINERD_ADDRESS=%s\nKUBEEDGE_CI_CTR=%s\n' "$socket" "$dir/bin/ctr" >> "$GITHUB_ENV"
    exit 0
  fi
  sleep 1
done

sudo journalctl -u keruntime-test-containerd --no-pager -n 80
exit 1
