"""Reconcile one isolated scanner per in-use filesystem PVC. No access to volume data."""
import json
import os
from pathlib import Path
import ssl
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import Request, urlopen

LABEL = "app.kubernetes.io/name"
APP = "kc-pvc-auto"
PREFIX = APP + "-"
SA = Path("/var/run/secrets/kubernetes.io/serviceaccount")


class Api:
    def __init__(self):
        host = os.environ["KUBERNETES_SERVICE_HOST"]
        if ":" in host:
            host = f"[{host}]"
        self.base = f"https://{host}:{os.environ['KUBERNETES_SERVICE_PORT_HTTPS']}/api/v1/"
        self.context = ssl.create_default_context(cafile=str(SA / "ca.crt"))

    def request(self, path, method="GET", body=None):
        headers = {"Authorization": "Bearer " + (SA / "token").read_text().strip(),
                   "Content-Type": "application/json"}
        data = None if body is None else json.dumps(body).encode()
        request = Request(self.base + path, data=data, headers=headers, method=method)
        with urlopen(request, context=self.context, timeout=15) as response:
            return json.load(response)

    def items(self, resource):
        cursor = ""
        while True:
            page = self.request(resource + "?" + urlencode({"limit": 100, "continue": cursor}))
            yield from page["items"]
            cursor = page["metadata"].get("continue")
            if not cursor:
                return


def key(obj):
    return obj["metadata"]["namespace"], obj["metadata"]["name"]


def eligible(claim):
    spec = claim["spec"]
    return (not claim["metadata"].get("deletionTimestamp")
            and claim.get("status", {}).get("phase") == "Bound"
            and spec.get("volumeName") and spec.get("volumeMode", "Filesystem") == "Filesystem"
            and "ReadWriteOncePod" not in spec["accessModes"])


def consumers(pod):
    """Use the running container's actual identity, including image defaults."""
    meta, spec, status = pod["metadata"], pod["spec"], pod.get("status", {})
    if (meta.get("deletionTimestamp") or status.get("phase") != "Running"
            or not spec.get("nodeName") or spec.get("os", {}).get("name", "linux") != "linux"):
        return
    volumes = {v["name"]: v["persistentVolumeClaim"]["claimName"]
               for v in spec.get("volumes", []) if "persistentVolumeClaim" in v}
    if not volumes:
        return
    running = {s["name"]: s for s in status.get("containerStatuses", [])
               if "running" in s.get("state", {})}
    for c in spec["containers"]:
        if c["name"] not in running:
            continue
        user = running[c["name"]].get("user", {}).get("linux", {})
        context = {**spec.get("securityContext", {}), **c.get("securityContext", {})}
        # Never inherit root or assign an arbitrary storage owner's credentials.
        uid = user.get("uid", context.get("runAsUser")) or 65532
        gid = user.get("gid", context.get("runAsGroup")) or 65532
        for mount in c.get("volumeMounts", []):
            if mount["name"] in volumes:
                yield (meta["namespace"], volumes[mount["name"]]), (
                    uid == 65532, meta["uid"], meta["name"], spec["nodeName"], uid, gid)


