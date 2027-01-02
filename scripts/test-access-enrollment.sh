#!/usr/bin/env bash
# Offline by default. Live mode requires a dedicated, single-context kind kubeconfig.
set -euo pipefail
cd "$(dirname "$0")/.."
unset PYTHONOPTIMIZE
"${PYTHON:-python3}" - "$@" <<'PY'
import copy
import json
import os
import pathlib
import subprocess
import sys
import time
import uuid
import yaml

chart = "helm/kubecenter-access"
ns = "kc-access"
team = "kc-enrollment-test"
actor = "system:serviceaccount:kc-access:kc-access-agent"
requester = "system:serviceaccount:kc-access:kc-request"
guard = "kc-access-guard"
prefix = "access.k8scenter.io/"
instance = str(uuid.uuid4())
live = len(sys.argv) == 3 and sys.argv[1] == "--disposable-kind"
if not live and len(sys.argv) != 1:
    sys.exit("usage: test-access-enrollment.sh [--disposable-kind kind-NAME]")
options = dict(installationID=instance, targetID="smoke", generation="local",
               marker=str(uuid.uuid4()), namespaces=[team])
enabled = dict(enabled=True, image="example.invalid/agent@sha256:" + "a"*64,
               origin="https://api.example:6443", hubURL="https://hub.example",
               tlsSecret="target-client")
helm = ["helm"]
if live:
    context = sys.argv[2]
    config = os.environ.get("KUBECONFIG", "")
    assert context.startswith("kind-") and pathlib.Path(config).is_file()
    kubectl = ["kubectl", "--context", context, "--kubeconfig", config, "--request-timeout=10s"]
    helm += ["--kube-context", context, "--kubeconfig", config]


def run(args, body=None, check=True):
    p = subprocess.run(args, input=json.dumps(body) if body is not None else None,
                       encoding="utf-8", capture_output=True, timeout=45)
    if check and p.returncode:
        raise RuntimeError(f"{args[0]} failed: {p.stderr}")
    return p


def render(extra=None, invalid=False):
    result = run(helm + ["template", "pilot", chart, "-n", ns, "-f", "-"],
                 {**options, **(extra or {})}, check=not invalid)
    if invalid:
        assert result.returncode != 0, extra
        return
    docs = [x for x in yaml.safe_load_all(result.stdout) if x]
    for d in docs:
        m = d["metadata"]
        assert m["labels"][prefix+"installation"] == instance
        assert m["labels"][prefix+"target"] == "smoke"
        assert m["annotations"][prefix+"generation"] == "local"
        for rule in d.get("rules", []):
            assert "*" not in json.dumps(rule)
    return {(d["kind"], d["metadata"]["name"]): d for d in docs}


base = render()
assert set(base) == {("ValidatingAdmissionPolicy", guard), ("ValidatingAdmissionPolicyBinding", guard),
                     ("ClusterRole","kc-reader"), ("ClusterRole","kc-editor")}
assert base["ValidatingAdmissionPolicy",guard]["spec"]["failurePolicy"] == "Fail"
assert base["ValidatingAdmissionPolicyBinding",guard]["spec"]["validationActions"] == ["Deny"]
active = render({"guardOnly":False,"agent":enabled})
assert ("ClusterRole","kc-impersonator") not in active
assert ("RoleBinding","kc-reader") not in active and ("RoleBinding","kc-editor") not in active
pod = active["Deployment","kc-access-agent"]["spec"]["template"]["spec"]
assert pod["serviceAccountName"] == "kc-access-agent" and pod["automountServiceAccountToken"]
assert pod["volumes"][0]["secret"]["secretName"] == enabled["tlsSecret"]
assert "--cluster-scope=false" in pod["containers"][0]["args"]
assert active["Role","kc-request-token"]["rules"][0]["resourceNames"] == ["kc-request"]
for bad in [{"clusterScope":True}, {"namespaces":[]}, {"namespaces":["kc-access"]},
            {"namespaces":["kube-system"]}, {"namespaces":[team,team]},
            {"agent":{"enabled":True}}, {"guardOnly":False,"agent":{"enabled":True}},
            {"targetID":"not/a/label"}]:
    render(bad, invalid=True)
bootstrap = render({"bootstrapOnly":True})
assert len(bootstrap)==3 and bootstrap["ClusterRole","kc-impersonator"]["rules"] == []
for role in ("kc-reader","kc-editor"):
    b = bootstrap["RoleBinding",role]
    assert b["subjects"]==[] and b["roleRef"]["name"]==role
print("Access chart render checks passed.", flush=True)
if not live:
    sys.exit(0)


def k(*args, **kwargs):
    return run(kubectl + list(args), **kwargs)


def fetch(kind, name, namespace=None):
    scope = ["-n",namespace] if namespace else []
    return json.loads(k("get", kind, name, "-o","json", *scope).stdout)


def can(who, verb, resource, namespace=team, subresource=None):
    extra = ["--subresource",subresource] if subresource else []
    p = k("--as",who,"auth","can-i",verb,resource,"-n",namespace,*extra,check=False)
    assert p.stdout.strip() in ("yes","no"), p.stderr
    return p.stdout.strip()=="yes"


def update(doc, deny=False, apply=False, operator=False):
    scope = [] if operator else ["--as",actor]
    args = [] if apply else ["--dry-run=server"]
    p = k(*scope, "replace", "-f", "-", *args, body=doc, check=not deny)
    if deny:
        assert p.returncode and "kc-access-guard:" in p.stderr, p.stderr


