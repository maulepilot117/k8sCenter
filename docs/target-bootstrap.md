# Managed access pilot

**Use a dedicated pilot installation.** This changes the entire hub's available routes and sets a one-way PostgreSQL flag. A restart with the pilot disabled will refuse to start against that database. Complete the [shadow inventory and administrator review](central-access-rollout.md), test recovery from a database backup and retain independent operator access to each target before enabling it. End users sign in to k8sCenter. Only operators need Kubernetes credentials for bootstrap and recovery.

## Decide what to enroll

- Use a hub and matching agent build from the same reviewed revision. Build the agent from the repository root with `docker build -f backend/Dockerfile.access-agent -t "$AGENT_IMAGE" backend`. Publish through your approved process and use the immutable registry digest.
- Enroll one installation per target. Both catalog roles are available in **every** selected namespace. Approve only existing workload namespaces. Exclude the hub namespace, `kc-access` and system namespaces. Kubernetes grants from other bindings are additive. Review broad grants to authenticated subjects, either service account and the reserved `k8sc:` identities across all authorizers. Keep other identity providers and automation from issuing those identities.
- The pilot supports up to 256 namespaces, 256 distinct synthetic users and 256 distinct synthetic groups per target. Cluster-wide grants are disabled. The hub permits list and get of pods, services, deployments, replica sets, stateful sets and daemon sets. Editors can also scale deployments and stateful sets after step-up. The Kubernetes roles allow watches and the editor role also permits patching those scale subresources. Workload specifications can contain confidential values.
- Require Kubernetes 1.30 or later with [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) and its enforcement enabled, [RBAC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/) and [TokenRequest](https://kubernetes.io/docs/concepts/security/service-accounts/). Test on the intended Kubernetes version and CNI. Restrict access to the `kc-access` namespace and its Secrets, workload creation, admission policies and bindings to trusted operators.
- The agent needs DNS, HTTPS to its local API and TLS 1.3 to a private hub address on port 9444. The hub needs PostgreSQL and its own verified HTTPS route to each target API. For remote targets arrange private routing to the internal Service, DNS, firewall and CNI rules. Do not use public Ingress, browser proxies or a TLS-terminating intermediary for agent traffic.

## Register the target

The administrative [inventory](central-access-rollout.md) provides `installationId` and `registeredTargets`. For an existing target use its exact ID and generation. For the local target use generation `local` and the exact in-cluster HTTPS API origin used by the hub's Kubernetes client, including port. Verify the service IP and port in the hub cluster. For IPv6 enclose the address in brackets.

For a new remote target, a stepped-up local administrator reserves a name via `POST /api/v1/admin/access/targets` with a unique `Idempotency-Key` and JSON fields `name`, `displayName`, `apiServerUrl` and `caCert` (PEM). Use an HTTPS origin with explicit port and no trailing slash, query or path. For private APIs configure the exact `access.privateEndpoints` URL, SHA-256 of the original CA PEM bytes and approved CIDRs before registration. Record the returned ID and UTC generation exactly. Complete enrollment before expiration or cancel the unused reservation. The target operator independently confirms the cluster marker and origin.

The examples run from the repository root in Bash. Set `TARGET` and `HUB` to the approved operator contexts. Confirm which cluster each names.

```bash
kubectl --context "$TARGET" get ns kube-system -o jsonpath='{.metadata.uid}{"\n"}'
kubectl --context "$TARGET" get ns team-a
kubectl --context "$HUB" -n default get service kubernetes
```

Create a private CA and issue a separate client certificate with client authentication usage for every target. Issue the hub server certificate for server authentication with a DNS SAN matching the exact agent hostname, for example `demo-kubecenter-access.ops.svc`. Keep CA private keys offline. Provision only the client identity and server trust bundle on the target. Replace all examples in `target.yaml` with reviewed values.

```yaml
installationID: "<inventory installationId>"
targetID: "<target ID>"
generation: "local"
marker: "<UID of target kube-system namespace>"
namespaces: [team-a]
agent:
  image: "registry.example/agent@sha256:<64 lowercase hex characters>"
  origin: "https://10.96.0.1:443"
  hubURL: "https://demo-kubecenter-access.ops.svc:9444"
  tlsSecret: target-client
```

## Install the guard first

Inspect the rendered names for collisions. Stop on any existing resource or foreign owner. The chart reserves `kc-reader`, `kc-editor`, `kc-impersonator`, `kc-access-guard`, `kc-request-checks` and agent resources. Keep the guard and dynamic objects outside any controller that adds tracking metadata.

```bash
chart=helm/kubecenter-access
h=(--kube-context "$TARGET" -n kc-access -f target.yaml)
helm template pilot "$chart" "${h[@]}" --set guardOnly=false,agent.enabled=true
kubectl --context "$TARGET" create namespace kc-access
kubectl --context "$TARGET" -n kc-access create secret generic target-client \
  --from-file=ca.crt=server-ca.pem --from-file=tls.crt=client.crt --from-file=tls.key=client.key
helm install pilot "$chart" "${h[@]}"
kubectl --context "$TARGET" get validatingadmissionpolicy kc-access-guard -o yaml
kubectl --context "$TARGET" get validatingadmissionpolicybinding kc-access-guard -o yaml
```

Check for observed generation matching the policy generation, no expression warnings, `failurePolicy: Fail` and `validationActions: [Deny]`. Stop on discrepancies. The one-time bootstrap creates empty objects. Use `kubectl create` exactly once. Applying, reconciling or storing this output as a Helm release can overwrite runtime state or introduce unsupported ownership metadata.

```bash
set -o pipefail
helm template pilot "$chart" "${h[@]}" --set bootstrapOnly=true |
  kubectl --context "$TARGET" create -f -
kubectl --context "$TARGET" get clusterrole kc-impersonator -o json |
  kubectl --context "$TARGET" replace --dry-run=server -f -
```

**The last command must fail** with `kc-access-guard: only agent updates to existing dynamic objects are permitted`. A successful write, timeout or an unrelated authorization error does not prove enforcement. Resolve the cause before granting the agent rights. If bootstrap partially succeeds, inspect each object's UID, role reference and ownership before proceeding. Dynamic objects have exactly the labels `access.k8scenter.io/installation` and `access.k8scenter.io/target` and the annotation `access.k8scenter.io/generation`.

```bash
helm upgrade pilot "$chart" "${h[@]}" --set guardOnly=false,agent.enabled=true
kubectl --context "$TARGET" -n kc-access rollout status deploy/kc-access-agent --timeout=2m
kubectl --context "$TARGET" -n kc-access logs deploy/kc-access-agent
openssl x509 -in client.crt -outform DER | openssl dgst -sha256
```

The agent now has named `bind` and `escalate` permissions and can request a short-lived token only for `kc-request`. The admission guard must remain active throughout its lifetime. The agent logs the observed catalog digest even before the hub accepts it. Confirm two entries per namespace and independently check the live namespace, role and binding UIDs, rules and ownership against the approved target. Investigate unexpected changes before pinning.

## Enable the hub

Prepare `pins.json` as a JSON array with one record per approved target. Use the **client leaf certificate DER** SHA-256 and reviewed catalog digest, both lowercase hexadecimal. Never store tokens, keys or certificate bodies in Helm values.

```json
[{
  "targetId": "<target ID>",
  "generation": "local",
  "marker": "<UID of target kube-system namespace>",
  "origin": "https://10.96.0.1:443",
  "requestSA": "system:serviceaccount:kc-access:kc-request",
  "catalogDigest": "<reviewed digest>",
  "certificateSHA256": "<client leaf digest>"
}]
```

Prepare `hub-pilot.yaml`. Keep the full existing PostgreSQL, authentication, image and network settings in reviewed `hub-values.yaml`. Use a single replica and an enforcing NetworkPolicy CNI. Disable AI, alerting, Rubrik writes and Cilium exec. The listener accepts traffic from agent pods in `kc-access` and optionally restricted routed source CIDRs in `access.pilot.ingressCIDRs`. Validate the addresses actually seen by the hub network policy.

```yaml
access:
  pilot:
    enabled: true
    existingSecret: hub-access-v1
    ingressCIDRs: []
```

```bash
kubectl --context "$HUB" -n ops create secret generic hub-access-v1 \
  --from-file=pins.json --from-file=ca.crt=client-ca.pem \
  --from-file=tls.crt=server.crt --from-file=tls.key=server.key
helm upgrade demo helm/kubecenter --kube-context "$HUB" -n ops \
  -f hub-values.yaml -f hub-pilot.yaml
kubectl --context "$HUB" -n ops rollout status deploy/demo-kubecenter-backend --timeout=3m
```

The backend reads the four files from `/etc/kubecenter/access` at startup and uses a separate ClusterIP listener. The first deployment uses Recreate, so plan downtime. Drain all earlier processes before enabling managed mode. The pilot exposes dedicated access routes and a restricted set of login, account and administration routes. Legacy resource clients, general cluster management, watches and exec are unavailable through this pilot API. For a subsequent target, changed endpoint approval or updated pins, use the [offline configuration change procedure](central-access-rollout.md#change-pinned-settings-offline) before starting the updated hub. Never restart old replicas while the pin is unset.

## Verify, rotate and retire

1. Verify the target, catalog and status in `GET /api/v1/admin/access/targets` and `/api/v1/admin/access/catalog`. Confirm a member with no grants sees no workload access. Use the stepped-up admin preview and commit flow to assign reader access to a test group in one namespace. Wait for the applied revision. Sign in as the member and verify reads in that namespace and denial in a second namespace through `/api/v1/access/targets/{targetID}/namespaces/{namespace}/pods`. Confirm scaling is denied. Revoke membership, retry with the existing session and verify the corresponding objects on the target. Treat pending or blocked state as incomplete.
2. For client rotation, pin the new digest and temporarily supply the old one as `previousSHA256` with `previousUntil` in UTC at most 24 hours ahead. Perform an [offline repin](central-access-rollout.md#change-pinned-settings-offline) with the overlapping hub Secret. Update the target client Secret. The agent reloads its files every poll. Confirm that the current revision in `access_work` has a fresh `observed_at` and `observed_by` equals the new client leaf DER SHA-256 digest. Perform a second offline repin to remove the overlap. For issuer changes install trust before changing issuers, repinning offline for each client CA bundle change. Confirm a fresh observation after every change.
3. For routine upgrades preserve the target ID, generation, namespace set and object UIDs. Never include `bootstrapOnly` in upgrade values. For catalog drift, namespace recreation or guard replacement, suspend access and investigate. Do not repin unknown objects. A changed UID may require a fresh enrollment.
4. To retire a target, revoke its grants and confirm removal in Kubernetes while the agent is connected. For emergency isolation, a trusted target operator can remove the `kc-impersonator` and `kc-access-agent` ClusterRoleBindings and the agent's namespace bindings, then stop the agent. Check for outstanding credentials and other independent grants. Removing a pin alone cannot erase existing target RBAC. After disabling agent authority, remove the verified dynamic RoleBindings and `kc-impersonator` ClusterRole, uninstall the target release and remove its dedicated client Secret. Keep enforcement until the agent has no write authority. Preserve evidence and retire the client certificate. Do not disable pilot mode or reuse a pre-pilot backup without isolating old credentials and reconciling revocations.

Run `bash scripts/test-central-access-chart.sh` and `bash scripts/test-access-enrollment.sh` offline. The live fixture requires a fresh single-context kind kubeconfig and explicit `--disposable-kind kind-NAME`. It creates and removes dedicated test namespaces and cluster-wide resources. Never run the live fixture against a shared target.

With `KUBECENTER_TEST_DATABASE_URL` set to a disposable PostgreSQL server that allows database creation, the same live command runs the Go hub and agent over mutual TLS. It migrates a throwaway database, verifies a grant using the request service account and checks revocation both at the hub and against Kubernetes. This fixture triggers synchronization directly. Its elapsed times exclude the agent polling interval.
