---
title: "feat: Centralize user and group access across Kubernetes clusters - Plan"
type: feat
date: 2027-01-01
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-plan-bootstrap
execution: code
---

# Centralized cluster and namespace access

## Goal Capsule

- **Objective.** An administrator grants a person or team access in one place. A member signs in once, works in exactly the assigned clusters and namespaces, and needs no personal kubeconfig. Removing the last grant ends that access.
- **Means.** Resolve assignments in k8sCenter and let each enrolled cluster enforce native RBAC for the caller (KTD1–KTD5).
- **Authority.** The identity provider establishes identity and external memberships. k8sCenter owns assignments. The cluster operator sets the maximum delegable scope. Kubernetes makes the final decision on workload requests. A refusal at any layer wins.
- **Stop conditions.** Keep a target unavailable for managed use on identity mismatch, ambiguous ownership, unsupported enforcement, stale evidence or failed migration checks. Preserve sign-in, recovery and administrative diagnostics.
- **Execution.** Three staged PRs. Ship compatibility and read-only inventory before migration. Deploy the managed path to a pilot before enabling general rollout or multiple replicas. Backend, web, mobile and chart maintainers own their gates. The release owner collects evidence and the cluster operator approves each cutover.

## Product Contract

### Summary

Add **Access** to the administrative console. Administrators choose a user or group, choose targets and scopes, preview effective changes, then apply or revoke them. Users see their available clusters and an explanation of the access they have.

### Problem Frame

At `d5d39e55`, signing in and using a cluster are different things. Remote selection requires application admin. An ordinary local account defaults to a group the Helm chart refuses to impersonate. The cluster picker, permission summaries and stored cluster credentials assume different things about the selected target. Teams cannot reliably delegate namespace access without manual coordination.

### Actors and Key Flows

- **A1 — platform administrator.** Manages identities, memberships, grants and enrollment after a Step-up Window. The platform admin role alone grants no managed workload operations.
- **A2 — cluster operator.** Enables a cluster and its approved roles and namespaces once through deployment configuration. Retains independent recovery access to the cluster.
- **A3 — member.** Uses local credentials or passkeys, OIDC or LDAP. A member may also be an administrator.
- **F1 — enroll.** A2 installs the target components. A1 verifies the target and reviews the available catalog. The first local administrator can complete setup without a workload grant.
- **F2 — assign.** A1 selects a subject, explicit clusters, and namespace or whole-cluster scope per role. Preview lists resolved targets, added and removed rights, remaining sources, blockers and any cluster-wide effect. After confirmation, each target shows progress independently.
- **F3 — use.** A3 signs in. Cluster selection shows only assigned targets, including pending targets with an explanation. Active targets offer only permitted namespaces and actions. Account settings remain usable with no assignments.
- **F4 — change.** A1 edits a principal or revokes a grant. Affected members lose the removed rights immediately at the next authorization check. A1 can see which rights remain, who changed them and whether target cleanup finished.

### Requirements

- R1. Support local, OIDC and LDAP users, local groups and provider-scoped external groups. Keep sign-in, passkey enrollment, recovery and app administration independent of workload grants.
- R2. Manage direct and group grants centrally for local and remote targets. Separate namespace scope from explicitly approved cluster scope. Show the union and source of each grant. A namespace-only member must work without permission to list every namespace.
- R3. Offer setup and ongoing readiness checks for connectivity, effective identity, impersonation and requested role access. New accounts work without individual Helm edits after enrollment.
- R4. Apply only approved native bindings, track actual state and reconcile changes. Preserve operator and GitOps objects. A failed or disconnected target cannot block successful targets or report false success.
- R5. Use one assignment decision across cluster discovery, REST, WebSockets, proxy routes, cached data and deferred activity. Keep platform features subject to their own restrictions.
- R6. Compute effective permissions for the selected target. Web and mobile must distinguish pending, empty, denied, stale and unavailable states and discard stale responses.
- R7. Support membership changes, demotion, suspension, reactivation and revocation, including open streams. Prevent loss of the last usable local administrator. Retain a redacted, durable audit history.
- R8. Reach explicitly approved private API endpoints over verified TLS. Renew and replace credentials in place without retargeting assignments.
- R9. Support multiple backend replicas with shared sign-in state, reliable invalidation and coordinated background work. Preserve the single-replica deployment.
- R10. Provide preview, staged migration, recovery and rollback for existing installs. Prove behavior on real Kubernetes before broad enablement.

### Acceptance Examples

Use the same namespace name on two different remote clusters. No end user supplies Kubernetes credentials.

| Example | Starting state and change | Required observation |
|---|---|---|
| AE1 | OIDC team Developers has editor in dev/payments and reader in prod/payments | Same login can edit only in dev. Other namespaces and the unassigned local cluster are absent. No user administration. |
| AE2 | Add a direct prod editor grant, then remove it | Prod returns to reader. The team remains visible as the source. Removing the team grant removes prod entirely. |
| AE3 | New LDAP member signs in after a group grant was created | Pending identity becomes usable after synchronization. Neither broad cluster discovery nor a Helm edit is required. |
| AE4 | A disconnected target has a grant revoked while another target is healthy | Central access ends. Cleanup stays pending until observed. The other target continues working. |
| AE5 | First local admin creates an ordinary local user | Both can sign in before grants. A namespace grant works without sending a reserved group or assigning platform admin. |
| AE6 | A remote is replaced under the same display name, or a namespace is recreated | Old grants stay blocked until a new preview and explicit approval. |

### Scope Boundaries

- Includes the administration UI and API, workload access in web and mobile, and existing noninteractive paths acting for users. Mobile consumption must work at launch. Full mobile administration can follow.
- Direct kubectl or external API clients using their own Kubernetes credentials remain separately administered. This design does not revoke rights obtained outside k8sCenter.
- No unrestricted role editor, nested local groups, automatic future-cluster grants, directory provisioning service, or new AI administration tools. Existing raw RBAC screens remain for independently authorized operations.
- A network route to each API server is required. This plan does not create VPNs or expose private control planes publicly.

## Planning Contract

### Assumptions

These are proposed implementation defaults. Confirm the target matrix during the pilot.

- The operator can install an additional Helm component in each managed cluster, including local, supply trusted service identities and approve the role catalog. The hub can reach the API server and the component can reach the hub over TLS.
- Start with an application-owned reader and a limited workload editor. Preview exact Kubernetes rules. Whole-cluster scope is a separate opt-in. Unrestricted cluster-admin is outside the initial catalog.
- PostgreSQL is the shared authority. Target Kubernetes versions, admission support, routing, fleet size and provider capabilities are unknown. The client dependency in `backend/go.mod` is v0.37.4 and does not establish any server version.
- Proposed pilot limits are 30 seconds to terminate affected streams and asynchronously invalidate other replicas, 60 seconds for normal grant convergence on a healthy target, and 15 minutes maximum age for external membership evidence. Measure before treating these as production commitments.