assert k("config","current-context").stdout.strip()==context
assert k("config","get-contexts","-o","name").stdout.strip()==context
assert k("config","view","--minify","-o","jsonpath={.contexts[0].context.cluster}").stdout.strip()==context
assert k("get","nodes","-l","node-role.kubernetes.io/control-plane","-o","name").stdout.strip().startswith("node/"+context[5:]+"-control-plane")
options["marker"] = fetch("namespace","kube-system")["metadata"]["uid"]
for kind, name in set(active) | set(bootstrap):
    if kind.startswith("Cluster") or kind.startswith("Validating"):
        assert not k("get",kind,name,"--ignore-not-found","-o","name").stdout, (kind,name)
created = []
installed = False
dynamic = False
try:
    for namespace in (ns,team):
        k("create","namespace",namespace)
        created.append(namespace)
    run(helm + ["install","pilot",chart,"-n",ns,"-f","-"], options)
    installed = True
    invalid = copy.deepcopy(bootstrap["RoleBinding","kc-reader"])
    invalid["subjects"] = [{"kind":"Group","apiGroup":"rbac.authorization.k8s.io","name":"invalid"}]
    for _ in range(30):
        status = fetch("ValidatingAdmissionPolicy",guard).get("status",{})
        p = k("create","--dry-run=server","-f","-",body=invalid,check=False)
        if status.get("observedGeneration") and p.returncode and "kc-access-guard:" in p.stderr:
            assert not status.get("typeChecking",{}).get("expressionWarnings"), status
            break
        time.sleep(0.5)
    else:
        raise RuntimeError("no confirmed admission denial before activating authority")
    for d in bootstrap.values():
        k("create","-f","-",body=d)
        if d["kind"]=="ClusterRole":
            dynamic=True

    def upgrade():
        run(helm+["upgrade","pilot",chart,"-n",ns,"-f","-"],{**options,"guardOnly":False})
    upgrade()
    if os.environ.get("KUBECENTER_TEST_DATABASE_URL"):
        subprocess.run(["go", "test", "-tags=accessintegration", "-run", "^TestFullLocalHub$",
                        "-count=1", "-timeout=120s", "-v", "./internal/accessagent"],
                       env={**os.environ, "KC_INSTANCE":instance, "KC_KIND_CONTEXT":context},
                       cwd="backend", check=True)
    assert can(actor,"create","serviceaccounts/kc-request",ns,"token")
    assert not can(actor,"create","serviceaccounts/kc-access-agent",ns,"token")
    assert not can(actor,"update","rolebindings/kc-reader","default")
    assert not can(actor,"update","clusterroles/kc-reader")
    assert not can(actor,"update","validatingadmissionpolicies/"+guard)
    assert not can(requester,"update","rolebindings/kc-reader")
    user,group="k8sc:u:"+"1"*64,"k8sc:g:"+"2"*64
    assert not can(requester,"impersonate","users/"+user)
    assert not can(requester,"impersonate","groups/"+group)
    role=fetch("clusterrole","kc-impersonator")
    for obj in [role,fetch("rolebinding","kc-reader",team),fetch("rolebinding","kc-editor",team)]:
        update(obj)
        probe=copy.deepcopy(obj)
        probe["metadata"]["labels"][prefix+"probe"]="test"
        update(probe,deny=True)
    rule=dict(apiGroups=[""],resources=["users"],verbs=["impersonate"],resourceNames=[user])
    for wrong in [dict(resourceNames=[]),dict(resourceNames=["ordinary-user"]),
                  dict(resources=["groups"]),dict(verbs=["get"]),dict(resourceNames=[user]*257)]:
        update({**role,"rules":[{**rule,**wrong}]},deny=True)
    subjects=[dict(kind="Group",apiGroup="rbac.authorization.k8s.io",name=group)]
    slot=fetch("rolebinding","kc-reader",team)
    update({**slot,"subjects":[{**subjects[0],"name":"ordinary-team"}]},deny=True)
    update({**slot,"subjects":subjects},deny=True,operator=True)
    update({**role,"rules":[rule,dict(rule,resources=["groups"],resourceNames=[group])]},apply=True)
    update({**slot,"subjects":subjects},apply=True)
    upgrade()
    assert fetch("rolebinding","kc-reader",team)["subjects"]==subjects
    assert len(fetch("clusterrole","kc-impersonator")["rules"])==2
    assert can(requester,"impersonate","users/"+user)
    assert can(requester,"impersonate","groups/"+group)
    assert not can(requester,"impersonate","users/"+user+"0")
    def allowed(verb,resource,namespace):
        p=k("--as",user,"--as-group",group,"--as-group","system:authenticated",
            "auth","can-i",verb,resource,"-n",namespace,check=False)
        assert p.stdout.strip() in ("yes","no"),p.stderr
        return p.stdout.strip()=="yes"
    assert allowed("list","pods",team)
    assert not allowed("list","pods","default")
    assert not allowed("get","secrets",team)
    assert not allowed("update","deployments",team)
    update({**fetch("rolebinding","kc-reader",team),"subjects":[]},apply=True)
    update({**fetch("clusterrole","kc-impersonator"),"rules":[]},apply=True)
    assert not allowed("list","pods",team)
    assert not can(requester,"impersonate","users/"+user)
    print("Admission, scoped grants, upgrade preservation and empty-state removal passed.",flush=True)
finally:
    if installed:
        run(helm+["uninstall","pilot","-n",ns])
    if dynamic:
        k("delete","clusterrole","kc-impersonator","--ignore-not-found")
    for namespace in created:
        k("delete","namespace",namespace,"--wait=false")
PY
