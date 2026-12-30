#!/usr/bin/env bash
# Offline render checks. Requires Helm, built chart dependencies and Python 3 with PyYAML.
set -euo pipefail
cd "$(dirname "$0")/.."
unset PYTHONOPTIMIZE
python3 - <<'PY'
import subprocess
import yaml

base = ["helm", "template", "demo", "helm/kubecenter", "--namespace", "ops",
        "--api-versions", "cilium.io/v2/CiliumNetworkPolicy"]
name = "demo-kubecenter"
component = "app.kubernetes.io/component"
db = {"externalDatabase.host": "db.example", "auth.existingSecret": "app-auth"}
common = {**db, "ai.enabled": "true", "ai.keySecret": "ai-key",
          "ai.caSecret": "ai-ca", "ai.serverTLSSecret": "ai-server"}
home = {**common, "ai.clientTLSSecrets.shared": "ai-shared"}
standard = {**common, "ai.profile": "standard", "ai.clientTLSSecrets.interactive": "ai-interactive",
            "ai.clientTLSSecrets.background": "ai-background"}
enterprise = {**standard, "ai.profile": "enterprise", "ai.slots.interactive": 8,
              "ai.slots.background": 3, "ai.replicas.interactive": 9, "ai.replicas.background": 2}


def render(values, upgrade=False, error=None):
    args = base + (["--is-upgrade"] if upgrade else [])
    for key, value in values.items():
        args += ["--set", f"{key}={value}"]
    result = subprocess.run(args, capture_output=True, encoding="utf-8")
    if error:
        assert result.returncode and error in result.stderr, (values, error, result.stderr)
        return
    assert result.returncode == 0, result.stderr
    return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(result.stdout) if d}


def check_disabled(docs):
    assert not any("-ai-" in n for kind, n in docs)
    assert "KUBECENTER_AI_" not in str(docs)
    assert "/ai-worker" not in str(docs) and "9443" not in str(docs["Deployment", name + "-backend"])


