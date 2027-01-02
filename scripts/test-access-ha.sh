#!/usr/bin/env bash
# Run only against a throwaway PostgreSQL server with CREATEDB.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${KUBECENTER_TEST_DATABASE_URL:?supply a disposable PostgreSQL URL}"
export KUBECENTER_TEST_REQUIRE_DATABASE=1
go -C backend test -count=1 ./cmd/kubecenter ./internal/store ./internal/server \
  -run '^Test(ConcurrentHubMigrations|PilotReplicaFailover|PilotFrontendTrust|ManagedLocalActivation|AccessRecovery|ManagedAccessHA|ManagedReplicaBursts|ManagedSharedAuthLimitsAndSetup|DurableAccessSession|AccessWorkEnrollmentAndLeases|ManagedAccessRoutes|PilotProviderDirectoryAccess|ManagedAdministratorReview|ManagedAdministratorHandoff)$'
bash scripts/test-central-access-chart.sh
