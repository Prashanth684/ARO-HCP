#!/usr/bin/env bash
# Run the staged personal-environment helper from the repository root.
set -euo pipefail
repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo_root"
exec go run ./test/cmd/hcp-dev "$@"