### Audit Coverage

| Audited behavior | Evidence at d5d39e55 | Delivery | Proof |
|---|---|---|---|
| Remote requires app admin | `backend/internal/server/middleware/cluster.go:40`, `backend/internal/server/ws_helpers.go:178` | U6, U8, U9 | AE1 and direct HTTP/stream tests |
| Default installation lacks impersonation | `helm/kubecenter/values.yaml:523`, `backend/internal/k8s/client.go:156` | U1, U4, U5 | Fresh enroll and named reviews |
| Ordinary user defaults conflict with chart | `backend/internal/server/handle_users.go:91`, `helm/kubecenter/templates/clusterrole-opt-in.yaml:76` | U1, U2, U8 | AE5 and upgrade diff |
| Local permission summary used remotely | `backend/cmd/kubecenter/main.go:423`, `backend/internal/server/handle_auth.go:718` | U7, U9 | AE1 with opposing permissions |
| Generic registration probe | `backend/internal/k8s/cluster_prober.go:29`, `backend/internal/server/handle_clusters.go:228` | U3–U5 | Named-only identity, missing group, renewal |
| Private targets rejected | `backend/internal/k8s/cluster_router.go:1018`, `backend/internal/k8s/stream_transport.go:70` | U3 | Private REST and stream matrix |
| No in-place identity management | `backend/internal/server/routes.go:329` | U2, U8, U10 | AE2 plus last-admin race |
| Single replica enforced | `helm/kubecenter/templates/_validate.tpl:252`, `backend/internal/auth/session.go:56` | U10–U12 | Cross-replica sign-in, rotation and failover |

### Key Technical Decisions

