#!/usr/bin/env bash
# Offline checks. Requires Helm, built chart dependencies, jq and Python with PyYAML.
set -euo pipefail
cd "$(dirname "$0")/.."
unset PYTHONOPTIMIZE
"${PYTHON:-python3}" - <<'PY'
import json
import subprocess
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
    result = subprocess.run(["helm", "install", "demo", chart, "--dry-run=client", "-f", "-"],
                            input=json.dumps({"rbac": rbac}), encoding="utf-8", capture_output=True)
    assert result.returncode == 0, result.stderr
    return result.stdout.split("NOTES:", 1)[1]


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
assert "grants no impersonation" in notes({})
assert "legacy group system:authenticated" in notes({})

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
