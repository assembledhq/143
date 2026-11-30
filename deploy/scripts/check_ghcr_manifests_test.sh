#!/usr/bin/env bash
set -euo pipefail
python3 -B "$(dirname "$0")/check_ghcr_manifests_test.py"
