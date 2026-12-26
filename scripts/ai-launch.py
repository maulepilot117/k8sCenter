"""Fail-closed launch checks. Only structured, non-identifying evidence is exported."""
import argparse
import contextlib
import datetime
import json
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

NODE = "kindest/node@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"
PG = "postgres@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"
CONTEXTS = ["kind-byoai21-ci", "kind-byoai21-peer"]
ROUTES = "openai anthropic gemini azure-openai bedrock vertex-ai ollama lm-studio vllm openrouter litellm custom".split()
REQUIRED = """
TestAICapacity TestAIWorkerConfig TestAIWorkerIsolation TestAIRouteBoundaries
TestAIAgentCeiling TestAIAuditBoundary TestAIBoundRoute TestAIConnectionOwnership
TestAIEventCursor TestAIExportGuard TestAIGrantGeneration TestAIInvestigationLifecycle
TestAIPreviewAdmission TestAIScopedEvidence TestAIContentQuotaExpiryWithoutWorkers
TestAIContentQuotaAdmission TestAIContentQuotaThreadUpdates TestAIContentQuotaCleanupLock
TestAIAuditMandatory TestAIAuditFailedOutcome TestAILaunchOperations
TestAIPressure TestAILaunchBurst TestAILeaseRace TestAIConsentLeaseLoss
TestAIContentQuotaRace TestAIContentQuotaEmergencyControls TestAIContentQuotaMigration
TestAIAttemptBudget TestAIConsentRevalidation TestAIApprovalRace TestAIPlanRejectRace
TestAIDispatchIntegration TestAIDispatchRevocation TestAITransferBoundary
TestAIProjection TestAIProviderStream TestAIGatewayMatrix TestAICloudMatrix
TestAIApprovedOnce TestAIVerifyRollout TestAILaunchClusters
TestAIControlRoutes TestAIOperationsScope TestAIMonitorRoutes TestAIGlobalPause
TestAIPauseTransfer TestAIPauseWrites TestAIPauseCollection TestAIPauseRecovery TestAIPauseRollback
TestAIPauseUnavailable TestAIPauseBeforeDatabaseWait TestAIMonitorDeliveryStore
TestAIMonitorBounds TestMonitorCollectionIntegration TestAIMonitorDispatch TestMonitorPush
TestAIMixedSources TestAIKnowledgeInvestigation TestAIKnowledgeRoutes TestAIShareSnapshot
TestAIKnowledgeMigration TestAIKnowledgeDeletionRace TestAIKnowledgeSourceRace
TestEarlierGrantExpiresDuringAuthorization TestVisibleFencesBatchAfterLastGrant TestAIKnowledgeCandidateBound
TestVisibleFencesPolicyChange TestAIShareRetry TestAIKnowledgePublication
TestAIKnowledgeRegistrationDeletion TestKnowledgeCorrectionRequiresOriginalEvidence
TestAITeamTimeline TestAIKnowledgeAnnotations TestAIAnalysisEvidence
TestAIAnalysisMigration TestAIAnalysisSpecialists
TestAIPinnedSchema TestAIMCPRoutes TestAIMCPMigration TestAIMCPRegistry
TestAIMCPCredential TestAIMCPPreview TestAIMCPPause TestAIMCPInFlightQuarantine TestAIMCPTransport
TestAIMCPActorFailureIsolation TestAIMCPSessionFence TestAIMCPReviewBoundary TestAIMCPClosedSchemas
TestAIMCPDispatchAudit TestAIMCPAuditRetention TestAIMCPEvidenceContract
TestAIMCPLogin TestAIExtensionRegistration TestAIExtensionRecovery
TestAIStepAuthority TestAIWorkflowRoutes TestAIWorkflowLease TestAIWorkflowMigration
TestAIWorkflowRegistry TestAIWorkflowResults TestAIRemoteSlot
TestAISimulateOnly TestAISimulationRoutes TestAISimulationStore TestAISimulationMigration
TestAISimulationConfig TestAISimulationPurge
TestAIRunLimitsMigration TestAIInteractiveWaitExpiry TestAIInteractiveWaitWake
TestAIStopOnUncertainty TestAICanaryConfig TestAICanaryRoutes TestAICanaryMonitor
TestCanaryTarget TestCanaryFence TestCanaryHealth TestCanaryObservation
""".split()

class Blocked(Exception):
    pass


def require(ok, reason):
    if not ok:
        raise Blocked(reason)


def capture(*cmd, cwd=".", env=None, timeout=600):
    # Neither stdout nor exceptions from tools are suitable for release reports.
    return subprocess.run(cmd, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=timeout)