- KTD1. **Use separate identities for three purposes.** Authenticate the person by immutable provider identity. Preserve existing application roles and product group mappings for independent features. Construct a fresh target identity only after authorizing a workload request. Managed usernames are opaque, non-reused names derived from installation, target generation and principal IDs. Each active grant has its own synthetic group. Never forward raw provider groups, client-supplied groups, legacy aliases or explicit reserved groups in managed mode. Keep a durable user-to-audit-name mapping. This avoids accidental overlap with existing native usernames. Check the cluster's ambient authenticated-user rights during enrollment.
- KTD2. **Derive cluster use from effective grants.** Direct and group assignments are additive. Resolve current membership against current grants on the server. A pending assignment allows limited status visibility only. The set of active grants for a target supplies its groups. No active grant means no workload access, including for admins. Restrict requests to the union of approved scopes and role rules, then require Kubernetes authorization. Retain read-only settings, step-up, enrollment limits and feature-specific checks. Never interpret an unavailable decision as permission.
- KTD3. **Use a cluster-local reconciler with a narrow contract.** The hub owns desired state. A separate target component polls over mutually authenticated TLS, reads only its registered generation and acknowledges applied revisions. The ordinary request identity cannot write managed RBAC. The component can update subjects of pre-created binding objects and a named impersonation role only. This keeps delegated binding authority under operator control. It adds a deployment per target in exchange for avoiding a centrally held fleet-wide RBAC writer credential.
- KTD4. **Bound the catalog at bootstrap.** Install one named binding per approved role and scope, initially without subjects. A namespace RoleBinding can reference an approved ClusterRole. Whole-cluster bindings require independent approval. A role change retires the prior grant and creates a grant with a fresh group ID in the other binding. Keep the role reference immutable. Allow named update and the necessary named `bind` permission. Updating the pre-created impersonator ClusterRole may require narrowly named `escalate`. Require independent admission enforcement before enabling that authority. See [Kubernetes RBAC binding and role restrictions](https://kubernetes.io/docs/reference/access-authn-authz/rbac/) and [admission policies](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/).
- KTD5. **Treat permissions as two checks.** [Kubernetes impersonation](https://kubernetes.io/docs/reference/access-authn-authz/user-impersonation/) requires authority to represent the exact user and supplied groups. Workload access is then evaluated as that identity. Use named checks and real target reviews. [SelfSubjectRulesReview](https://kubernetes.io/docs/reference/kubernetes-api/definitions/self-subject-rules-review-v1-authorization/) supplies UI hints only. Use specific authorized operations or exact access reviews for enforcement, including data served from a cache.
- KTD6. **Separate target continuity from credential rotation.** Keep registration ID and creation generation stable during renewal. Use a separate monotonic credential revision. Retain verified origin, CA trust and a pinned identity marker from enrollment. A different target requires new registration. A copied token does not benefit from pod token rotation. Use a separate renewal mechanism for remote requests per [Kubernetes service accounts](https://kubernetes.io/docs/concepts/security/service-accounts/).
- KTD7. **Migrate explicitly.** Existing installations begin in legacy mode with their current access behavior. A shadow evaluation reports differences without making grants. New managed installations start with account-only access until enrollment. Central policy becomes authoritative per target at cutover. No automatic fallback to legacy authorization, including during outages.

### High-Level Technical Design

```text
Account login -> principal and current membership -> assigned-target list
                                  |
Admin review -> versioned grants + audit + outbox in PostgreSQL
                                  |
                     target reconciler polls desired state
                     -> verifies bindings and impersonation lists
                     -> reports observed revision and readiness
                                  |
Member request -> current assignment and target generation -> approved scope
               -> request-scoped Kubernetes identity -> target API decision
```

#### Storage and ownership

Add the next available paired migrations under `backend/internal/store/migrations/`. The reviewed tree ends at 000068. Reserve numbers at implementation time. Follow `docs/solutions/postgres-test-harness-conventions.md` and `docs/solutions/tracked-apply-durable-intent.md`.

| Proposed records | Durable keys and invariants |
|---|---|
| Principals, identity links | Stable opaque ID. Unique provider instance plus immutable subject. Local user ID, OIDC issuer and subject, or configured LDAP immutable ID. Keep display names separate. No automatic linking by email, login or DN. |
| Groups and memberships | Local group ID or exact provider-instance group key. Store evidence origin, observed time and expiry. External membership is read-only. Unique group/principal pair per source. |
| Managed targets and catalog | Stable installation, registry ID, generation, enrolled marker, enforcement mode, credential revision and desired revision. Pin namespace UID, role UID and approved rules digest, scope, binding name and observed UID. Explicit cluster scope has no namespace field. |
| Grants | Immutable ID, principal or group subject, target generation, catalog entry, start, optional expiry, version, actor, reason and revoked timestamp. Enforce one live tuple. Role or scope replacement retires the old ID and creates another. |
| Observations and work | Target revision, binding UID, identity readiness, last successful observation, lease owner and expiry, retry deadline and sanitized failure class. Separate observed binding readiness from principal readiness. |
| Change history | Idempotency key scoped to actor and canonical request, before/after diff, source, approval evidence, target revision and per-target outcome. Preserve tombstones after removal. Never retain raw credentials in history. |

Validate subject, catalog, generation and actor again under lock at commit. Include expected versions for the source memberships and grant set. A single transaction persists desired changes, increments applicable revisions and writes audit and work rows. No network calls under database locks. Add indexes for membership resolution, active grants by target/subject, pending work and expiry. Prevent cascading deletion of cleanup evidence.

#### API contract

Routes below are proposed relative to `/api/v1`. Keep rollout compatibility for existing clients. Authenticate and enforce enrollment-only restrictions before route-specific decisions. Administrative mutations use existing CSRF protections, Step-up Window handling (428) and audit logging.

| Interface | Behavior |
|---|---|
| `GET /auth/me`, `GET /access/targets` | Account bootstrap and minimal assigned-target summaries without a selected target. Separate the existing optional RBAC response into a compatibility adapter. Status results expose no credentials, endpoint addresses or unrelated subjects. |
| `GET /access/targets/{id}/permissions?namespace=…` | Pinned generation, revision, allowed namespace choices, effective UI hints, completeness, unavailable reasons and observation time. Reject contradictory target selectors. |
| `GET /admin/access/{principals,groups,catalog,grants}` | Separate paginated resources. Filter by subject, group, target, namespace, state and source. Show desired and observed access side by side. |
| `POST /admin/access/groups`, `PATCH /admin/access/groups/{id}`, `PATCH /users/{id}` | Create local groups, edit or retire them, manage members, change local role or active status. Display resulting grant changes before submission. Directory membership changes happen at the source. |
| `PATCH /admin/access/principals/{id}` | Suspend or reactivate a stable principal from any provider after preview and step-up. A local suspension overrides subsequent directory sign-ins and membership refreshes. Apply the last-admin rule to local accounts. |
| `POST /admin/access/preview`, `POST /admin/access/changes`, `GET /admin/access/changes/{id}` | Add, replace or revoke explicit tuples. Preview returns bounded, expiring, actor-bound normalized diff. Commit references the same diff and revisions with an idempotency key. Return 202 plus per-target status. Expired or stale preview returns 409 and requires review. |
| `POST /admin/access/targets` | Create a non-routable pending target from an approved endpoint, display name and trust reference. Return its reserved ID, generation and enrollment deadline. Require step-up and idempotency. No legacy token is required. |
| `POST /clusters/{id}/enrollment`, `PUT /clusters/{id}/credential`, `GET /clusters/{id}/readiness` | Existing admin registration remains separate. Verify candidate identity and connection before activating. Expose sanitized reasons and renewal deadlines. |
| Target component channel | Separate mutually authenticated listener. Bind client identity to one installation, target and generation. Permit only its desired-state fetch, observation acknowledgement and request-credential renewal. Never accept an arbitrary manifest or interactive login on this channel. |

For the API, 401 means authentication is required, 403 means the current principal lacks access, 409 means a stale preview or target, 428 means step-up is required, and 503 means the decision or target is temporarily unavailable. Attach a stable reason code. Return the membership renewal reason with 403. A signed-in account with no assignments receives a successful empty target list.

An identity edit, including membership or admin changes, uses the same preview and revision rules as grant changes. A duplicate request with the same actor, key and payload returns its original outcome. Reusing the key with a different payload returns conflict. For mixed results, show successes and retry only pending targets. Reject invalid batches before changing any desired state.

#### State transitions and timing

| Condition | Central decision | Target work |
|---|---|---|
| New or replaced grant | Pending until binding, exact subject and live checks agree | Reconcile additions and read back using current revision |
| Active grant | Include only verified groups and scopes | Periodically recheck role, binding, namespace and enrollment identity |
| Grant revoked, expired or membership lost | Exclude it synchronously. Recompute the union. | Remove obsolete subjects and allowlist entries. Keep cleanup pending until acknowledged. |
| Unreachable target or expired readiness evidence | Return unavailable for affected work. Keep identity and settings usable. | Back off with jitter, retain last observation and retry |
| Unexpected owner, namespace UID, role digest or registration | Suspend affected access and explain the change | Require operator resolution and a fresh approved preview |
| Account disabled or policy store unavailable | Refuse workload use. Invalidate sessions on disable. | Cancel streams and revalidate on recovery |

Carry unaffected observations forward only for unchanged tuples whose scope, catalog digest and ownership still match. Compute from a current primary read at admission and immediately before a queued write. Revalidate or cancel long-lived streams at most every 30 seconds and on change events. Use a bounded readiness lease with a proposed 60-second maximum. An operation already accepted by Kubernetes may complete. Record that outcome distinctly.

#### System-wide impact

Keep product group checks in `backend/internal/ai/dispatch.go` and `backend/internal/ai/knowledge/access.go` independent of target groups. Do not introduce an assistant permission-management tool. Preserve separate background identities and require current recipient checks for any resulting delivery. The existing raw role-binding Wizard remains independent of managed grants. Retain its preview contract and route tests. Treat the central review as a structured diff with no editable YAML.

## Implementation Units

### Unit Index

| Unit | Primary area | Depends on |
|---|---|---|
| U1. Baseline and compatibility | Helm, setup, identity defaults | None |
| U2. Principals and grants | Store, auth, migrations | U1 |
| U3. Connectivity and rotation | Router, prober, streams | U1 |
| U4. Target enrollment | Agent, chart, admission | U2, U3 |
| U5. Reconciliation | Durable work and readiness | U4 |
| U6. Request enforcement | Server, streams, deferred work | U2, U5 |
| U7. Target permissions | Resource checks and summaries | U6 |
| U8. Administration | Access API, web console | U2, U5, U6, U7 |
| U9. Member experience | Web and Flutter clients | U6, U7 |
| U10. Shared authentication | Sessions, callbacks, revocation | U2, U6 |
| U11. Multi-replica operation | Jobs, events, Helm | U5, U10 |
| U12. Cutover and proof | Migration, integration and operations | U8–U11 |

File lists name existing integration points and proposed additions. New names are proposals. Each unit includes its own automated tests and must leave the existing deployment usable.

### PR 1 — Compatibility and inventory

Waits on: none. Deploy this release before the managed pilot to inventory inherited access, existing identities and endpoint requirements without changing who can select a target.

### U1. Establish the baseline and repair the default account path

**Covers R1, R3, R10.** No dependencies. Modify `backend/internal/server/handle_users.go`, `backend/internal/auth/local.go`, `frontend/src/islands/UserWizard.tsx`, `helm/kubecenter/values.yaml`, `helm/kubecenter/templates/clusterrole-opt-in.yaml` and `helm/kubecenter/templates/NOTES.txt`. Add `docs/central-access-rollout.md`.

1. Capture current HTTP and WebSocket admin-only tests under explicit legacy mode. Inventory every target-bearing handler and feature, including non-HTTP consumers. For each, name its owner, selector, user check, underlying client, cache and supported scopes. Deny unclassified managed paths.
2. Align newly created local accounts with the first account's application-owned group `k8scenter:users`. Before applying the default on legacy installs, report any existing grants to that group and require operator confirmation of the impact. Preserve existing records. Remove the misleading automatic service-account fallback text. Retain the chart's reserved-name guard.
3. Make the setup page explain the difference between sign-in, impersonation and authorization. In legacy mode show named user and group prerequisites. Stop recommending a cluster-wide binding by default. Provide a namespace-first workflow. Keep the shared raw Wizard independent.

**Tests and exit** — extend `backend/internal/server/handle_users_test.go`, add `frontend/src/islands/UserWizard_test.tsx` and `scripts/test-central-access-chart.sh`.

- Compare first account, ordinary user and explicit legacy mapping. Existing mappings remain unchanged.
- Render defaults, complete named lists, reserved groups, a missing user list and a missing group list. Verify the generated permissions and diagnostic for each.
- Demonstrate that login still works with no workload rights and that legacy remote checks still refuse ordinary members.

### U2. Create the identity, membership and assignment store

**Covers R1, R2, R7, R10.** Depends on U1. Add `backend/internal/store/access.go`, paired access migrations, `backend/internal/access/resolver.go` and `backend/internal/access/preview.go`. Integrate `backend/internal/auth/provider.go`, `oidc.go`, `ldap.go` and `local.go` in that package.

1. Implement the storage contract and write a read-only inventory export with unresolved identity, collision and legacy group reports. Preserve existing product identity references used by AI, preferences, ownership and audit. Require a verified immutable directory identifier for managed access. If a provider exposes only group names, bind exact provider-specific values and require review of renames and reuse.
2. Resolve direct and group sources with grant expiry, suspension and catalog checks. Group assignment may precede first login. Schedule named identity provisioning from sign-in even if no target is yet selectable. Keep provider evidence separate from local membership. Implement an administrator-only export command for the PR 1 inventory and shadow diffs. Keep it usable before the PR 2 console lands.
3. Implement revisioned previews and durable writes, initially restricted to shadow records. Use the transaction-scoped last-signable-local-admin protections from `docs/solutions/passkeys-and-step-up.md` for demotion, disable and deletion. Treat reactivation as a fresh access review.

**Tests and exit** — add `backend/internal/store/access_test.go`, `backend/internal/access/resolver_test.go` and `backend/internal/access/preview_test.go`.

- Migrate populated and empty PostgreSQL databases. Equal names across providers and a rename of one subject preserve distinct principal IDs.
- Resolve AE2, including two independent sources of the same role. Removing either leaves the other intact.
- Race two demotions, conflicting previews and retried commits on separate database connections. Preserve one usable admin, one outcome and matching audit rows.
- Verify suspended accounts and expired grants are excluded without waiting for cleanup. No shadow record changes live permissions.

### U3. Add approved private routing and in-place credential rotation

**Covers R3, R8, R10.** Depends on U1. Extend `backend/internal/store/clusters.go`, `backend/internal/server/handle_clusters.go`, `backend/internal/server/routes.go`, `backend/internal/k8s/cluster_router.go`, `cluster_prober.go`, `safe_dialer.go` and `stream_transport.go` in the Kubernetes package. Add a credential-revision migration and operator configuration in `helm/kubecenter/values.yaml`.

1. Default to today's destination restrictions. Permit a private API server only for an operator-configured exact HTTPS authority, port, trust anchor and allowed address ranges. Enforce policy at registration, probing, DNS resolution and connection time, including every resolved candidate, upgraded streams and port forwarding. Preserve blocked special-use destinations, pinned dialing and hostname verification. Do not permit insecure TLS for managed mode.
2. Verify identity continuity using pinned TLS trust, the enrolled target identifier and a recorded cluster marker, such as a named `kube-system` namespace UID with explicit read permission. Store pending enrollment separately from `clusters`, whose `auth_data` is non-null in `backend/internal/store/migrations/000003_create_clusters.up.sql`. Reserve ID and creation time in that separate table. Only the admin enrollment paths can resolve it. Atomically promote it with the same ID and generation after the component authenticates and its initial credential verifies. Expiry or cancellation consumes the intent and retires the reserved identity. Keep the old token registration route available only for legacy targets.
3. Stage replacement credentials in memory. Validate a candidate on the exact enrolled endpoint and check its request identity before a compare-and-swap update. Retain encryption at rest. On success advance the credential revision, preserve creation generation, evict cached clients and close stale streams. Reject stale probe completions and late cache fills. Preserve the working configuration on failed validation. Never log token bodies.
4. Separate connectivity from impersonation health. Use the specific principal checks in `backend/internal/k8s/cluster_impersonation.go` when a subject is known. Generic unnamed impersonation cannot be a prerequisite for a named allowlist. Display unknown readiness until the relevant checks pass.

**Tests and exit** — extend `backend/internal/k8s/remote_rest_config_test.go`, `safe_dialer_test.go`, `stream_transport_test.go` and `stream_transport_portforward_test.go` in that package. Add `backend/internal/server/cluster_rotation_test.go`.

- Approved private DNS and port work across REST and streaming. Unapproved addresses, mixed DNS results, changed destinations and invalid CA trust remain refused.
- Race candidate replacement with probes and active streams. Only the current revision survives. Target generation and assignments stay stable.
- A named-only principal passes its exact checks. A missing group gives a specific readiness failure without reporting the API offline.

### PR 2 — Managed access pilot

Waits on: PR 1 deployed and its inventory reviewed. Use the observed provider IDs, role mappings and private endpoint requirements to enroll pilot targets. Keep general enablement and the replica guard unchanged.

### U4. Bootstrap target trust and the approved role catalog

**Covers R2–R4, R8.** Depends on U2 and U3. Add `helm/kubecenter-access/`, `backend/cmd/access-agent/main.go`, `backend/internal/accessagent/enrollment.go` and `backend/internal/server/handle_access_enrollment.go`. Add agent image build and chart checks to CI.

1. A stepped-up administrator creates a short-lived enrollment intent. The operator installs an independently trusted, target-specific client certificate and hub CA through a Secret reference. Bind the verified client certificate identity to the pending target and generation. Verify target marker and origin at both ends. Refuse cross-target acknowledgements. Support certificate renewal with bounded overlap and explicit retirement. No shared enrollment secret across targets.
2. Use separate request and reconciliation service accounts on every target. Preserve the existing local informer account and its configured read boundaries. Run the agent with its own projected token. Limit TokenRequest authority to the named request account. For local and remote alike, submit the resulting short-lived credential over the authenticated component channel to U3. Never export the agent's own pod token. Use the actual returned expiry to schedule early renewal with jitter. Retry only within the valid window and mark unavailable at expiry.
   - On the hub cluster, keep the existing local API address and CA from in-cluster configuration. Use a dedicated managed client with the rotating request credential for user traffic. Do not run this internal address through the remote endpoint rules. Keep the configured local ID pinned to this record.
   - Issue the request account only its named impersonation rights and narrowly scoped connection/identity checks. Require the agent to report the expected request account and independently verify it via a SelfSubjectReview. Do not assume that a private endpoint or a matching display name establishes identity.
3. The operator provisions approved namespace and role combinations through the chart. Render a versioned, explicit rule list for each role, without wildcard grants. Start the reader with workload metadata and status, omitting Secret contents and streaming subresources. Add only reviewed workload update operations to the editor. Treat workload mutation as privileged within the namespace. Show exact verbs, API groups, subresources and operational implications before approval. Make logs, exec, port forwarding, Secret access and cluster-level roles separate opt-ins. No managed role can edit access infrastructure.
4. Pre-create the KTD4 binding objects, protected impersonation ClusterRole and its request-SA binding. Use an operator-run bootstrap step for initial creation. The release owns static policy, templates and agent deployment. Keep runtime subject lists and impersonation rules out of subsequent release merges. Detect and refuse conflicting GitOps ownership. Protect the fixed names, subjects, role references, immutable ownership and allowed rule shape with an independently installed enforcing admission policy and binding. Require fail-closed evaluation and prove enforcement before activating the reconciler. Limit impersonation to named synthetic users and groups. Omit an empty rule entirely. No unconstrained impersonation, unrestricted RBAC writes or admission administration for the agent.
5. Publish catalog entries only after reading actual object UIDs, role rules and namespace UIDs. Mark unsupported admission or incompatible targets ineligible for managed mode. Detect chart upgrades changing role definitions and require a reviewed catalog revision before activation.

**Tests and exit** — add `backend/internal/accessagent/enrollment_test.go`, `backend/internal/server/access_enrollment_test.go` and `scripts/test-access-enrollment.sh`.

- Start with an empty remote registry. Reserve a pending ID without a token and verify that it cannot serve requests. Complete enrollment, replay the request and expire another pending intent. Verify exactly one promoted record and stable generation. Install on clean local and remote clusters. Verify initial zero grants, correct identities, restricted role writes, admission enforcement and no wildcard from empty lists.
- Exercise wrong target certificate, expired enrollment, certificate rollover, token renewal across expiry and restart. Verify unavailability when renewal cannot complete.
- Upgrade the chart with active bindings. Preserve dynamic state or show blocked readiness until verified repair. Unapproved namespaces remain unavailable.

### U5. Reconcile grants and expose honest readiness

**Covers R2–R4, R7.** Depends on U4. Add `backend/internal/store/access_work.go`, `backend/internal/access/reconcile.go`, `backend/internal/accessagent/apply.go` and `backend/internal/server/handle_access_sync.go`. Follow the database-clock lease pattern in `backend/internal/store/rubrik_poller.go`.

1. Serialize desired snapshots per target generation. Use monotonic revisions, bounded work leases, resumable retries and a periodic full comparison. Include an explicit completeness marker and content digest. Never interpret a partial response as a deletion request.
2. Derive sorted unique managed groups per pre-created binding and named users and groups per impersonator role. Provision eligible user names on first login or membership change. Bound list size and request headers. Reject oversized activation with a visible capacity error. Never truncate or broaden permissions.
3. Verify expected generation, ownership, object UID, immutable role reference and namespace before updating with resourceVersion. Keep only managed fields on managed objects. Refuse adoption of lookalikes. Reject stale snapshots and stale acknowledgements. A timed-out write requires read-back. Reconcile to current intent after lease loss. Removal stops emitting the retired group before remote cleanup.
4. Report observed binding and role digests, agent heartbeat and errors. Verify the request credential can impersonate the user and all groups together, then run targeted access reviews as that identity. Publish readiness per principal and grant. On operator changes outside the approved shape, suspend and require review. Repair only safe drift in owned fields. On target retirement retain cleanup evidence and offer an operator cleanup manifest for permanently offline targets.

**Tests and exit** — add `backend/internal/store/access_work_test.go`, `backend/internal/accessagent/apply_test.go` and `backend/internal/access/reconcile_test.go`.

- Replay a snapshot, interrupt a write after acceptance and expire a work lease. Confirm one effective result, with stale observations ignored.
- Run AE3 and AE4. Missing group authority leaves only affected identities pending or blocked. A healthy target continues converging.
- Change role digest, replace a namespace, remove ownership metadata and return incomplete inventory. Verify no destructive convergence or silent adoption.
- Exhaust configured capacity. Show an actionable failure while preserving earlier verified grants.

### U6. Enforce one policy for every request and continuing operation

**Covers R1, R2, R5, R7.** Depends on U2 and U5. Add `backend/internal/access/authorize.go`. Integrate `backend/internal/server/routes.go`, `middleware/cluster.go`, `ws_helpers.go`, `handle_capabilities.go`, `ai_session.go` under the server package, `backend/internal/k8s/resources/access.go`, `backend/internal/auth/readable_namespaces.go` and the U1 route inventory.

1. Separate account and administrative routes from workload selection. Preserve the admin-only registry for registration, URL details and settings. Offer a minimal assigned-target list. Resolve the configured local record to one canonical target, applying the same assignment rule as remote. A missing target can mean local only when local access is explicitly allowed. A restored or invalid remote must never silently redirect workload operations.
2. Compare ID and generation across path, header, in-band WebSocket selection and stored job target. Resolve current principal, active sources, catalog revision and target readiness centrally. Pass an immutable request-scoped decision to typed, dynamic and stream clients. Keep original product groups intact for AI and other app policies. Refuse missing identity or unsupported target before client creation.
3. Enforce API group, resource, namespace, verb, subresource and name when applicable. Filter cached informer reads and derived data with the same effective scope. For namespace-only users, implement per-namespace list and watch with bounded fan-out and explicit partial errors, or require an explicit namespace. No implicit cluster-wide list. Keep cluster-only operations unavailable unless explicitly granted.
4. Cover resource changes, YAML, Helm, logs, terminal, port forwarding, proxies, notifications including counts and mark-read, exports, monitoring, backups, approvals and AI. For features using a service credential require an equivalent scoped check or leave the feature unavailable. Preserve existing product-specific grants, supported-target limitations, recording and step-up. Keep independently configured background identities separate. Check actor access before dispatch, delivery and result retrieval.
5. Replace blanket remote admin tests with paired legacy and managed tests. Require an explicit classification for every new route. Leave managed workload paths disabled until coverage and readiness gates pass.

**Tests and exit** — extend `backend/internal/server/ws_helpers_test.go`, `handle_capabilities_test.go`, `routes_changes_test.go` in the server package and `backend/internal/notifications/feed_scope_test.go`. Add `backend/internal/server/managed_access_routes_test.go`.

- Run AE1 for local, OIDC and LDAP identities through REST, WebSocket and cached reads. Platform administrator without a grant has account and administrative access only.
- Verify stale target selection, mixed IDs, missing generation for pinned writes, unaffiliated namespace and no assignments yield no target operation.
- Remove a grant during an open log stream, queued change and pending notification. Verify cancellation or refused delivery and an auditable outcome.
- Compare route inventory against registration, including aliases and WebSocket upgrades. Uncovered managed paths fail closed.

### U7. Make permission summaries reflect the target

**Covers R2, R5, R6.** Depends on U6. Modify `backend/internal/auth/rbac.go`, `backend/internal/k8s/resources/access.go`, `backend/internal/server/handle_auth.go`, `backend/cmd/kubecenter/main.go` and add `backend/internal/server/handle_access_permissions.go`.

1. Replace the local-only factory and namespace informer assumption for managed summaries. Use the routed client and assigned namespace catalog. Preserve actual API groups and subresources. Carry incomplete reviews and per-namespace errors explicitly. Never treat omitted data as an affirmative decision.
2. Use specific checks for named-object actions and cluster-scoped operations. Keep kind-wide grants distinct. Preserve the current product exclusion of system namespaces in the initial catalog and make it visible at grant preview. Check namespace UID continuity through the enrollment component without requiring broad member discovery.
3. Include target ID, generation, credential revision, principal, effective group set, policy revision and requested scope in caches and in-flight keys. Expire at the earliest membership, grant or readiness deadline. Invalidate on every relevant change and ignore late results. Bound concurrency and cardinality.
4. Supply compatibility responses for `/auth/me` using the same decision. Missing workload permissions must not turn a valid login into a failed account load.

**Tests and exit** — extend `backend/internal/auth/rbac_cluster_rules_test.go`, `backend/internal/k8s/resources/access_test.go` and add `backend/internal/server/access_permissions_test.go`.

- Query identical username and namespace on targets with opposing grants in both orders, cold and warm, including concurrent requests.
- Verify API group distinctions, named ConfigMap rights, logs versus exec and partial reviews. No broad menu action follows from a named rule.
- Remove a grant or rotate credentials during a cache fill. Verify the stale result is discarded.

### U8. Build the administration workflow

**Covers R1–R4, R7, R8.** Depends on U2, U5–U7. Add `backend/internal/server/handle_access_admin.go`, `frontend/src/pages/settings/access.astro` and `frontend/src/islands/AccessManagement.tsx`. Extend `backend/internal/server/handle_users.go`, `frontend/src/islands/UserWizard.tsx` and existing settings navigation.

1. Offer Users, Groups, Assignments, Targets and Change history. Show where memberships come from, external sync time, effective roles by target and namespace, outstanding cleanup and why a subject still has access. Never present external membership as locally editable.
2. Implement the API contract. Apply step-up on creation, demotion, suspension, membership changes, grants, enrollment, rotation and removal. Require a reason and show before/after effects, affected users, cluster-wide warnings, unsupported combinations and stale previews. Bulk operations expand to an explicit snapshot of targets.
3. Offer namespace scope first and a separate cluster-wide confirmation. Distinguish role selection from platform admin. Link managed native objects to their owner and restrict edits to the central flow. Keep the raw Wizard and standalone bindings independent.
4. Let administrators suspend one external principal without editing a directory group. Persist the override separately from identity evidence. Fence existing sessions, close affected streams and refuse new workload access until a fresh preview and explicit reactivation. Show residual group grants that would resume.
5. Surface partial failures per target with safe retry, cancellation of pending grants through new desired revisions, and recovery guidance. Redact tokens, provider claims and sensitive connection material from telemetry, UI history and exports.

**Tests and exit** — add `backend/internal/server/access_admin_test.go` and `frontend/src/islands/AccessManagement_test.tsx`. Extend `backend/internal/server/handle_users_test.go`.

- Exercise create, edit, revoke, expiry, overlapping assignments, archived groups and suspended users. Verify the resulting effective diff and audit chain.
- Suspend one OIDC member and one LDAP member. Test subsequent sign-in, refresh and stream cutoff while a teammate retains access. Reactivation requires fresh identity evidence and a reviewed diff.
- Expire a Step-up Window or change membership during review. Require fresh authorization and updated review without duplicate effects.
- Verify denial for a workload editor attempting platform management. Check keyboard navigation, focus on validation errors, responsive layout and recovery from partial failure.

### U9. Update web and mobile target selection

**Covers R1, R2, R5, R6.** Depends on U6 and U7. Modify `frontend/lib/api.ts`, `auth.ts`, `permissions.ts`, `action-handlers.ts` in that directory, `frontend/src/lib/cluster.ts`, `frontend/src/islands/ClusterSwitcher.tsx`, `ResourceTable.tsx`, `ResourceDetail.tsx`, `mobile/lib/cluster/cluster_repository.dart`, `cluster_provider.dart`, `mobile/lib/auth/permissions.dart` and `mobile/lib/api/websocket_client.dart`.

1. Load the account first. Get assigned targets without a selected-cluster header. Never synthesize local in managed mode. Distinguish no assignment from registry outage and pending first-login activation. Retry with bounded polling or a change event. Keep sign-out, account and recovery controls usable.
2. Store preferences per principal and registration generation. Clear them on logout. Cancel old reads, invalidate permission state, close streams and clear scoped content on change. Disallow optimistic mutation controls when permissions are missing. Bind dialogs to their original target and revision.
3. Display namespace choices from assignments, including users with no namespace-list verb. On revocation clear unavailable views, explain lost access and require a new explicit target before another write. Reject outdated managed clients with an upgrade message if they cannot carry required target information.

4. Return a distinct `membership_renewal_required` reason for expired external evidence. Handle it before generic 401/403 retries. Offer fresh provider sign-in on both clients while retaining account settings. On success reload assignments and verify the old target before restoring its view. Do not replay a write. Cancellation leaves the member in account-only mode.

**Tests and exit** — add `frontend/src/islands/ClusterSwitcher_test.tsx`, `frontend/lib/managed-access_test.ts` and `mobile/test/cluster/managed_access_test.dart`.

- Cover AE1, no local assignment, pending first login, network outage, stale saved target and user change on a shared device.
- Exercise successful renewal, cancellation and a changed group claim. Verify no automatic write retry or endless permission refresh.
- Deliver old-target results after a switch. Confirm no stale controls, rows, dialogs or live updates appear.
- Run desktop, tablet and mobile flows through loss of the last grant. Re-login must not restore old scope.

### U10. Make sessions and revocation durable

**Covers R1, R5, R7, R9.** Depends on U2 and U6. Extend `backend/internal/auth/session.go`, `oidcstate.go`, `token_validator.go`, `backend/internal/server/handle_auth.go` and `backend/internal/server/ai_session.go`. Add `backend/internal/store/auth_sessions.go` and a paired session migration.

1. Replace process-local refresh families and OIDC state with shared records. Store token digests, family ID, principal, source freshness, epoch, expiry and rotation state. Protect sensitive callback data at rest, consume it once, prune expired rows and index lookup by session and owner. Preserve the current OIDC absolute refresh cap, LDAP revalidation, mobile flows and enrollment-only scope.
2. Atomically consume and replace refresh records. Preserve a retryable transient failure path without restoring a revoked family. Coordinate with account disable, epoch changes and step-up. Make the upgrade to shared sessions an announced one-time reauthentication boundary. Reject earlier unversioned session claims after cutover.
3. Resolve current access from PostgreSQL even for valid access tokens. User changes invalidate affected app roles, sessions as appropriate, decisions, cached clients and streams across replicas. Use durable revision checks plus fast change notifications. Poll to recover missed events. Close affected streams on missed revalidation or expiry.
4. Treat external directory changes separately. An OIDC refresh of cached claims supplies no new evidence. Require fresh verified provider claims when evidence expires. Revalidate LDAP against the directory and bound any outage grace by the same deadline. Refuse managed operations on expired evidence. Provide immediate local suspension while the upstream directory propagates. Never promise a deadline for changes the provider has not yet exposed.

**Tests and exit** — add `backend/internal/store/auth_sessions_test.go` and `backend/internal/server/access_revocation_test.go`. Extend existing auth and passkey tests.

- Start login on replica A, finish on B, refresh on A, log out on B. Duplicate callbacks and concurrent rotations yield one success.
- Race a transient refresh failure with account disable. A stale session cannot be restored. Verify enrollment, passkey recovery and AI session lookup.
- Revoke one of several sources with a missed notification. Measure next-request refusal and stream cutoff. Test provider outage, stale cached claims and fresh membership reduction with a controlled clock.

### PR 3 — Production rollout and high availability

Waits on: PR 2 deployed to a limited pilot with real target observations and shared session migration complete. Use measured pilot limits and job ownership evidence before relaxing the replica guard.

### U11. Coordinate replicas before enabling rolling deployment

**Covers R7, R9.** Depends on U5 and U10. Update `backend/cmd/kubecenter/main.go`, `backend/internal/notifications/service.go`, `backend/internal/externalsecrets/bulk_worker.go`, `backend/internal/alerting/`, `backend/internal/helm/`, `helm/kubecenter/templates/_validate.tpl`, `deployment-backend.yaml` and `helm/kubecenter/values.yaml`. Add a durable job ownership migration and `backend/internal/store/work_leases.go`.

1. Inventory every startup routine, periodic writer, process-local lock, alert store, rate limit and stream publisher. Assign each shared storage, transactional claim, distributed serialization or proven safe per-replica behavior. Cover setup, passkey ceremonies, OIDC, active streams, scheduled checks, digest delivery, alert deduplication, Helm write locks and background monitors. No unclassified single-process assumption may remain at release.
2. Replace startup-wide ESO orphan completion with lease-aware recovery. Use database time, fencing revisions and idempotency records. Reconcile uncertain external results before retry. Use durable event cursors for cross-replica notifications, rechecking recipient policy at delivery. Distinguish expected local connections from shared delivery state.
3. Verify shared configuration and keys, connection pool budgets, graceful stream draining and rolling compatibility. Separate backend replica controls from unrelated workloads if needed. Keep one replica as the default. Permit more only in verified shared-state mode. Add readiness checks and a rolling strategy only after failover tests pass.

**Tests and exit** — add `backend/internal/store/work_leases_test.go`, `backend/internal/server/ha_access_test.go` and `scripts/test-access-ha.sh`.

- Interrupt the leader during reconciliation, digest dispatch and ESO bulk work. The successor respects current ownership. No active job is reaped or blindly repeated.
- Restart each of two replicas with non-sticky routing, missed change notifications and open streams. Verify shared sign-in, correct revocation and bounded database use.
- Render single and multiple replicas with and without prerequisites. Only compatible configurations deploy. Prove scale-down to one without losing shared state.

### U12. Migrate installations, prove recovery and publish the runbook

**Covers R1–R10.** Depends on U8, U9, U10 and U11. Extend `docs/central-access-rollout.md`, `README.md`, `SECURITY.md`, `backend/internal/store/migrations/NOTES.txt` and `helm/kubecenter/templates/NOTES.txt`. Add `scripts/test-central-access.sh`, `e2e/central-access.spec.ts` and a required integration workflow for the new deployment mode.

1. Publish the bootstrap order, endpoint allowlist format, certificate renewal, chart values, least-privilege role matrix, supported version matrix, backup procedure, restore drill and step-by-step troubleshooting for the readiness states. Document operator prerequisites for new namespaces.
2. Run the migration stages below against a populated legacy install, including a remote-admin account, local-only viewer, OIDC and LDAP members, pre-existing native bindings, duplicate group names across providers and an unreachable target. Rehearse rollback both before and after the first live revocation.
3. Record proof per target and client version, including actual Kubernetes audit identity, observed binding state, effective operation outcomes and timing. Use test-owned disposable targets. Keep production credentials and customer data out of CI.

**Tests and exit**

- A clean install completes AE1–AE6 through supported client paths. No end-user kubeconfig, manual per-user target binding or wildcard impersonation is needed.
- Upgrade, suspend an account, rotate a token, roll back the application and restore a backup. Confirm no retired grant reappears and all unrelated role bindings retain their original UIDs and subjects.
- Complete the fleet-scale load and failure exercise below. Unverified matrix entries remain explicitly unsupported for rollout.

## Rollout and Recovery

| Stage | Operator action | Gate to proceed |
|---|---|---|
| 0. Baseline | Back up PostgreSQL and protect encryption keys separately. Export user identities, app roles, mappings, target generations, native bindings and credential expiry. Capture the last usable local admin recovery path. | Rehearsed restore, verified independent cluster access and recorded legacy results |
| 1. Expand | Install additive schema and compatible clients. Inventory provider identities and target versions. Disable managed writes. | No changed legacy decisions. Identity collisions and unsupported clients have owners. |
| 2. Shadow | Map existing users to principals. Prepare explicit proposed grants and compare effective operations, including existing local users and admins. | Each gained or lost right is explained and approved. Unknowns remain blocked. No native object has been adopted. |
| 3. Pilot | Enroll local and two disposable nonproduction remotes in an isolated deployment. Assign the AE1 member to only the two remotes, using dev and prod as fixture names. Install bindings and named allowlists. Verify agent trust, admission and real access. Cut over with a versioned policy change and drain earlier sessions. | AE1–AE6, revocation, rotation and namespace continuity pass. Legacy permissions no longer authorize workload use on managed targets. |
| 4. Expand by target | Activate only verified target generations. Record results individually. Retire overlapping legacy grants and credentials only after operator review and successful observation. | Zero unexplained access gains. Every managed target has a current readiness record and independent recovery path. |
| 5. Availability | Enable a second replica after U11 proof. Rehearse a rolling restart and database interruption. | Shared sign-in, stream cutoff, one logical job result and clean recovery verified |

**Mixed-mode rule.** Pin mode to the canonical target in PostgreSQL. The user cannot choose it. Legacy targets retain their prior checks until their own cutover. A principal with legitimate legacy local access may still see local in this stage. A fully managed installation has no implicit local membership. Keep explicit account and administration routes available throughout.

**Rollback.** Freeze new assignments and disable workload traffic to the affected target while preserving revocations and diagnostics. Roll back to a managed-compatible build or scale to one shared-state replica. Do not start a legacy-only binary against active managed policy. Fence incompatible binaries at deployment, drain old pods before first activation and mark the minimum compatible schema and policy generation. Reverting a target to legacy requires a new reviewed diff against current revocations and confirmation that old credentials and grants cannot restore removed rights. Preserve tombstones and audit independently of down migrations. Refuse destructive schema rollback while managed data exists.

**Restore.** Start with workload traffic disabled and agent writes paused. Compare restored policy and target observations with an independently retained change and revocation journal. Invalidate old sessions, verify keys, recheck trust and target identity, and replay subsequent removals before reactivation. When the latest approved state cannot be established, require reviewed re-enrollment. Never infer current authorization from an old binding or backup alone.

## Verification Contract

| Layer | Required evidence |
|---|---|
| Backend | From `backend/`, run `go test ./... -race -cover -count=1` on a supported runner. Exercise the new store and migration suites with `KUBECENTER_TEST_DATABASE_URL` and `KUBECENTER_TEST_REQUIRE_DATABASE` set per the PostgreSQL harness. Use isolated databases for global invariants. |
| Clients | From `frontend/`, run `bun run check`, `bun test` and `bun run build`. From `mobile/`, run `flutter analyze` and `flutter test` on a Flutter runner. A missing SDK is an unrun gate. |
| Rendering | Lint both charts, run the new render matrix and inspect generated roles, bindings, admission policies and deployment strategies. Include default, upgrade, empty, unsupported and opt-in cases. |
| Real Kubernetes | Exercise the hub plus two disposable targets with conflicting permissions and a private API endpoint on each supported Kubernetes minor. Verify admission support, actual authorization responses and audit identities. Run `npx playwright test central-access.spec.ts` from `e2e/` with separate fresh identities. |
| External identity | Use a real test OIDC issuer and LDAP directory. Exercise membership change, provider outage, disabled accounts, duplicate displays, fresh login, enrollment-only and step-up. Check that no workload client is created before assignment. |
| Reliability | Measure time from committed revocation to denied next request and stream closure, grant-to-ready time, renewal margin, cache isolation, policy lookup latency, worker lag and database pool usage under representative peak load and a burst at twice that load. Record the actual pilot workload and limits. |
| Recovery | Run controlled target loss, interrupted reconciliation, credential replacement, agent restart, rolling backend restart, failed cutover and restored database drills. Attach redacted results and unresolved exceptions. |

### Risks and Operational Controls

- **Authority changes.** Treat catalog, admission policy, enrollment and trust changes as operator-owned. A separate review must verify the rendered permissions and admission behavior. Reserve the synthetic identity namespace and inventory any external grants referencing it. Do not treat central removal as removal of independent Kubernetes rights.
- **Availability.** Surface unready targets, heartbeat age, approval conflicts, credential expiration, directory evidence expiry, reconciliation failures and stale-worker counts. Preserve working targets during partial failure. Alert before renewal or convergence limits are breached.
- **Scale.** Named impersonation lists and group headers have practical size limits. Measure the largest expected deployment, including overlapping assignments and cold caches. Enforce tested limits before accepting a grant. Capacity overrun requires explicit design review.
- **Audit.** Record actor, stable principal, source, redacted diff, reason, request ID, target generation, revision, decision and observed outcome. Export change and revocation events to independent durable storage with a verifiable high-water mark for restore. Avoid usernames and group names as metric labels.

## Definition of Done

- All U1–U12 exits have reproducible evidence. Every audit row maps to a passing test or a documented rollout block.
- A platform administrator grants, changes, explains and revokes a user's or group's access across two targets in k8sCenter. A member signs in once and can perform only the approved operations. A platform administrator without workload assignments cannot act on managed workloads.
- The target cluster observes the intended individual identity, current grant groups and expected native decisions. Enrollment, named impersonation, private connectivity, rotation and failure states are demonstrably correct.
- Account recovery, zero-access sign-in, bounded revocation, independent cleanup, HA and rollback have all been exercised. No broad production enablement occurs on the strength of mock tests or a connected status indicator.