def scanner(claim, consumer, config):
    ns, name = key(claim)
    _, owner, pod, node, uid, gid = consumer
    return {
        "apiVersion": "v1", "kind": "Pod",
        "metadata": {
            "namespace": ns, "name": PREFIX + claim["metadata"]["uid"],
            "labels": {LABEL: APP},
            "annotations": {"kc-pvc-claim": name, "kc-pvc-volume": claim["spec"]["volumeName"]},
            "ownerReferences": [{"apiVersion": "v1", "kind": "Pod", "name": pod, "uid": owner}],
        },
        "spec": {
            "automountServiceAccountToken": False, "enableServiceLinks": False,
            "terminationGracePeriodSeconds": 5,
            "nodeSelector": {"kubernetes.io/os": "linux"},
            "affinity": {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {
                "nodeSelectorTerms": [{"matchFields": [
                    {"key": "metadata.name", "operator": "In", "values": [node]}]}]}}},
            "securityContext": {"runAsNonRoot": True, "runAsUser": uid, "runAsGroup": gid,
                                "seccompProfile": {"type": "RuntimeDefault"}},
            "containers": [{
                "name": "collector", "image": config["image"],
                "command": ["python3", "-I", "-B", "-c", config["script"]],
                "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                    "capabilities": {"drop": ["ALL"]}},
                "resources": {"requests": {"cpu": "5m", "memory": "16Mi"},
                              "limits": {"cpu": "100m", "memory": "64Mi"}},
                "ports": [{"name": "metrics", "containerPort": 9808}],
                "readinessProbe": {"tcpSocket": {"port": 9808}, "periodSeconds": 3},
                "volumeMounts": [{"name": "data", "mountPath": "/claim", "readOnly": True,
                                  "recursiveReadOnly": "Enabled"}],
            }],
            "volumes": [{"name": "data", "persistentVolumeClaim": {"claimName": name, "readOnly": True}}],
        },
    }


def plan(claims, pods, config):
    active = {key(c): c for c in claims if eligible(c) and c["metadata"]["uid"] not in config["manual"]}
    desired, current, choices, manual = {}, {}, {}, set()
    for pod in pods:
        ns, name = key(pod)
        spec = pod["spec"]
        if pod["metadata"].get("labels", {}).get(LABEL) == APP and name.startswith(PREFIX):
            current[ns, name] = pod
            continue
        if any(c.get("command") == ["python3", "-I", "-B", "/app/collector.py"]
               for c in spec["containers"]):
            manual.update((ns, v["persistentVolumeClaim"]["claimName"])
                          for v in spec.get("volumes", []) if "persistentVolumeClaim" in v)
            continue
        for ref, user in consumers(pod):
            if ref in active:
                choices.setdefault(ref, []).append(user)
    if not config["drain"]:
        for ref, users in choices.items():
            if ref in manual:
                continue
            claim = active[ref]
            ident = ref[0], PREFIX + claim["metadata"]["uid"]
            old = current.get(ident, {})
            owners = {o["uid"] for o in old.get("metadata", {}).get("ownerReferences", [])}
            # Avoid moving the scanner on every replica change.
            user = min(users, key=lambda u: (u[0], u[1] not in owners, u))
            desired[ident] = scanner(claim, user, config)
    for ident, pod in current.items():
        wanted = desired.get(ident)
        meta = pod["metadata"]
        if meta.get("deletionTimestamp"):
            continue
        if wanted and pod.get("status", {}).get("phase") not in ("Failed", "Succeeded"):
            fields = ("ownerReferences", "annotations")
            security = pod["spec"].get("securityContext", {})
            if (all(meta.get(f) == wanted["metadata"][f] for f in fields)
                    and all(security.get(k) == v for k, v in wanted["spec"]["securityContext"].items())
                    and pod["spec"].get("affinity") == wanted["spec"]["affinity"]):
                continue
        yield "DELETE", ident, {"preconditions": {"uid": meta["uid"]}}
    for ident, pod in desired.items():
        if ident not in current:
            yield "POST", ident, pod


def reconcile(api, config):
    # Finish both paginated lists before issuing any writes. A failed list is never empty.
    changes = list(plan(api.items("persistentvolumeclaims"), api.items("pods"), config))
    for method, (ns, name), body in changes:
        path = f"namespaces/{ns}/pods" + ("/" + name if method == "DELETE" else "")
        try:
            api.request(path, method, body)
            print(method, ns, name)
        except HTTPError as error:
            print(method, ns, name, "HTTP", error.code)
    return len(changes)


if __name__ == "__main__":
    client = Api()
    settings = json.loads(Path("/app/config.json").read_text())
    first = True
    while True:
        try:
            count = reconcile(client, settings)
            if first or count:
                print("Discovery complete, planned changes:", count)
            first = False
        except (URLError, OSError, ValueError, KeyError) as exc:
            print("Discovery failed:", type(exc).__name__, getattr(exc, "code", ""))
        time.sleep(30)
