#!/usr/bin/env bash
# Offline checks. Requires Helm, built chart dependencies, jq and Python with PyYAML.
set -euo pipefail
cd "$(dirname "$0")/.."
unset PYTHONOPTIMIZE
"${PYTHON:-python3}" - <<'PY'
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import yaml

chart = "helm/kubecenter"
name = "demo-kubecenter"
impersonator = name + "-impersonator"


def render(values, *, error=None, upgrade=False):
    args = ["helm", "template", "demo", chart, "--namespace", "ops", "-f", "-"]
    if upgrade:
        args.append("--is-upgrade")
    result = subprocess.run(args, input=json.dumps(values), capture_output=True, encoding="utf-8")
    if error:
        assert result.returncode and error in result.stderr, result.stderr
        return
    assert result.returncode == 0, result.stderr
    return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(result.stdout) if d}


def notes(rbac):
    # Helm 3.16 can still contact discovery during an install dry run. Render
    # the actual NOTES via a temporary chart and the offline template command.
    with tempfile.TemporaryDirectory() as tmp:
        copy = Path(tmp) / "kubecenter"
        shutil.copytree(chart, copy)
        templates = copy / "templates"
        source = (templates / "NOTES.txt").read_text(encoding="utf-8")
        (templates / "test-notes.yaml").write_text(
            '{{ define "test.notes" }}' + source + '{{ end }}\n'
            'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test-notes\n'
            'data:\n  notes: {{ include "test.notes" . | quote }}\n', encoding="utf-8")
        result = subprocess.run(["helm", "template", "demo", str(copy), "-f", "-",
                                 "--show-only", "templates/test-notes.yaml"],
                                input=json.dumps({"rbac": rbac}), encoding="utf-8", capture_output=True)
        assert result.returncode == 0, result.stderr
        return yaml.safe_load(result.stdout)["data"]["notes"]


def environment(docs):
    pod = docs["Deployment", name + "-backend"]["spec"]["template"]["spec"]
    return {e["name"]: e.get("value") for e in pod["containers"][0]["env"]}


for upgrade in (False, True):
    default = render({}, upgrade=upgrade)
    assert ("ClusterRoleBinding", impersonator) not in default
    for (kind, _), doc in default.items():
        if kind in ("ClusterRole", "Role"):
            assert all("impersonate" not in rule["verbs"] for rule in doc["rules"])
    env = environment(default)
    assert env["KUBECENTER_AUTH_LOCALUSERGROUPREVIEWED"] == "false"
    assert env["KUBECENTER_AUTH_SHADOWINVENTORYENABLED"] == "false"
    assert env["KUBECENTER_PRIVATEENDPOINTS"] == "[]"
    assert "KUBECENTER_ACCESS_PILOT_DIR" not in env
    assert ("Service", name + "-access") not in default
assert "grants no impersonation" in notes({})
assert "KUBECENTER_ACCESS_PILOT_DIR" not in environment(render({"access":{"pilot":None}}, upgrade=True))
assert "legacy group system:authenticated" in notes({})

db = {"externalDatabase": {"host":"db.example"}, "auth": {"existingSecret":"app-secret"}}
pilot = {"enabled":True, "existingSecret":"hub-secret", "ingressCIDRs":["10.4.5.6/32"]}
values = {**db, "access":{"pilot":pilot}}
managed = render(values, upgrade=True)
directory = "/etc/kubecenter/access"
assert environment(managed)["KUBECENTER_ACCESS_PILOT_DIR"] == directory
spec = managed["Deployment", name + "-backend"]["spec"]
assert spec["replicas"] == 1 and spec["strategy"]["type"] == "Recreate"
assert not any(kind in ("ClusterRole","ClusterRoleBinding") for kind, _ in managed)
peers = name + "-peers"
assert managed["Role", peers]["rules"] == [
    {"apiGroups":["discovery.k8s.io"],"resources":["endpointslices"],"verbs":["list"]}]
binding = managed["RoleBinding", peers]
assert binding["metadata"]["namespace"] == managed["Role", peers]["metadata"]["namespace"] == "ops"
assert binding["roleRef"] == {"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":peers}
assert binding["subjects"] == [{"kind":"ServiceAccount","name":name,"namespace":"ops"}]
headless = render({**values,"frontend":{"enabled":False}})
assert ("Role",peers) not in headless and ("RoleBinding",peers) not in headless
ha = {**pilot,"backendReplicas":2,"sharedStateVerified":True}
ha_values = {**db,"access":{"pilot":ha}}
for upgrade in (False, True):
    dual = render(ha_values,upgrade=upgrade)
    server = dual["Deployment", name + "-backend"]["spec"]
    assert server["replicas"] == 2 and server["minReadySeconds"] == 10
    assert server["strategy"] == {"type":"RollingUpdate","rollingUpdate":{"maxSurge":0,"maxUnavailable":1}}
    assert dual["Deployment", name + "-frontend"]["spec"]["replicas"] == 1
for key in ("enabled","sharedStateVerified"):
    render({**db,"access":{"pilot":{**ha,key:False}}},error="Two managed backends")
render({**ha_values,"auth":{"existingSecret":""}},error="Two managed backends")
render({**ha_values,"externalDatabase":{"host":""}},error="Two managed backends")
for opt in ({"impersonationEnabled":True},{"secretsReaderNamespaces":["ops"]}):
    render({**values,"rbac":opt},error="without legacy impersonation")