def check_profile(values, slots, replicas, upgrade=False):
    docs = render(values, upgrade)
    baseline = render({k: v for k, v in values.items() if not k.startswith("ai.")}, upgrade)
    backend = docs["Deployment", name + "-backend"]["spec"]
    assert backend["strategy"] == {"type": "Recreate"}
    back_labels = backend["selector"]["matchLabels"]
    pod = backend["template"]["spec"]
    api, = pod["containers"]
    env = {e["name"]: e.get("value") for e in api["env"] if e["name"].startswith("KUBECENTER_AI_")}
    destinations = values.get("ai.destinationsSecret")
    path = "/etc/kubecenter/ai-destinations"
    mounts = {"/etc/kubecenter/ai-key", "/etc/kubecenter/ai-tls"}
    volumes = {v["name"]: v for v in pod["volumes"]}
    bindings = values.get("ai.investigationBindingsSecret")
    if bindings:
        directory = "/etc/kubecenter/ai-bindings"
        assert env.pop("KUBECENTER_AI_INVESTIGATION_BINDINGS_FILE") == directory + "/bindings.json"
        mounts.add(directory)
        assert volumes["ai-bindings"]["secret"] == {
            "secretName": bindings, "optional": True, "defaultMode": 0o440,
            "items": [{"key": "bindings.json", "path": "bindings.json"}]}
        assert all(bindings not in str(doc) for key, doc in docs.items()
                   if key != ("Deployment", name + "-backend"))
    else:
        assert "ai-bindings" not in volumes
    identities = values.get("ai.monitorIdentitiesSecret")
    if identities:
        directory = "/etc/kubecenter/ai-monitors"
        assert env.pop("KUBECENTER_AI_MONITOR_IDENTITIES_FILE") == directory + "/identities.json"
        mounts.add(directory)
        assert volumes["ai-monitors"]["secret"] == {
            "secretName": identities, "optional": True, "defaultMode": 0o440,
            "items": [{"key": "identities.json", "path": "identities.json"}]}
        assert all(identities not in str(doc) for key, doc in docs.items()
                   if key != ("Deployment", name + "-backend"))
    else:
        assert "ai-monitors" not in volumes
    if destinations:
        assert env.pop("KUBECENTER_AI_DESTINATIONSFILE") == path + "/destinations.json"
        mounts.add(path)
        assert volumes["ai-destinations"]["secret"] == {
            "secretName": destinations, "optional": True, "defaultMode": 0o440,
            "items": [{"key": "destinations.json", "path": "destinations.json"}]}
        assert all(destinations not in str(doc) for doc in docs.values()
                   if doc["kind"] != "Deployment" or doc["metadata"]["name"] != name + "-backend")
    else:
        assert "ai-destinations" not in volumes
    assert env == {"KUBECENTER_AI_ENABLED": "true", "KUBECENTER_AI_WORKERENABLED": "true",
                   "KUBECENTER_AI_PROFILE": values.get("ai.profile", "homelab"),
                   "KUBECENTER_AI_CONTENTQUOTAMIB": str(values.get("ai.contentQuotaMiB", 0)),
                   "KUBECENTER_AI_GATEWAYONLY": values.get("ai.gatewayOnly", "false"),
                   "KUBECENTER_AI_SIMULATION": values.get("ai.simulation", "false"),
                   "KUBECENTER_AI_DISABLESCALEAPPROVAL": values.get("ai.disableScaleApproval", "false"),
                   "KUBECENTER_AI_REMEDIATIONCANARY": values.get("ai.remediationCanary", "false"),
                   "KUBECENTER_AI_PRIVATEONLY": values.get("ai.privateOnly", "false"),
                   "KUBECENTER_AI_KEYFILE": "/etc/kubecenter/ai-key/keys.json",
                   **{"KUBECENTER_AI_WORKER" + k.upper(): str(slots.get(k, 0))
                      for k in ["shared", "interactive", "background"]}}, env
    assert {m["mountPath"] for m in api["volumeMounts"] if m["readOnly"]} == mounts
    key = volumes["ai-key"]["secret"]
    assert key["secretName"] == "ai-key" and key["optional"]
    assert key["items"] == [{"key": "keys.json", "path": "keys.json"}]
    check_tls(volumes["ai-tls"], "ai-server", True)

    service = docs["Service", name + "-ai-internal"]["spec"]
    assert service["type"] == "ClusterIP" and service["selector"] == back_labels
    port, = service["ports"]
    assert port["port"] == port["targetPort"] == 9443 and port["protocol"] == "TCP"
    for key, doc in baseline.items():
        if key[0] in ("Service", "NetworkPolicy", "CiliumNetworkPolicy", "Gateway", "HTTPRoute", "Ingress"):
            assert docs[key]["spec"] == doc["spec"], key

    workers = [d["spec"] for (kind, n), d in docs.items() if kind == "Deployment"
               and d["metadata"]["labels"].get(component) == "ai-worker"]
    assert len(workers) == len(slots)
    labels = {**back_labels, component: "ai-worker"}
    seen = set()
    for spec in workers:
        pod = spec["template"]["spec"]
        assert pod["automountServiceAccountToken"] is False and pod["enableServiceLinks"] is False
        assert "serviceAccountName" not in pod and "initContainers" not in pod
        worker, = pod["containers"]
        assert worker["image"] == api["image"] and worker["command"] == ["/ai-worker"]
        assert "envFrom" not in worker
        env = {e["name"]: e for e in worker["env"]}
        assert set(env) == {"AI_BACKEND_HOST", "AI_POOL", "AI_WORKER_ID"}
        assert env["AI_BACKEND_HOST"]["value"] == name + "-ai-internal.ops.svc"
        assert env["AI_WORKER_ID"]["valueFrom"]["fieldRef"]["fieldPath"] == "metadata.uid"
        pool = env["AI_POOL"]["value"]
        seen.add(pool)
        assert spec["replicas"] == replicas[pool]
        assert spec["selector"]["matchLabels"] == spec["template"]["metadata"]["labels"]
        assert spec["selector"]["matchLabels"] == {**labels, "kubecenter.io/ai-pool": pool}
        assert worker["volumeMounts"] == [{"name": "ai-tls", "mountPath": "/etc/kubecenter/ai-tls", "readOnly": True}]
        tls, = pod["volumes"]
        check_tls(tls, "ai-" + pool, False)
        if pool == "shared":
            assert spec["strategy"] == {"type": "Recreate"} and "tolerations" not in pod
            term, = pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
            assert {r["key"] for r in term["matchExpressions"] if r["operator"] == "DoesNotExist"} >= {
                "node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master"}
            assert worker["resources"] == {"requests": {"cpu": "25m", "memory": "128Mi"},
                                           "limits": {"cpu": "250m", "memory": "256Mi"}}

    assert seen == set(slots)
    policy = docs["NetworkPolicy", name + "-ai-worker"]["spec"]
    assert policy["podSelector"] == {"matchLabels": labels}
    assert set(policy["policyTypes"]) == {"Ingress", "Egress"} and not policy.get("ingress")
    private = [{"protocol": "TCP", "port": 9443}]
    assert policy["egress"] == [
        {"to": [{"podSelector": {"matchLabels": back_labels}}], "ports": private},
        {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name":
                                values.get("networkPolicy.egress.dnsNamespace", "kube-system")}},
                 "podSelector": {"matchLabels": {"k8s-app": values.get("networkPolicy.egress.dnsPodLabel", "kube-dns")}}}],
         "ports": [{"port": 53, "protocol": p} for p in ["UDP", "TCP"]]}]
    ingress = docs["NetworkPolicy", name + "-ai-internal"]["spec"]
    assert ingress == {"podSelector": {"matchLabels": back_labels}, "policyTypes": ["Ingress"],
                       "ingress": [{"from": [{"podSelector": {"matchLabels": labels}}], "ports": private}]}