def run(*cmd, **kwargs):
    result = capture(*cmd, **kwargs)
    require(result.returncode == 0, f"{Path(cmd[0]).name} did not pass")
    return result.stdout.decode("utf-8", errors="replace").strip()


def step(report, name):
    report["stage"] = name
    print(f"BYOAI  {name}", flush=True)


def providers(report):
    step(report, "credentialed synthetic probes")
    require(os.getenv("KUBECENTER_AI_SMOKE") == "dedicated-test-only" and
            os.getenv("KUBECENTER_AI_SMOKE_FILE"), "dedicated test manifest and opt-in required")
    # PR07 reserves one budget for the entire matrix, then sends exactly one
    # probe per distinct route. Repeating this command per row would spend 12x.
    log = run("go", "test", "./internal/ai/provider", "-run", "^TestAIProviderSmoke$",
              "-count=1", "-v", cwd="backend")
    rows = re.findall(r" adapter=([a-z0-9-]+) .* streaming=true usageObserved=", log)
    require(sorted(rows) == sorted(ROUTES) and "--- PASS: TestAIProviderSmoke " in log
            and "SKIP:" not in log, "incomplete provider matrix")
    report["providers"] = sorted(rows)


def arm64(report):
    step(report, "matched ARM64 trials")
    require(platform.machine().lower() in ("arm64", "aarch64"), "native ARM64 runner required")
    result = capture("go", "run", "scripts/ai-load/main.go",
                 "-context", os.getenv("AI_TEST_CONTEXT", ""),
                 "-allowlist", os.getenv("AI_TEST_CONTEXT_ALLOWLIST", ""),
                 "-fixture", os.getenv("AI_LOAD_FIXTURE", ""),
                 "-pin", os.getenv("AI_LOAD_PIN", ""),
                 "-revision", report["revision"], timeout=49*3600)
    metrics = json.loads(result.stdout)
    require(isinstance(metrics, dict) and metrics.get("version") == 1 and
            metrics.get("profile") == "homelab-arm64-3x8gb" and
            metrics.get("revision") == report["revision"] and
            metrics.get("status") in ("passed", "failed", "inconclusive") and
            metrics.get("passed") is (metrics["status"] == "passed") and
            metrics["passed"] == (result.returncode == 0), "invalid trial report")
    report["trials"] = metrics
    report["status"] = metrics["status"]
    require(metrics["passed"], "matched measurements did not pass")


def remove_fixture(*cmd, env):
    run(*cmd, env=env, timeout=150)


def provision(tmp, env, cleanup):
    require(env.get("AI_TEST_CONTEXT_ALLOWLIST") == ",".join(CONTEXTS),
            "explicit allowlist must match both disposable contexts")
    require(not env.get("DOCKER_HOST") and run("docker", "context", "inspect", "--format",
            "{{.Endpoints.docker.Host}}", env=env).startswith(("unix://", "npipe://")),
            "local Docker required")
    env.update(KUBECONFIG=str(tmp / "primary"), KIND_EXPERIMENTAL_PROVIDER="docker")
    existing = run("kind", "get", "clusters", env=env).splitlines()
    names = [c.removeprefix("kind-") for c in CONTEXTS]
    require(not set(existing).intersection(names), "refusing to reuse an existing cluster")
    for name, file in zip(names, ["primary", "peer"]):
        config = str(tmp / file)
        run("kind", "create", "cluster", "--name", name, "--image", NODE,
            "--kubeconfig", config, "--wait", "120s", env=env, timeout=360)
        cleanup.callback(remove_fixture, "kind", "delete", "cluster", "--name", name,
                         "--kubeconfig", config, env=env)
        require(run("kubectl", "--kubeconfig", config, "config", "current-context", env=env)
                == "kind-" + name, "created context mismatch")
    env.update(KUBECENTER_AI_TEST_KUBECONFIG=env["KUBECONFIG"],
               KUBECENTER_AI_TEST_SECOND_KUBECONFIG=str(tmp / "peer"))
    run("kubectl", "--kubeconfig", env["KUBECONFIG"], "--context", CONTEXTS[0],
        "apply", "-f", "e2e/fixtures/k8s", env=env)
    password = secrets.token_hex(24)
    container = run("docker", "run", "--rm", "-d", "-p", "127.0.0.1::5432",
                    "-e", "POSTGRES_PASSWORD", PG, env=dict(env, POSTGRES_PASSWORD=password))
    require(re.fullmatch("[a-f0-9]{64}", container), "invalid test container ID")
    cleanup.callback(remove_fixture, "docker", "stop", "--timeout", "10", container, env=env)
    address = run("docker", "port", container, "5432/tcp", env=env)
    require(re.fullmatch(r"127\.0\.0\.1:\d+", address), "test database must be loopback only")
    for _ in range(45):
        try:
            run("docker", "exec", container, "pg_isready", "-h", "127.0.0.1", "-U", "postgres", env=env)
            break
        except Blocked:
            time.sleep(1)
    else:
        raise Blocked("test database did not become ready")
    for db in ("pr20api", "launch", "browser", "enabled"):
        run("docker", "exec", container, "createdb", "-U", "postgres", db, env=env)
    base = f"postgresql://postgres:{password}@{address}"
    env.update(KUBECENTER_TEST_REQUIRE_DATABASE="1",
               KUBECENTER_TEST_DATABASE_URL=base + "/launch?sslmode=disable",
               KUBECENTER_DATABASE_URL=base + "/browser?sslmode=disable")


