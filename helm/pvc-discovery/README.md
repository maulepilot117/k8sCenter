# Automatic PVC usage discovery

Install once per cluster. Every 30 seconds the controller lists pods and PVCs in
all namespaces. It starts one scanner on a running consumer's Linux node for each
bound filesystem claim. The pod's name includes the PVC UID, and its owner
reference points to the consumer. When the consumer disappears the scanner is
removed. If another consumer is active the controller selects it on a subsequent
pass. A short-lived job can finish between polls or before the first scrape.

This uses the [single-claim scanner](../pvc-usage/README.md) without modifying
the workload. The controller never mounts claims. Scanners have no API token,
mount one claim recursively read-only and export only totals and scan status.
The first scan starts at launch. Subsequent walks start five minutes after the
previous walk finishes. The PodMonitor scrapes ready scanners every 30 seconds.
A failed or stale scan shows **Not measured**. The bound capacity may differ
from a filesystem quota.

## Requirements and scope

- Kubernetes 1.33+ with [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/),
  Linux nodes supporting recursive read-only mounts, Cilium with policy enforcement
  and a Prometheus Operator selecting this PodMonitor across namespaces.
- The release needs a dedicated, trusted namespace. Its service account can list
  pods (including their specs) and PVCs cluster-wide. Kubernetes RBAC grants pod
  create/delete. The admission policy restricts those writes to scanner pods.
  Keep the policy and its Deny binding in place whenever the ClusterRoleBinding
  exists. Protect the namespace, account and policies as cluster administration
  resources. The controller decides which PVCs are active. Admission constrains
  pod shape and does not verify a live consumer.
- The check covers regular running containers. Block volumes and
  ReadWriteOncePod claims are excluded. Additional mounts can affect failover
  on single-node storage. Restricted scheduling, injected sidecars, inaccessible
  directories or incompatible storage may prevent collection. The scanner
  uses the container's effective UID/GID or explicit security context, falling
  back to 65532 for root or unknown IDs. It never changes ownership. A subPath
  consumer triggers measurement of the whole claim.
- A manual scanner using the original command takes precedence. Include its
  PVC UID in `manualUIDs` for continuous exclusion across restarts. This keeps
  explicitly monitored scheduled backups mounted between runs. Reusing a PVC
  name with a new UID does not inherit an old exclusion. Reserve the pod label
  `app.kubernetes.io/name=kc-pvc-auto` for this chart.

## Install from the repository root

Set `manualUIDs` in a private Helm values file if needed. Use the same file
on both commands or preserve the release values on upgrade. Supply the trusted
scanner from the same checkout on initial installation.

```sh
helm install kc-pvc-discovery ./helm/pvc-discovery -n kc-pvc-discovery --create-namespace \
  --set-file scanner=helm/pvc-usage/collector.py
kubectl get validatingadmissionpolicy kc-pvc-discovery -o jsonpath='{.status}'
kubectl get validatingadmissionpolicybinding kc-pvc-discovery -o yaml
kubectl get ciliumclusterwidenetworkpolicy kc-pvc-discovery -o jsonpath='{.status}'
```

Check that the policy has observed its generation without type errors, the
binding enforces Deny, and Cilium reports Valid. Only then enable writes.

```sh
helm upgrade kc-pvc-discovery ./helm/pvc-discovery -n kc-pvc-discovery --reuse-values --set enabled=true
kubectl -n kc-pvc-discovery logs deployment/kc-pvc-discovery
kubectl get pods -A -l app.kubernetes.io/name=kc-pvc-auto
```

Verify `kubecenter_pvc_scan_success` and `kubecenter_pvc_used_bytes` in
Prometheus. Check the namespace, persistentvolumeclaim and volumename labels.
Compare an expendable test workload with `du -sk` on its mount. After the
workload stops, confirm the scanner goes away and no idle claim starts one.

## Disable and uninstall

Drain before changing the pinned scanner code/image or removing the release.
The guard checks the exact command on deletion as well as creation. Wait for
the automatic scanners to disappear before disabling the binding.

```sh
helm upgrade kc-pvc-discovery ./helm/pvc-discovery -n kc-pvc-discovery --reuse-values --set drain=true
kubectl get pods -A -l app.kubernetes.io/name=kc-pvc-auto
# When no automatic scanners remain
helm upgrade kc-pvc-discovery ./helm/pvc-discovery -n kc-pvc-discovery --reuse-values --set enabled=false
helm uninstall kc-pvc-discovery -n kc-pvc-discovery
```

Run unit tests with `python -B helm/pvc-discovery/test_controller.py`.
Lint with `helm lint helm/pvc-discovery --set-file scanner=helm/pvc-usage/collector.py`.
