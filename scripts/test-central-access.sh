#!/usr/bin/env bash
# Owns the lifecycle of two disposable kind clusters and a temporary database.
# The test never takes a user context or a connection to an existing cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
exec "${PYTHON:-python3}" scripts/test-access-remotes.py \
  --kind-image kindest/node@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
