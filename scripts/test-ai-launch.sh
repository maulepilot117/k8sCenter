#!/usr/bin/env bash
# This entry point never accepts an ambient cluster or a production database.
set -euo pipefail
cd "$(dirname "$0")/.."
exec python3 scripts/ai-launch.py "$@"