def check_tls(volume, cert, optional):
    assert volume["name"] == "ai-tls"
    ca, leaf = [s["secret"] for s in volume["projected"]["sources"]]
    for src, ref, keys in [(ca, "ai-ca", ["ca.crt"]), (leaf, cert, ["tls.crt", "tls.key"])]:
        assert src["name"] == ref and src.get("optional", False) is optional
        assert src["items"] == [{"key": k, "path": k} for k in keys]


check_disabled(render({}))
check_disabled(render(db))
check_disabled(render({**home, "ai.enabled": "false"}, upgrade=True))
restricted = {**home, "ai.gatewayOnly": "true", "ai.privateOnly": "true", "ai.destinationsSecret": "ai-routes"}
check_disabled(render({**restricted, "ai.enabled": "false"}))
check_profile(restricted, {"shared": 1}, {"shared": 1})
check_profile({**home, "ai.simulation": "true", "ai.monitorIdentitiesSecret": "delegations"}, {"shared": 1}, {"shared": 1})
check_profile({**home, "ai.disableScaleApproval": "true"}, {"shared": 1}, {"shared": 1})
check_disabled(render({**home, "ai.simulation": "true", "ai.enabled": "false"}))
check_profile({**home, "ai.remediationCanary": "true"}, {"shared": 1}, {"shared": 1})
check_disabled(render({**home, "ai.remediationCanary": "true", "ai.enabled": "false"}))
check_profile({**restricted, "ai.monitorIdentitiesSecret": "monitor-delegations"}, {"shared": 1}, {"shared": 1})
check_disabled(render({**restricted, "ai.monitorIdentitiesSecret": "monitor-delegations", "ai.enabled": "false"}))
check_profile({**home, "ai.destinationsSecret": "ai-routes"}, {"shared": 1}, {"shared": 1})
bound = {**home, "ai.destinationsSecret": "ai-routes", "ai.investigationBindingsSecret": "approved-providers"}
check_profile(bound, {"shared": 1}, {"shared": 1}, upgrade=True)
check_profile({**standard, "ai.investigationBindingsSecret": "approved-providers"},
              {"interactive": 2, "background": 2}, {"interactive": 2, "background": 2})