def gates(env, report):
    # Run admission separately. It intentionally refuses a general test DSN.
    passed = set()
    for cluster in (False, True):
        names = [n for n in REQUIRED if (n == "TestAILaunchClusters") == cluster]
        testenv = env.copy()
        if cluster:
            testenv["KUBECENTER_TEST_DATABASE_URL"] = env["KUBECENTER_TEST_DATABASE_URL"].replace(
                "/launch?", "/pr20api?")
        packages = ["./internal/ai/change"] if cluster else [
            "./cmd/kubecenter", "./internal/config", "./internal/ai/...", "./internal/server", "./internal/store",
            "./internal/notifications"]
        lines = run("go", "test", "-json", "-count=1", "-run", "^(" + "|".join(names) + ")$",
                    *packages, cwd="backend", env=testenv, timeout=1200)
        for line in lines.splitlines():
            event = json.loads(line)
            require(event["Action"] != "skip", "required Go gate skipped")
            if event["Action"] == "pass" and "Test" in event:
                passed.add(event["Test"])
    expected = set(REQUIRED) | {"TestAILaunchClusters/TestAIRealAdmission", "TestAILaunchClusters/TestAICanaryScale"}
    require(expected <= passed, "required Go gate missing")
    report["gates"] = sorted(expected)
    report["recordingProvider"] = "matched consent digest, transfer observed, revoked transfer denied"
    report["clusters"] = 2


def browser(env, report, tmp):
    specs = sorted(p.name for p in Path("e2e/tests").glob("ai-*.spec.ts"))
    require({"ai-launch.spec.ts", "ai-operations.spec.ts", "ai-settings.spec.ts", "ai-workspace.spec.ts",
             "ai-investigate.spec.ts", "ai-approval.spec.ts", "ai-collaboration.spec.ts",
             "ai-tools.spec.ts", "ai-workflows.spec.ts", "ai-simulation.spec.ts",
             "ai-remediation.spec.ts"} <= set(specs), "AI specs missing")
    server = tmp / ("server.exe" if os.name == "nt" else "server")
    run("go", "build", "-o", str(server), "./cmd/kubecenter", cwd="backend", env=env)
    run("bun", "run", "build", cwd="frontend", env=env)
    env.update(CI="true", BASE_URL="http://localhost:8000", PLAYWRIGHT_HTML_OPEN="never",
               E2E_BACKEND_COMMAND=f'"{server}" --config ""', KUBECENTER_AI_ENABLED="false",
               KUBECENTER_TRIVY_ENABLED="false")
    report["browserPassesIncludingSetup"] = run_specs(env, report, specs)
    report["browserSpecs"] = specs
    step(report, "enabled backend with no workers or provider credentials")
    enabled = dict(env, E2E_AI_ENABLED="1", KUBECENTER_AI_ENABLED="true",
                   KUBECENTER_AI_ENCRYPTIONKEY=secrets.token_hex(32),
                   KUBECENTER_AI_WORKERENABLED="false", KUBECENTER_AI_PROFILE="homelab",
                   KUBECENTER_DATABASE_MAXCONNS="9",
                   KUBECENTER_DATABASE_URL=env["KUBECENTER_DATABASE_URL"].replace("/browser?", "/enabled?"))
    report["enabledPassesIncludingSetup"] = run_specs(enabled, report, ["ai-launch.spec.ts", "ai-operations.spec.ts"],
                                                       "--grep", "AI Enabled")


