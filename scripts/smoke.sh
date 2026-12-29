#!/usr/bin/env bash
# Run the real-upstream smoke test against a running freetoken instance.
#
#   GROQ_API_KEY=... CEREBRAS_API_KEY=... OPENROUTER_API_KEY=... ./scripts/smoke.sh
#
# Any subset of the three keys may be set; missing providers are skipped.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ -z "${GROQ_API_KEY:-}" && -z "${CEREBRAS_API_KEY:-}" && -z "${OPENROUTER_API_KEY:-}" ]]; then
  echo "Set at least one of GROQ_API_KEY, CEREBRAS_API_KEY, OPENROUTER_API_KEY first." >&2
  echo "Example: GROQ_API_KEY=gsk_... ./scripts/smoke.sh" >&2
  exit 2
fi

exec go run ./cmd/smoke "$@"