check_disabled(render({**bound, "ai.enabled": "false"}))
check_profile(home, {"shared": 1}, {"shared": 1})
check_profile({**home, "ai.contentQuotaMiB": 256}, {"shared": 1}, {"shared": 1})
check_profile({**home, "backend.image.tag": "next"}, {"shared": 1}, {"shared": 1}, upgrade=True)
check_profile(standard, {"interactive": 2, "background": 2}, {"interactive": 2, "background": 2})
check_profile({**standard, "ai.slots.background": 3, "ai.replicas.interactive": 4,
               "networkPolicy.egress.dnsNamespace": "dns-system", "networkPolicy.egress.dnsPodLabel": "custom-dns",
               "gateway.enabled": "true", "gateway.host": "test.example.com", "gateway.className": "cilium",
               "frontend.enabled": "false"},
              {"interactive": 2, "background": 3}, {"interactive": 4, "background": 3})
check_profile(enterprise, {"interactive": 8, "background": 3}, {"interactive": 9, "background": 2})
check_profile({**home, "externalDatabase.host": "", "postgresql.enabled": "true",
               "postgresql.auth.password": "render-test-only"}, {"shared": 1}, {"shared": 1})
gateway = {**home, "gateway.enabled": "true", "gateway.host": "test.example.com", "gateway.className": "cilium"}
ingress = {**home, "ingress.enabled": "true", "ingress.tls[0].secretName": "public-one",
           "ingress.tls[1].secretName": "public-two"}
for values, key, override, error in [
    (gateway, "ai.clientTLSSecrets.shared", name + "-tls", "distinct"),
    (gateway, "gateway.tls.secretName", "ai-shared", "distinct"),
    (ingress, "ai.clientTLSSecrets.shared", "public-two", "distinct"),
    (gateway, "gateway.tls.secretName", "ai-shared ", "valid Secret"),
    (ingress, "ingress.tls[0].secretName", " ai-shared", "valid Secret"),
    (ingress, "ingress.tls[1].secretName", "ai-shared # alias", "valid Secret"),
    (home, "auth.existingSecret", " ai-shared", "valid Secret"),
    (home, "networkPolicy.enabled", "false", "networkPolicy.enabled"),
    (home, "externalDatabase.host", "", "PostgreSQL"),
    (home, "backend.port", 9443, "9443"),
    (home, "fullnameOverride", "a" * 52, "fullnameOverride"),
    (home, "ai.keySecret", "", "keySecret"),
    (home, "ai.caSecret", "", "caSecret"),
    (home, "ai.serverTLSSecret", "", "serverTLSSecret"),
    (home, "ai.clientTLSSecrets.shared", "", "shared"),
    (home, "ai.clientTLSSecrets.shared", "ai-server", "distinct"),
    (home, "ai.clientTLSSecrets.shared", "app-auth", "distinct"),
    (home, "ai.keySecret", "ai-ca", "distinct"),
    (home, "ai.gatewayOnly", "true", "destinationsSecret"),
    (home, "ai.privateOnly", "true", "destinationsSecret"),
    (home, "ai.destinationsSecret", "ai-shared", "distinct"),
    (home, "ai.monitorIdentitiesSecret", "ai-shared", "distinct"),
    (bound, "ai.investigationBindingsSecret", "ai-routes", "distinct"),
    (home, "ai.investigationBindingsSecret", "ai-shared", "distinct"),
    (home, "ai.investigationBindingsSecret", "BAD/SECRET", "ai"),
    (home, "ai.destinationsSecret", "BAD/SECRET", "ai"),
    (home, "ai.caSecret", "BAD/SECRET", "ai"),
    (home, "ai.profile", "small", "profile"),
    (standard, "ai.clientTLSSecrets.interactive", "", "interactive"),
    (standard, "ai.clientTLSSecrets.background", "ai-interactive", "distinct"),
    (standard, "ai.profile", "enterprise", "slots"),
    (enterprise, "ai.slots.background", 0, "background"),
    (enterprise, "ai.replicas.interactive", 257, "interactive"),
]:
    render({**values, key: override}, error=error)
print("AI chart passed: disabled, homelab install/upgrade, standard, enterprise, isolation and invalid values")
PY
