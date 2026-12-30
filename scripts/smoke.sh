#!/usr/bin/env bash
# Run the platform smoke test against a running freetoken instance.
#
#   ./scripts/smoke.sh
#
# The upstream keys live in the platform key pool (admin console -> Channels /
# Platform keys); the smoke account only registers, mints a platform token and
# calls the models exposed by GET /v1/models.
set -euo pipefail

cd "$(dirname "$0")/.."

exec go run ./cmd/smoke "$@"
