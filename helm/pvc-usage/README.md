# Measuring a single PVC

Install one release per opted-in filesystem claim in the claim's namespace.
This is separate from the k8sCenter release. The dashboard reads bound PV
capacity from kube-state-metrics, even without this collector. Claims without
a fresh measurement show **Not measured** for usage.

The collector mounts the claim read-only, walks metadata as the workload's
non-root UID/GID, and counts allocated blocks and distinct inodes. Directory
access still grants access to sensitive storage. Use only on approved claims.
It publishes totals and scan status without paths or file contents, has no
service account token and requires no RBAC grants. Network policy must be
enforced by the cluster. Allow Prometheus to select the PodMonitor in this
namespace and set `podMonitorLabels` if the operator requires labels.

Use a Linux node with recursive read-only mount support, a Bound claim and
a storage driver that allows another reader on the workload node. Do not use
with ReadWriteOncePod. Set the node to the current workload's hostname.
For movable single-node volumes this additional mount can prevent failover.
Uninstall the collector before moving, deleting or replacing the claim.

Example for a workload with UID and GID 10001, after verifying its node and
claim binding with kubectl

```sh
helm install loki-meter ./helm/pvc-usage -n monitoring \
  --set claimName=storage-loki-0,volumeName="$PV_NAME",node="$NODE",uid=10001,gid=10001
helm uninstall loki-meter -n monitoring
```

Prometheus scrapes every 30 seconds. The next walk starts five minutes after
the previous walk finishes. Metadata walks can be expensive on large shares.
Check `kubecenter_pvc_scan_success` and collector resource usage before
expanding coverage. Failed scans and samples over ten minutes old suppress
usage. The walk is not an atomic snapshot. Counts reflect blocks reported by
the filesystem, including directories, and may differ from backend storage
charges after compression or deduplication. The bound size is not necessarily
a hard limit.

Run `python3 -B test_collector.py` from this directory on Linux with GNU du.
