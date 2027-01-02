# Central access rollout

**Choose the operating mode before upgrading.** Standard mode keeps the existing dashboard and the per-cluster rules below. Managed mode is a separate, opt-in installation profile. It gives ordinary members access across enrolled targets through a single k8sCenter sign-in. Activation applies to the whole hub. A database latch prevents a later standard-mode startup with this build. There is no mixed-mode routing.

For managed deployment, complete the compatibility inventory below, then follow [managed cutover](#managed-cutover) and [target bootstrap](target-bootstrap.md). Keep a tested operator credential outside the hub. Users never need an individual kubeconfig for managed operations.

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

## Managed cutover

1. Rehearse on a separate installation. Record the installation ID, policy revision, cluster IDs and generations, endpoint fingerprints, catalog and native binding UIDs, two tested local administrative sign-ins and the approved passkey hostname. Back up PostgreSQL and protect the matching keys separately. Export changes and revocations outside the database. Never use a backup as proof of current permission.
2. Compare the inventory and planned grants against current effective rights. Resolve every unexplained difference. Explicitly approve each target and namespace. Do not adopt existing bindings. Keep independent grants under their owners' control. Remove the hub's legacy impersonation and Secret reader opt-ins in the managed values. The target agent manages its own named allowlists.
3. Use persistent Secrets and PostgreSQL. Require verified HTTPS for OIDC issuer and redirect, verified LDAPS or StartTLS and an immutable LDAP identifier. Never reuse a provider ID for a different directory. Keep recovery access when making identity changes. A user with the same display name or DN can have a different immutable subject.
4. Stop all existing hub processes, including previous revisions and GitOps reconciliation that might restore them. Isolate traffic during cutover. Take a final backup. Enable the [dedicated agent and hub](target-bootstrap.md) on **one** backend first. Use only an in-cluster backend. After activation, require fresh sign-in. No fallback to standard mode or automatic import of legacy workload privileges is available.
5. Sign in as a local administrator and open `/settings/access`. In **Directory**, create a local user or have a provider user sign in. The principal appears after sign-in. Create a local group and membership or use the exact provider, instance and group key. Provider memberships are read-only. In **Assignments**, select the subject and enrolled namespace role, give a reason, review changes and confirm. Wait for observed readiness. Verify with the member in another browser. Remove a direct grant and verify any surviving group grant separately. Inspect **History**.
6. Confirm the last usable local administrator cannot be removed. Test suspension against an already open session and confirm reactivation requires sign-in. Expired directory evidence requires renewal. Locally suspend immediately when an upstream removal cannot wait. Do not assume an issuer has already exposed a membership change.

The pilot permits reads of the six workload types listed in the [catalog](target-bootstrap.md#decide-what-to-enroll). Editors can also scale deployments and stateful sets on the web. Mobile is read-only. All access requires an explicit namespace. Cluster-wide grants, raw resource editing, exec, streaming, port forwarding, proxies, watches, notifications, Helm jobs, backups, AI and legacy dashboards are unavailable. Standard-mode credentials and grants outside the hub remain independently effective. Do not migrate users who need unsupported workflows.

## Two managed backend replicas

After a verified single-backend cutover set `access.pilot.backendReplicas=2` and `access.pilot.sharedStateVerified=true`. Keep `replicaCount=1`. Require `auth.existingSecret`, the dedicated pilot Secret, external PostgreSQL and identical pinned configuration. Ensure every process uses the same writable database. Budget for two connection pools and temporary overlap with a terminating pod. Check startup logs for the effective maximum and monitor pool waits. Keep room for migrations, maintenance and operator sessions.

| Operation | Coordination |
|---|---|
| Sessions, callback state, step-up and sign-in throttling | Shared PostgreSQL, single-use refresh and callback operations, current session and account checks on each managed request |
| Setup and role changes | Transactional locks for first account and last usable administrator, policy revision and idempotency keys |
| Target synchronization | Per-generation database lease and current revision, digest and peer checks before accepting observations |
| Administrative maintenance | Idempotent expired-row cleanup and bounded audit deletion. Frontend EndpointSlice trust is refreshed independently on each backend. |
| Legacy workers and streams | Dedicated startup excludes ESO, alerting, notification delivery, digest, Helm, AI and general informer workers. Standard mode remains single-replica. |

Check both pods' readiness, exercise login and refresh on different pods, then replace one pod at a time and repeat. Rolling updates use zero surge and one unavailable backend. Only roll between builds with compatible schemas, session formats and configuration pins. A healthy backend does not imply a ready target. Check each target after a restart. This option provides backend redundancy only. Plan PostgreSQL, frontend, ingress, agent, network and node availability separately.

For rollback, freeze traffic and assignments. Scale to one compatible managed backend using the same database, keys, pins and current policy. The one-backend chart uses Recreate. Preserve the latch, installed schema, tombstones and audit evidence. Never deploy pre-latch binaries, clear `pilot_enabled`, force a migration down or restore old grants to recover availability.

## Change pinned settings offline

The first managed startup pins the cluster ID, authentication settings, effective data key, server and CORS settings, private endpoint policy, ordered target identities and pins, client and provider trust, and audit retention. Replacement of the hub's serving leaf alone with the same trust does not need a new pin. Agent certificate overlap, a new target, changed provider settings and changes to CA or endpoint approval do. Plan a maintenance window **for each change**. Finish new-target reservation and enrollment before its deadline. An expired reservation requires a fresh ID and review.

1. Prepare and review the new configuration outside the running deployment. Back up the database. Independently verify the installation ID and prior digest using `SELECT installation_id, encode(pilot_config_digest,'hex') FROM access_state WHERE pilot_enabled`. Protect this record. Keep the effective data key stable. Changing its value requires a separate data re-encryption plan.
2. Stop all replicas and agent traffic. Disable automatic restarts and disconnect database clients. Use a private, direct PostgreSQL connection with the expected database selected. From the repository root run the following in one `psql -X -v ON_ERROR_STOP=1` session, replacing the placeholders with the reviewed values.

```sql
SET kc.installation = '<installation UUID>';
SET kc.previous_digest = '<current 64-character digest>';
SET kc.confirm = 'repin-stopped-hub';
\i scripts/repin-managed-access.sql
```

3. This invalidates sessions, callbacks, step-up, open enrollment links and previews, advances the policy revision, requires fresh observations and retains the managed latch. Only the first approved startup may now establish the new pin. Keep previous pods fenced out. Start one verified build with the reviewed Secret, record the new digest, then resume agents. Check each target and require reauthentication before scaling out. If validation fails, remain offline. Never let an old deployment race to set the pin.

## Restore a database copy

Use an isolated database copy with network access restricted to the recovery operator. Preserve the original backup and the independent audit trail. Stop hub and agent traffic. Compare the restored installation ID, target and credential history with the external record. Determine a policy high-water mark covering every committed change, including changes after the backup. If identity, authority or the latest revision cannot be established, keep the installation isolated and re-enroll under newly reviewed trust.

**Quarantine retires all grants and memberships.** It ends sessions, cancels pending registrations, expires request tokens, demotes other local administrators and suspends all observed principals except one reviewed local recovery administrator. Unobserved local accounts are also suspended. Verify the selected account's ID, current credential ownership, passkey hostname and access to the recovery path independently. Isolate restored passwords and passkeys until individually checked or replaced. This procedure cannot recover missing history from a backup.

In a single exclusive `psql -X -v ON_ERROR_STOP=1` session on the **copy**, from the repository root, use the independently confirmed values.

```sql
SET kc.installation = '<installation UUID>';
SET kc.watermark = '<highest verified policy revision>';
SET kc.admin = '<local user ID, not username or principal ID>';
SET kc.confirm = 'quarantine-restored-copy';
\i scripts/quarantine-restored-access.sql
SELECT pilot_enabled,revision FROM access_state;
SELECT count(*) FROM access_grants WHERE revoked_at IS NULL;
SELECT count(*) FROM access_sessions;
```

The two counts must be zero. Confirm the new revision exceeds the external watermark. Verify target identity, catalog UIDs, reserved principals, operator bindings and certificate history independently. Isolate retired targets, rotate affected credentials, and use the stopped-hub repin procedure if approved settings changed. Start one backend behind a recovery-only network boundary. Require fresh target observations of empty grants. Review every account, reactivation, group and assignment before allowing normal traffic. Confirm revocations against actual Kubernetes and preserve independent recovery receipts.

## Reproduce the release checks

- Run `bash scripts/test-access-ha.sh` with chart dependencies and a disposable PostgreSQL URL in `KUBECENTER_TEST_DATABASE_URL` with permission to create databases. It covers non-sticky sessions, provider fixtures, role changes, setup races, leases, restore and chart guards.
- Run `bash scripts/test-central-access.sh` with Docker, kind 0.33.0, kubectl, Helm, Python 3.10+ and the repository Go toolchain. It provisions and removes two private Kubernetes 1.37.0 targets and a PostgreSQL container. The scale check updates a zero-replica fixture to zero. The fixture triggers synchronization explicitly, so timings exclude background polling.
- Run `npx playwright test central-access.spec.ts` from `e2e/` with the usual E2E prerequisites. The responsive browser contract controls API replies. Separately verify actual enrollment, login, step-up, user creation and target access through the intended ingress.

Do not infer broad production qualification from this matrix. Verify actual issuer and directory behavior, enforcing CNI, supported Kubernetes versions, private routing, renewal, audit export, peak load and twice-peak bursts, disaster recovery and the intended client versions before staged rollout. Maintain an independent, durable copy of policy changes and revocations including the installation ID and revision. The database history alone cannot establish a post-backup watermark.
