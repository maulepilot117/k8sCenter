#!/usr/bin/env python3
"""Two-target managed access integration fixture. Requires Python 3.10+, Go,
kind, Docker, kubectl and Helm. Run from a local Docker host or Linux CI:

    python3 scripts/test-access-remotes.py --kind-image kindest/node@sha256:...

No existing kubeconfig, credentials or PostgreSQL installation are used.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import tempfile
import time
import uuid

ROOT = Path(__file__).resolve().parents[1]
STAGES = ("dev", "prod")


def run(*args, body=None, check=True, timeout=60, env=None):
    return subprocess.run(args, input=body, text=True, encoding="utf-8", check=check,
                          stdout=subprocess.PIPE, timeout=timeout, env=env)


def bootstrap(stage, config, instance, generation):
    context = "kind-kc-" + stage + "-" + instance[:12]
    k = ["kubectl", "--context", context, "--kubeconfig", config, "--request-timeout=12s"]
    h = ["helm", "--kube-context", context, "--kubeconfig", config]
    if (run(*k, "config", "get-contexts", "-o", "name").stdout.strip() != context or
            run(*k, "get", "node", "-o", "name").stdout.strip() != "node/" + context[5:] + "-control-plane"):
        raise RuntimeError("unexpected test cluster")
    marker = run(*k, "get", "ns", "kube-system", "-o", "jsonpath={.metadata.uid}").stdout.strip()
    for namespace in ("blue", "green", "kc-access"):
        run(*k, "create", "namespace", namespace)
    run(*k, "create", "deployment", "fixture", "-n", "blue", "--replicas=0", "--image=example.invalid/test:1")

    def helm(action, **values):
        options = dict(installationID=instance, targetID=stage, generation=generation,
                       marker=marker, namespaces=["blue", "green"], **values)
        return run(*h, action, "dual", "helm/kubecenter-access", "-n", "kc-access",
                   "-f", "-", body=json.dumps(options)).stdout

    helm("install")
    dynamic = helm("template", bootstrapOnly=True)
    run(*k, "create", "-f", "-", body=dynamic)
    # The operator cannot update this slot even before the agent is granted rights.
    role = run(*k, "get", "clusterrole", "kc-impersonator", "-o", "json").stdout
    for _ in range(30):
        probe = subprocess.run([*k, "replace", "--dry-run=server", "-f", "-"],
                               input=role, text=True, capture_output=True, timeout=15)
        if probe.returncode and "kc-access-guard: only agent updates" in probe.stderr:
            break
        time.sleep(0.5)
    else:
        raise RuntimeError(f"guard enforcement missing in {stage}")
    helm("upgrade", guardOnly=False)
    print(f"{stage} guard verified, four slots and service accounts provisioned", flush=True)


def exercise(tmp, instance, image, cleanup):
    suffix = instance[:12]
    db = "kc-pg-" + suffix
    runner = "kc-test-" + suffix
    env = {**os.environ, "POSTGRES_PASSWORD": secrets.token_hex(24), "KC_INSTANCE": instance}
    # The database and test process share the private kind network. Neither
    # publishes a port. Only throwaway database credentials enter the runner.
    db_id = run("docker", "run", "-d", "--network", "kind", "--name", db,
                "-e", "POSTGRES_USER=pilot", "-e", "POSTGRES_PASSWORD",
                "-e", "POSTGRES_DB=pilot", image, env=env, timeout=180).stdout.strip()
    cleanup.callback(run, "docker", "rm", "-fv", db_id)
    for _ in range(60):
        if not run("docker", "exec", db_id, "pg_isready", "-h", "127.0.0.1", "-U", "pilot",
                   check=False).returncode:
            break
        time.sleep(0.5)
    else:
        raise RuntimeError("ephemeral PostgreSQL failed to start")

    # With all capabilities dropped, a host-owned directory copied by Docker
    # can be unwritable on Linux. Keep the rendezvous private to this runner.
    container = run("docker", "create", "--name", runner, "--network", "kind",
                    "--tmpfs", "/exchange:rw,noexec,nosuid,nodev,mode=0700",
                    "--cap-drop=ALL", "--entrypoint", "/remote.test", "-e", "KC_INSTANCE",
                    "-e", "POSTGRES_PASSWORD", "-e", "GOMAXPROCS=2", image,
                    "-test.v", "-test.run", "^TestTwoRemotePilot$", "-test.timeout=190s",
                    env=env).stdout.strip()
    cleanup.callback(run, "docker", "rm", "-fv", container)
    for filename in ("remote.test", "dev.internal", "prod.internal"):
        run("docker", "cp", tmp / filename, container + ":/" + filename)
    run("docker", "start", container)

    # The hub allocates an authoritative generation per reservation. Deliver
    # these exact values to the two independent operator installations.
    try:
        for _ in range(75):
            if run("docker", "inspect", "-f", "{{.State.Running}}", container).stdout.strip() != "true":
                raise RuntimeError("test stopped before reserving targets")
            result = run("docker", "exec", container, "sh", "-c",
                         "test -s /exchange/reservations.json && cat /exchange/reservations.json", check=False)
            if not result.returncode:
                generations = json.loads(result.stdout)
                break
            time.sleep(0.4)
        else:
            raise RuntimeError("timeout waiting for target reservations")
        with ThreadPoolExecutor(max_workers=2) as pool:
            futures = [pool.submit(bootstrap, stage, tmp / stage, instance, generations[stage])
                       for stage in STAGES]
            for future in futures:
                future.result()
        run("docker", "exec", container, "touch", "/exchange/ready")
        code = run("docker", "wait", container, timeout=160).stdout.strip()
        if code != "0":
            raise RuntimeError(f"remote integration test exited with status {code}")
    finally:
        subprocess.run(["docker", "logs", container], timeout=15, check=False)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--kind-image", required=True, help="pinned kindest/node image, Kubernetes 1.30+")
    parser.add_argument("--postgres-image", default="postgres:17-alpine")
    args = parser.parse_args()
    os.chdir(ROOT)
    instance = str(uuid.uuid4())
    with tempfile.TemporaryDirectory(prefix="kc-remotes-") as work, ExitStack() as cleanup:
        tmp = Path(work)
        os.environ["KUBECONFIG"] = str(tmp / "unused")
        os.environ["KIND_EXPERIMENTAL_PROVIDER"] = "docker"
        os.environ.pop("KIND_EXPERIMENTAL_DOCKER_NETWORK", None)
        arch = run("docker", "version", "--format", "{{.Server.Arch}}").stdout.strip()
        run("go", "-C", "backend", "test", "-tags=accessintegration", "-c", "-ldflags=-s -w",
            "-o", tmp / "remote.test", "./internal/accessagent", timeout=600,
            env={**os.environ, "GOOS": "linux", "GOARCH": arch, "CGO_ENABLED": "0"})
        for stage in STAGES:
            name = "kc-" + stage + "-" + instance[:12]
            config = tmp / stage
            if name in run("kind", "get", "clusters").stdout.splitlines():
                raise RuntimeError("unexpected cluster name collision")
            cleanup.callback(run, "kind", "delete", "cluster", "--name", name,
                             "--kubeconfig", config, timeout=120)
            run("kind", "create", "cluster", "--name", name, "--kubeconfig", config,
                "--image", args.kind_image, "--wait", "120s", timeout=300)
            internal = run("kind", "get", "kubeconfig", "--name", name, "--internal")
            (tmp / (stage + ".internal")).write_text(internal.stdout, encoding="utf-8")
        exercise(tmp, instance, args.postgres_image, cleanup)


if __name__ == "__main__":
    def terminate(*_):
        raise SystemExit(143)

    signal.signal(signal.SIGTERM, terminate)
    main()
