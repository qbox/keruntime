#!/usr/bin/env bash
set -euo pipefail

# This fixture is needed by integration tests that actually boot EdgeCore.
# Unit tests should own their own configuration without touching this path.
[[ "${GITHUB_ACTIONS:-}" == true ]]
sudo install -d -m 0755 /home/qboxserver
if ! sudo test -e /home/qboxserver/.miku-nodeid; then
  printf '%s\n' '417c1b1a-e1b5-4fac-8575-e31c44e80588' |
    sudo tee /home/qboxserver/.miku-nodeid >/dev/null
  sudo chmod 0644 /home/qboxserver/.miku-nodeid
fi