def run_specs(env, report, specs, *options):
    state = Path("e2e/playwright/.auth/admin.json")
    require(not state.is_symlink(), "unexpected browser state path")
    previous = state.read_bytes() if state.exists() else None
    try:
        result = capture("node", "node_modules/@playwright/test/cli.js", "test",
                         *["tests/" + spec for spec in specs], "--project=chromium", "--reporter=json",
                         "--workers=1", "--retries=0", *options, cwd="e2e", env=env)
    finally:
        if previous is None:
            state.unlink(missing_ok=True)
        else:
            state.write_bytes(previous)
    results = json.loads(result.stdout)
    failed = {Path(suite["file"]).name for suite in results["suites"]
              if any(not spec["ok"] for spec in suite["specs"])}
    report["failedSpecs"] = sorted(failed.intersection(specs))
    require(result.returncode == 0 and not results["errors"] and not any(results["stats"][k] for k in
            ("unexpected", "skipped", "flaky")), "incomplete browser run")
    files = set()
    for suite in results["suites"]:
        for spec in suite["specs"]:
            if not spec["ok"] or not spec["tests"]:
                raise Blocked("missing browser result")
            if any(t["projectName"] == "chromium" and t["results"] and
                   all(r["status"] == "passed" for r in t["results"]) for t in spec["tests"]):
                files.add(Path(suite["file"]).name)
    require(files == set(specs), "missing or skipped browser specs")
    return results["stats"]["expected"]


def ci_environment():
    # Never inherit a provider opt-in, application secret, remote target or
    # caller-supplied alternate Playwright web server.
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(
        ("KUBECENTER_", "K8SCENTER_", "E2E_", "PLAYWRIGHT_", "KUBERNETES_", "KUBECONFIG"))
        and k.upper() not in {"PORT", "HOST", "BASE_URL", "BACKEND_URL"}}
    env.update(BACKEND_URL="http://127.0.0.1:8080", BASE_URL="http://localhost:8000",
               NO_PROXY="localhost,127.0.0.1,::1", no_proxy="localhost,127.0.0.1,::1")
    return env


def ci(report):
    env = ci_environment()
    with tempfile.TemporaryDirectory(prefix="byoai21-") as folder, contextlib.ExitStack() as cleanup:
        tmp = Path(folder)
        step(report, "disposable fixtures")
        provision(tmp, env, cleanup)
        step(report, "authorization, pressure, admission and recovery")
        gates(env, report)
        step(report, "disabled chart and profile limits")
        run(shutil.which("bash") or "bash", "scripts/test-ai-chart.sh", env=env)
        run("go", "test", "-count=1", "scripts/ai-load/main.go", "scripts/ai-load/main_test.go", env=env)
        step(report, "Linux architecture builds")
        report["builds"] = []
        for arch in ("amd64", "arm64"):
            run("go", "build", "./cmd/kubecenter", "./cmd/ai-worker", cwd="backend",
                env=dict(env, GOOS="linux", GOARCH=arch, CGO_ENABLED="0"), timeout=1200)
            report["builds"].append(arch)
        step(report, "browser launch and ordinary reads")
        browser(env, report, tmp)
        step(report, "fixture cleanup")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--mode", required=True, choices=["ci", "providers", "arm64"])
    mode = parser.parse_args().mode
    os.umask(0o077)
    directory = Path(os.getenv("AI_EVIDENCE_DIR") or tempfile.mkdtemp(prefix="byoai-evidence-"))
    directory.mkdir(parents=True, exist_ok=True)
    revision = run("git", "rev-parse", "HEAD")
    report = dict(version=1, revision=revision, mode=mode, status="inconclusive",
                  dirty=bool(run("git", "status", "--porcelain")), profile="homelab",
                  environment=f"{platform.system()}-{platform.machine()}",
                  migration=sorted(Path("backend/internal/store/migrations").glob("*.up.sql"))[-1].name,
                  publicRelease=False, rollbackDrill="not performed",
                  missing=[x for x in ("ci", "providers", "arm64", "pilot", "rollback") if x != mode])
    output = directory / f"{mode}-{revision}-{secrets.token_hex(4)}.json"
    try:
        {"ci": ci, "providers": providers, "arm64": arm64}[mode](report)
        report.update(status="passed", stage="complete")
    except Blocked as error:
        report["blocker"] = str(error)
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):
        report["blocker"] = "tool unavailable, timed out or returned invalid evidence"
    finally:
        report["completedAt"] = datetime.datetime.now(datetime.timezone.utc).isoformat()
        output.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
        print(f"BYOAI {mode} {report['status']} · {output}", flush=True)
    return int(report["status"] != "passed")


if __name__ == "__main__":
    sys.exit(main())
