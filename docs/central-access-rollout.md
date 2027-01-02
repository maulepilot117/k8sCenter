# Central access rollout

## Compatibility release

The first release keeps legacy authorization in place. Ordinary members still use the local cluster. Remote selection still requires a platform administrator. Inventory does not change those checks. Keep a working local administrator and independent operator access to each cluster during the review.

Three decisions affect a new account.

1. **Sign-in** establishes a k8sCenter identity. An application admin can manage users without a Kubernetes workload role.
2. **Impersonation** lets the backend present a particular Kubernetes username and every mapped group. Missing permissions cause Kubernetes to reject the request. The default chart grants no impersonation.
3. **Authorization** determines what that identity can do. Start with a RoleBinding for the mapped username in the intended namespace. Review any existing user and group bindings first. A ClusterRoleBinding applies across the cluster.

See the Kubernetes guides to [impersonation](https://kubernetes.io/docs/reference/access-authn-authz/user-impersonation/) and [role bindings](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#rolebinding-and-clusterrolebinding).

## Review the local account default

The first administrator maps to `k8scenter:users`. OIDC and LDAP users also receive that group. An existing grant to this group can therefore cover many people. Granting it a role for one new user affects everyone who presents it.

| Account | Group when no mapping is supplied |
|---|---|
| First administrator | `k8scenter:users` |
| New local account before operator review | `system:authenticated` |
| New local account after operator review | `k8scenter:users` |
| Existing account or explicit group mapping | Stored or supplied groups stay unchanged |

The chart rejects all explicit `system:*` impersonation grants. Keep that guard. To use the new default, complete the following procedure on fresh installations and upgrades.

1. As a cluster operator, collect the explicit kubectl contexts for the local cluster and every registered target. Run the read-only report from the repository root with Bash, kubectl and jq. End users need no kubeconfig.

   ```sh
   bash scripts/review-local-user-group.sh local-ops dev-ops prod-ops
   ```

2. Require a successful exit and the completion message. Failure to list either resource on any target makes the report incomplete. Each row identifies the context, namespace or cluster scope, binding and referenced role. A header alone after success means no matching native group bindings were found in the supplied contexts.
3. Check each referenced Role or ClusterRole, including aggregated permissions. Check any other authorizers, k8sCenter feature policies and directory mappings that use this group. Record the review and approval with the deployment change. If any newly inherited right is unintended or unknown, keep the switch off. Use reviewed explicit group mappings for individual new users instead.
4. Set `rbac.localUserGroupReviewed: true` only after approval. This deployment-level confirmation changes future local creations with omitted or empty groups on both password and passkey paths. Outside Helm, the equivalent is `KUBECENTER_AUTH_LOCALUSERGROUPREVIEWED=true`. Reverting the setting affects only subsequent creations. Recheck users created during the rollout separately.

## Enable named impersonation on the local cluster

Merge the following example with existing reviewed values. Replace the sample names with the exact Kubernetes identities. Helm replaces lists, so retain any existing authorized entries deliberately. Add every forwarded group for OIDC and LDAP users, including configured prefixes.

```yaml
rbac:
  localUserGroupReviewed: true
  impersonationEnabled: true
  allowedImpersonateUsers:
    - platform-operator
    - jane.doe
  allowedImpersonateGroups:
    - k8scenter:users
```

Inspect the rendered ClusterRole and service account binding before deployment. The chart permits partial lists for operators who supply separate grants. Installation notes warn when either required list is absent. A service account list cannot substitute for a username or group list. These rules apply only to the local installation. Registered targets have their own credentials and permissions.

After deployment, create a non-admin account, check its returned mapping and confirm that sign-in works. On a disposable target, verify the caller's actual rights before and after granting a namespace RoleBinding. Test a second namespace without that binding. Remove the test binding and confirm the expected loss of access. Preserve evidence of any rights that remain from other grants.

## Collect and review shadow inventory

Set `rbac.shadowInventoryEnabled: true` only after deciding who may read and retain the inventory. The default is false. For LDAP, configure `auth.ldap[].immutableIDAttr` with a verified stable identifier such as `entryUUID` or `objectGUID`. The backend observes **new verified sign-ins**. Refreshing a session does not update the evidence. Have a representative set of local, LDAP and OIDC users sign in again. A failed observation or missing stable identifier leaves legacy sign-in available.

After deploying the schema, supply a read-only PostgreSQL connection through `KUBECENTER_INVENTORY_DATABASE_URL` in a protected operator environment. From the repository root run the following command.

```sh
cd backend && go run ./cmd/access-inventory
```

The command prints sensitive JSON containing names, group mappings and roles to stdout. Keep it accessible to administrators only. Avoid shared terminals, CI logs and public issue attachments. It runs no migrations and does not query Kubernetes. Review unobserved accounts, conflicting aliases and identities needing fresh sign-in alongside the separate native binding report. Missing evidence is an unresolved case.

To compare two protected reports from one installation, run `go run ./cmd/access-inventory diff before.json after.json` from `backend/`. This offline comparison shows changes in observed membership, evidence state and proposed grant sources by principal ID. Compare the reports' local account mappings and alias conflicts separately. The comparison cannot determine permissions inherited through native Kubernetes bindings.

## Approve a private endpoint

`access.privateEndpoints` defaults to an empty list. For an approved private API, set its exact HTTPS origin including port as `url`, the lowercase SHA-256 digest of the exact CA PEM bytes as `caSHA256`, and narrow, canonical RFC1918 or IPv6 ULA networks as `cidrs`. Keep the network route and TLS trust in place. This setting grants no workload access.

## Register and rotate a remote credential

Before registering a new CA-backed target, grant its request service account permission to read the target marker. Add this rule to its existing ClusterRole.

```yaml
- apiGroups: [""]
  resources: ["namespaces"]
  resourceNames: ["kube-system"]
  verbs: ["get"]
```

Registration records the namespace UID and the verified request account name and UID. Keep those stable across rotations. For a target registered before this release, rotate while its previous token still works so the hub can verify both identities. A different cluster or a recreated account requires review. Insecure TLS registrations cannot use in-place rotation. Confirm the new revision and named impersonation readiness separately. An API response alone does not confirm workload permissions.

## Offline verification

Run `bash scripts/test-central-access-chart.sh` for the offline chart and inventory fixture checks. The test requires built chart dependencies, Helm, jq and Python 3 with PyYAML. Set `PYTHON` if the interpreter has a different name.
