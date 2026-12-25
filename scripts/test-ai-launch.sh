#!/usr/bin/env bash
# This entry point never accepts an ambient cluster or a production database.
# CI exercises both worker-disabled pause controls and real monitor admission
# using isolated databases. Native matched trials require a separate fixture.
set -euo pipefail
cd "$(dirname "$0")/.."
exec python3 scripts/ai-launch.py "$@"
