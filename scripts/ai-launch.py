"""Fail-closed launch checks. Only structured, non-identifying evidence is exported."""
import argparse
import contextlib
import datetime
from http.server import BaseHTTPRequestHandler, HTTPServer
from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import uuid

NODE = "kindest/node@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"
PG = "postgres@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"
CONTEXTS = ["kind-byoai21-ci", "kind-byoai21-peer"]
ROUTES = "openai anthropic gemini azure-openai bedrock vertex-ai ollama lm-studio vllm openrouter litellm custom".split()
REQUIRED = """
TestAICapacity TestAIWorkerConfig TestAIWorkerIsolation TestAIRouteBoundaries TestAIEndpointPolicy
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
TestModelChoiceAPI TestModelAccessMigration TestModelAccessGovernance TestAccessTransitionHomelab
TestAISharedGateway TestAIOptionalGovernance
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
    for db in ("pr20api", "launch", "browser", "enabled", "recording"):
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
    # A parent can still pass if a fixture disappears from its table.
    expected = set(REQUIRED) | {
        "TestAILaunchClusters/TestAIRealAdmission", "TestAILaunchClusters/TestAICanaryScale",
        "TestModelAccessMigration/fresh", "TestModelAccessMigration/populated",
        "TestAIGatewayMatrix/lm-studio/success", "TestAIGatewayMatrix/litellm/success",
    }
    require(expected <= passed, "required Go gate missing")
    report["gates"] = sorted(expected)
    report["recordingProvider"] = "matched consent digest, transfer observed, revoked transfer denied"
    report["clusters"] = 2


def browser(env, report, tmp):
    specs = sorted(p.name for p in Path("e2e/tests").glob("ai-*.spec.ts"))
    # This spec must never run against the disabled or mocked fixtures.
    require("ai-real.spec.ts" in specs, "missing recording browser spec")
    specs.remove("ai-real.spec.ts")
    require({"ai-launch.spec.ts", "ai-operations.spec.ts", "ai-settings.spec.ts", "ai-workspace.spec.ts",
             "ai-investigate.spec.ts", "ai-approval.spec.ts", "ai-collaboration.spec.ts",
             "ai-tools.spec.ts", "ai-workflows.spec.ts", "ai-simulation.spec.ts",
             "ai-remediation.spec.ts", "ai-navigation.spec.ts", "ai-setup.spec.ts"} <= set(specs), "AI specs missing")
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
    step(report, "real worker and private recording provider")
    recording_browser(enabled, report, tmp)


# Keep the test double entirely outside the Go binaries. Neither localhost
# nor an unpinned destination can be enabled through the production settings.
def private_address(value):
    ip = IPv4Address(value)
    require(any(ip in IPv4Network(cidr) for cidr in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")),
            "recording provider requires a private bridge")
    return str(ip)


def identities(tmp, host, ip, env):
    def openssl(*args):
        run("openssl", *args, cwd=tmp, env=env, timeout=15)

    openssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
            "-keyout", "ca.key", "-out", "ca.crt", "-days", "1", "-subj", "/CN=fixture-ca",
            "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign")
    for name, san, usage in (("backend", "DNS:" + host, "serverAuth"),
                             ("worker", "DNS:ai-worker-shared", "clientAuth"),
                             ("provider", "IP:" + ip, "serverAuth")):
        folder = tmp / name
        folder.mkdir()
        shutil.copyfile(tmp / "ca.crt", folder / "ca.crt")
        (tmp / "leaf.conf").write_text(
            "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
            f"subjectAltName={san}\nextendedKeyUsage={usage}\n")
        openssl("req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                "-keyout", name + "/tls.key", "-out", "leaf.csr", "-subj", "/CN=" + name)
        openssl("x509", "-req", "-in", "leaf.csr", "-CA", "ca.crt", "-CAkey", "ca.key",
                "-CAcreateserial", "-days", "1", "-extfile", "leaf.conf", "-out", name + "/tls.crt")


class RecordingProvider(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, media, body):
        self.send_response(200)
        self.send_header("Content-Type", media)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self.server.lookups += 1
        if self.path != "/v1/models":
            return self.send_error(404)
        self.reply("application/json", b'{"data":[{"id":"fixture-model"}]}')

    def do_POST(self):
        self.server.calls += 1
        size = int(self.headers.get("Content-Length", "0"))
        if self.path != "/v1/chat/completions" or not 0 < size <= 65536:
            return self.send_error(400)
        body = json.loads(self.rfile.read(size))
        if body.get("model") != "fixture-model" or body.get("stream") is not True or not any(
                m.get("role") == "user" and "What is a Pod?" in m.get("content", "") for m in body["messages"]):
            return self.send_error(400)
        # The second line must be screened before either streaming or storage.
        self.reply("text/event-stream", (
            b'data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant",'
            b'"content":"Healthy.\\npassword=synthetic-canary"},"finish_reason":null}]}\n\n'
            b'data: {"id":"chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'
            b'data: {"id":"chat","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,'
            b'"total_tokens":10}}\n\ndata: [DONE]\n\n'))


class PrivateServer(HTTPServer):
    def get_request(self):
        conn, addr = super().get_request()
        conn.settimeout(5)
        return self.tls.wrap_socket(conn, server_side=True), addr

    def handle_error(self, request, client_address):
        # No request bytes, credentials or exception details in the report.
        self.failed = True


def recording_browser(env, report, tmp):
    require(platform.system() == "Linux", "recording run requires local Linux Docker networking")
    for binary, cmd in (("api", "kubecenter"), ("poller", "ai-worker")):
        run("go", "build", "-o", str(tmp / binary), "./cmd/" + cmd, cwd="backend",
            env=dict(env, CGO_ENABLED="0"))
    with contextlib.ExitStack() as cleanup:
        network = run("docker", "network", "create", "--internal", "recording-" + secrets.token_hex(8), env=env)
        require(re.fullmatch("[a-f0-9]{64}", network), "invalid recording network ID")
        cleanup.callback(remove_fixture, "docker", "network", "rm", network, env=env)
        ip = private_address(run("docker", "network", "inspect", "--format",
                                 "{{(index .IPAM.Config 0).Gateway}}", network, env=env))
        host = "backend.kubecenter.svc"
        identities(tmp, host, ip, env)
        server = cleanup.enter_context(PrivateServer((ip, 0), RecordingProvider))
        server.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server.tls.load_cert_chain(tmp / "provider/tls.crt", tmp / "provider/tls.key")
        server.calls = server.lookups = 0
        server.failed = False
        endpoint = f"https://{ip}:{server.server_port}/v1"
        (tmp / "destinations.json").write_text(json.dumps([
            dict(endpoint=endpoint, addresses=[ip], caPem=(tmp / "ca.crt").read_text())]))
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        cleanup.callback(server.shutdown)

        # Use the already pinned image solely as a shell for static binaries.
        # Host networking preserves the disposable kind and DB loopback pins.
        # Each process gets only its own identity, never the CA private key.
        def create(binary, role, settings, *options, args=()):
            container = run("docker", "create", "--network", "host", "--cap-drop=ALL",
                            "--user", f"{os.getuid()}:{os.getgid()}", "--entrypoint", "/app",
                            "-v", f"{tmp / binary}:/app:ro", "-v", f"{tmp / role}:/etc/kubecenter/ai-tls:ro",
                            *["--env=" + key for key in settings], *options, PG, *args, env=dict(env, **settings))
            require(re.fullmatch("[a-f0-9]{64}", container), "invalid recording container ID")
            cleanup.callback(remove_fixture, "docker", "rm", "--force", container, env=env)
            return container

        backend = create("api", "backend", dict(
            KUBECONFIG="/primary", KUBECENTER_DEV="true", KUBECENTER_AUTH_SETUPTOKEN="e2e-setup-token",
            KUBECENTER_AUTH_JWTSECRET=secrets.token_hex(32), KUBECENTER_TRIVY_ENABLED="false",
            KUBECENTER_DATABASE_URL=env["KUBECENTER_DATABASE_URL"].replace("/enabled?", "/recording?"),
            KUBECENTER_DATABASE_MAXCONNS="9", KUBECENTER_AI_ENABLED="true", KUBECENTER_AI_PROFILE="homelab",
            KUBECENTER_AI_ENCRYPTIONKEY=secrets.token_hex(32), KUBECENTER_AI_WORKERENABLED="true",
            KUBECENTER_AI_WORKERSHARED="1", KUBECENTER_AI_WORKERINTERACTIVE="0", KUBECENTER_AI_WORKERBACKGROUND="0",
            KUBECENTER_AI_PRIVATEONLY="true", KUBECENTER_AI_DESTINATIONSFILE="/destinations.json"),
            "-v", f"{tmp / 'primary'}:/primary:ro", "-v", f"{tmp / 'destinations.json'}:/destinations.json:ro",
            args=("--config", ""))
        worker = create("poller", "worker", dict(AI_POOL="shared", AI_BACKEND_HOST=host, AI_WORKER_ID=str(uuid.uuid4())),
                        "--add-host", host + ":127.0.0.1")
        run("docker", "start", worker, env=env)
        real = dict(env, E2E_AI_RECORDING=endpoint, E2E_BACKEND_COMMAND="docker start --attach " + backend)
        try:
            report["recordingPassesIncludingSetup"] = run_specs(real, report, ["ai-real.spec.ts"])
        finally:
            report.update(recordingLookups=server.lookups, recordingCalls=server.calls)
        require(server.lookups > 0 and server.calls == 1 and not server.failed,
                "expected model metadata and exactly one inference")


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
    if report["failedSpecs"]:
        # Numeric source locations only. Never export assertion text,
        # request bodies, screenshots, paths or Playwright traces.
        report["failedLines"] = sorted({line for suite in results["suites"]
            if Path(suite["file"]).name in report["failedSpecs"]
            for spec in suite["specs"] for test in spec["tests"] for attempt in test["results"]
            if isinstance(line := (attempt.get("errorLocation") or {}).get("line"), int)})
        print("BYOAI  browser failures", report["failedSpecs"], report["failedLines"], flush=True)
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
