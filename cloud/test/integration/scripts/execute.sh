#!/bin/bash

# Copyright 2022 The KubeEdge Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd -P)"
ENVTEST_BIN_DIR="${KUBEBUILDER_ASSETS:-}"
if [[ -z "$ENVTEST_BIN_DIR" ]]; then
    version=v1.24.2
    archive="envtest-${version}-$(go env GOOS)-$(go env GOARCH).tar.gz"
    release="https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-${version}"
    temp_dir="$(mktemp -d)"
    trap 'rm -rf "$temp_dir"' EXIT

    curl -fsSL --retry 3 "$release/$archive" -o "$temp_dir/$archive"
    curl -fsSL --retry 3 "$release/$archive.sha512" -o "$temp_dir/$archive.sha512"
    expected="$(awk '{print $1}' "$temp_dir/$archive.sha512")"
    actual="$(shasum -a 512 "$temp_dir/$archive" | awk '{print $1}')"
    if [[ -z "$expected" || "$actual" != "$expected" ]]; then
        echo "envtest archive checksum did not match" >&2
        exit 1
    fi

    tar -xzf "$temp_dir/$archive" -C "$temp_dir"
    apiserver="$(find "$temp_dir" -type f -name kube-apiserver -print -quit)"
    if [[ -z "$apiserver" ]]; then
        echo "envtest archive does not contain kube-apiserver" >&2
        exit 1
    fi
    ENVTEST_BIN_DIR="$(dirname "$apiserver")"
fi

cd "$ROOT_DIR"
package=github.com/kubeedge/kubeedge/cloud/test/integration/controllermanager
ldflags="-X '$package.appsCRDDirectoryPath=$ROOT_DIR/build/crds/apps' -X '$package.envtestBinDir=$ENVTEST_BIN_DIR'"
go test -mod=vendor -count=1 -v -ldflags "$ldflags" "./cloud/test/integration/controllermanager"