pod = spec["template"]["spec"]
secret = pod["volumes"][0]["secret"]
assert secret["secretName"]=="hub-secret" and secret["defaultMode"]==0o440 and not secret.get("optional")
assert {x["key"]:x["path"] for x in secret["items"]} == {x:x for x in ("pins.json","ca.crt","tls.crt","tls.key")}
assert pod["containers"][0]["volumeMounts"] == [{"name":"access","mountPath":directory,"readOnly":True}]
service = managed["Service", name + "-access"]["spec"]
assert service["type"]=="ClusterIP" and service["selector"]==spec["selector"]["matchLabels"]
assert service["ports"]==[{"name":"access-mtls","port":9444,"targetPort":"access-mtls","protocol":"TCP"}]
assert all(p.get("targetPort") not in (9444,"access-mtls") for (kind,n), d in managed.items()
           if kind=="Service" and n!=name+"-access" for p in d["spec"]["ports"])
ingress = managed["NetworkPolicy", name + "-backend"]["spec"]["ingress"]
assert [i["from"] for i in ingress if i["ports"]==[{"port":9444,"protocol":"TCP"}]] == [[
    {"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kc-access"}},
     "podSelector":{"matchLabels":{"app.kubernetes.io/name":"kc-access-agent"}}},
    {"ipBlock":{"cidr":"10.4.5.6/32"}}]]
for bad in ("","app-secret",name):
    render({**db,"access":{"pilot":{"enabled":True,"existingSecret":bad}}}, error="access.pilot.existingSecret")
render({"access":{"pilot":pilot}},error="requires PostgreSQL")
render({**values,"replicaCount":2},error="replicaCount must be 1")
render({**values,"networkPolicy":{"enabled":False}},error="requires networkPolicy")
render({**values,"backend":{"port":9444}},error="backend.port 9444")
for section,key in (("ai","enabled"),("alerting","enabled"),("rubrik","writesEnabled"),("ciliumAgent","execEnabled")):
    render({**values,section:{key:True}},error="requires AI, alerting")

enabled = {"impersonationEnabled": True}
users = {"allowedImpersonateUsers": ["alice", "bob"]}
groups = {"allowedImpersonateGroups": ["k8scenter:users", "team-a"]}
rbac = {**enabled, **users, **groups, "localUserGroupReviewed": True, "shadowInventoryEnabled": True}
endpoints = [{"url": "https://api.example:6443", "cidrs": ["10.0.1.0/24"], "caSHA256": "a" * 64}]
ldap = [{"id": "corp", "immutableIDAttr": "entryUUID"}]
docs = render({"rbac": rbac, "access": {"privateEndpoints": endpoints}, "auth": {"ldap": ldap}}, upgrade=True)
rules = docs["ClusterRole", impersonator]["rules"]
assert rules == [
    {"apiGroups": [""], "resources": ["users"], "verbs": ["impersonate"],
     "resourceNames": users["allowedImpersonateUsers"]},
    {"apiGroups": [""], "resources": ["groups"], "verbs": ["impersonate"],
     "resourceNames": groups["allowedImpersonateGroups"]},
]
binding = docs["ClusterRoleBinding", impersonator]
assert binding["roleRef"]["name"] == impersonator
assert binding["subjects"] == [{"kind": "ServiceAccount", "name": name, "namespace": "ops"}]
env = environment(docs)
assert env["KUBECENTER_AUTH_LOCALUSERGROUPREVIEWED"] == "true"
assert env["KUBECENTER_AUTH_SHADOWINVENTORYENABLED"] == "true"
assert env["KUBECENTER_AUTH_LDAP_0_IMMUTABLEIDATTR"] == "entryUUID"
assert json.loads(env["KUBECENTER_PRIVATEENDPOINTS"]) == endpoints
assert "inherit k8scenter:users" in notes(rbac)

render({"rbac": enabled}, error="requires at least one entry")
for reserved in ("system:authenticated", "system:masters", " System:masters "):
    render({"rbac": {**rbac, "allowedImpersonateGroups": [reserved]}}, error="is forbidden")
for supplied, present, missing in ((users, "users", "Groups"), (groups, "groups", "Users")):
    partial = {**enabled, **supplied}
    role = render({"rbac": partial})["ClusterRole", impersonator]
    assert [r["resources"] for r in role["rules"]] == [[present]]
    assert f"WARNING: rbac.allowedImpersonate{missing} is empty" in notes(partial)
PY

# Exercise inventory against synthetic kubectl output only.
kubectl() {
  case "$1" in
    --context=failed) return 1 ;;
    --context=fixture) ;;
    *) return 2 ;;
  esac
  if [[ "$4" == rolebindings.* ]]; then
    echo '{"items":[{"metadata":{"name":"read","namespace":"billing"},"subjects":[{"kind":"Group","name":"k8scenter:users"}],"roleRef":{"kind":"ClusterRole","name":"view"}},{"metadata":{"name":"ignored"},"subjects":[{"kind":"User","name":"k8scenter:users"}]}]}'
  else
    echo '{"items":[{"metadata":{"name":"global"},"subjects":[{"kind":"Group","name":"k8scenter:users"}],"roleRef":{"kind":"ClusterRole","name":"edit"}}]}'
  fi
}
report=$(source scripts/review-local-user-group.sh fixture)
[[ "$report" == *$'fixture\tbilling\tread\tClusterRole/view'* ]]
[[ "$report" == *$'fixture\t(cluster)\tglobal\tClusterRole/edit'* ]]
[[ "$report" != *ignored* ]]
set +e
(source scripts/review-local-user-group.sh failed) >/dev/null
status=$?
set -e
[[ $status != 0 ]]
echo "Central access chart and group inventory checks passed."
