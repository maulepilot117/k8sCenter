---
title: Rubrik Backup Provider - Plan
type: feat
date: 2026-11-12
topic: rubrik-backup-provider
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-brainstorm
execution: code
deepened: 2026-11-12
---

# Rubrik Backup Provider - Plan

## Goal Capsule

- **Objective:** Kubernetes namespace owners and backup admins can see whether Rubrik protects their namespaces and when the last good recovery point was taken. Within limits set by Kubernetes RBAC, they can also snapshot, assign an SLA to, or restore those namespaces from k8sCenter, with no RSC console login.
- **Means:** a backend `rubrik` package that calls the Rubrik Security Cloud GraphQL API as one service account and scopes every user through k8sCenter-defined RBAC grants (KTD1, KTD2), plus React islands in the existing Backup section.
- **Product authority:** the user, through the 2026-11-12 brainstorm, its document review, and the planning synthesis. The Product Contract wins on behavior, KTDs win on mechanism, units override neither. Velero pages and Release F Backup Assurance are context only.
- **Execution profile:** 18 PRs, each touching at most 5 files and each approved by the user before the next starts (repo `CLAUDE.md` Directive 2). Backend PRs 1–10 and PR18 (the capability row, right after PR6) come first, frontend PRs 11–16 follow, and PR17 turns on Helm wiring and operator docs.
- **Stop conditions:** stop and ask if an RSC operation the plan names is missing from Rubrik's published schema, if a change needs a sixth file in a PR, if GitNexus impact analysis reports HIGH or CRITICAL risk on an edited symbol, or if a new dependency would be needed.
- **Who finishes:** `ce-work` per PR, then `/ce:review` before each merge (repo rule). The user merges.
- **Open blockers:** none. Unverified RSC behaviors are listed under Risks and handled by fail-closed defaults.

---

## Product Contract

### Summary

Add Rubrik as a second provider in k8sCenter's Backup section, backed by the Rubrik Security Cloud (RSC) GraphQL API. An admin registers one RSC connection and maps each k8sCenter cluster to its RSC Kubernetes cluster. Users then get Rubrik pages for protection status, SLA compliance, snapshots and job history, plus on-demand snapshot, SLA assignment and same-cluster restore. A shared per-namespace Protection overview combines Velero and Rubrik, and Rubrik failures reach Notification Center. The provider ships disabled, labeled preview, with its write actions behind a second switch.

Product Contract preservation: changed R7 (multi-namespace protection sets are read-only for owners and admin-only to act on; user decision during planning) and R16 (protection-set snapshots restore in place only, because RSC offers no other same-cluster restore for them). After the second document review the user also changed R15 (pick the target object when several protect a namespace), R17 (broader own-permission matrix, source Secret read for cross-namespace restore, cluster-scoped snapshots admin-only) and R24 (one gap notification after an outage over 24 hours), and settled that operation reads re-check grants (KTD7). Clarified without scope change: R6 (how an earlier same-name namespace is detected), R22 (an invalid mapping counts as "not set up"), R26 (live pushes). Removed Deferred-to-Planning questions that the Planning Contract now answers.

### Problem Frame

Operators at the user's workplace protect Kubernetes workloads with Rubrik Security Cloud. Only backup admins have RSC logins. A namespace owner who wants to know whether their namespace is protected, or whether last night's snapshot failed, has to ask a backup admin. Backup admins switch between the RSC console and k8sCenter to connect a Rubrik object to the cluster, namespace and workloads it protects.

k8sCenter already gives namespace owners an RBAC-scoped view of their clusters and a Velero backup area, but nothing about Rubrik. Rubrik's API authenticates as one service account for the whole tenant, so k8sCenter cannot use the per-user Kubernetes impersonation it relies on everywhere else. Any Rubrik view or action k8sCenter offers would run with the service account's reach unless k8sCenter scopes it per user itself.

The homelab has no RSC tenant, and the user has no access to the work tenant from it. Everything is built against Rubrik's API documentation and verified against mocked responses.

### Key Decisions

- **Rubrik Security Cloud GraphQL is the only integration path.** The target environment is RSC SaaS. On-prem CDM and in-cluster Rubrik agent data are out (see Scope Boundaries). (session-settled: user-directed — chosen over on-prem CDM and in-cluster agent data: the work environment runs RSC, and nothing else is available.)
- **Both backup admins and namespace owners are users, scoped by RBAC.** Governs R5, R10, R21, R25. (session-settled: user-directed — chosen over admin-only and namespace-owner-only audiences: admins need the whole cluster, and app teams without RSC logins need their own namespaces.)
- **k8sCenter-defined virtual RBAC resources authorize every Rubrik read and write.** Operators grant them with ordinary Roles. The check runs through the existing cluster-aware access review, which needs no CRD to exist. Governs R5, R8, R9. (session-settled: user-approved — chosen over admin-only writes and implicit reuse of existing Kubernetes verbs: an explicit grant, the same mechanism operators already use for Velero, and fails closed.)
- **Manage scope is on-demand snapshot, SLA assignment and same-cluster restore, in that delivery order after monitoring.** Governs R14, R15, R16. (session-settled: user-approved — chosen over deferring restore or shipping monitor-only: the request was monitor and manage; restore risk is handled by R17 and R29.)
- **One Backup section with provider pages, plus a shared Protection overview.** The provider abstraction covers only the per-namespace protection summary, not actions or detail pages, because Velero's model (schedules, storage locations, Backup CRs) and Rubrik's (SLA domains, snapshots, RSC jobs) mostly don't line up. Governs R20, R21, R22, R23. (session-settled: user-approved — chosen over fully unified provider-agnostic pages and a separate Rubrik section: unified pages need a common model and a large Velero refactor; a separate section leaves two places to check.)
- **Rubrik alerting goes through Notification Center from a background poller. Backup Assurance is not extended.** Governs R24, R25, R26, R27. (session-settled: user-approved — chosen over on-view-only and folding Rubrik into Release F assurance: proactive alerts without touching assurance's Velero-shaped model.)
- **Verification is mock-only, and the provider ships disabled and labeled preview.** Governs R28, R29, R31. (session-settled: user-directed — chosen over testing at work and reads-at-work/writes-mocked: no tenant is reachable for testing.)
- **Write actions get their own operator switch, separate from the provider switch.** Turning on read-only monitoring must not also expose a restore path proven only against mocks. Governs R29.
- **One RSC connection per k8sCenter installation, mapped to many clusters, and only admins manage it.** A registry of several connections would carry management, health and alerting surface, plus a stored-data shape, for a second tenant nobody expects. A wrong mapping misdirects reads and writes, so mapping is admin-only and bound to the cluster's identity. Governs R1, R2. (session-settled: user-approved — chosen over a multi-connection registry: one tenant is the expected case.)
- **Namespace-owner access is local-cluster only.** k8sCenter's platform rule already restricts every non-admin request to the local cluster, so Rubrik on a remote cluster is admin-only. Lifting that rule is outside this work. Governs R10, R30. (session-settled: user-approved — chosen over leaving the remote limitation implicit: the platform's admin gate runs before any Rubrik check.)
- **A restore can never exceed what the user could create themselves.** Rubrik's agent restores RoleBindings, ServiceAccounts and Secrets as the service account, so the restore also requires the user's own Kubernetes permissions. Governs R17. (session-settled: user-approved — chosen over documenting the restore grant as namespace-admin-equivalent: keeps the project rule that cluster writes stay within the user's own permissions.)
- **Both RSC object families are supported: per-namespace objects and protection sets.** Per-namespace objects and namespace-scoped protection sets are fully usable by namespace owners; sets spanning several namespaces are read-only for owners and admin-only to act on. Governs R7, R11, R16. (session-settled: user-approved — chosen over building only per-namespace objects or only protection sets: which family the work tenant uses is unknown.)

### Actors

- A1. Backup admin: a k8sCenter admin. Registers the RSC connection, maps clusters, sees every namespace of a mapped cluster, and acts on any of them.
- A2. Namespace owner: a non-admin k8sCenter user. On the local cluster, sees and acts only on namespaces where the Rubrik RBAC resources grant it.
- A3. Kubernetes operator: grants the Rubrik RBAC resources with Roles and ClusterRoles on each cluster.
- A4. RSC: the system of record for protection state, SLA domains, snapshots and jobs. It runs every write as the configured service account.
- A5. Rubrik poller: a background process that watches RSC and raises notifications.

### Requirements

**Connection and cluster mapping**

- R1. An admin can register one RSC connection per k8sCenter installation: tenant URL, service-account client ID and client secret. The secret is write-only, encrypted at rest, and never returned by the API, logged or written to the audit log.
- R2. An admin maps each k8sCenter cluster to at most one RSC Kubernetes cluster, and each RSC Kubernetes cluster to at most one k8sCenter cluster. A mapping is bound to the k8sCenter cluster's registration generation, so it becomes invalid when that cluster is deleted or re-registered, and writes refuse while it is invalid. Only admins can change the connection or mappings, and every change is audited.
- R3. Admins can see the connection's health: last successful contact, authentication failure, or unreachable.
- R4. The tenant URL must pass k8sCenter's existing outbound-endpoint protections (HTTPS only, no private or reserved addresses), both when saved and when connecting.

**Access control**

- R5. A non-admin sees Rubrik data for a namespace only when they hold the Rubrik read grant for it on the mapped cluster. A namespace without the grant is absent from every Rubrik page, overview row and notification. Admins see every namespace of a mapped cluster.
- R6. A snapshot belongs to the namespace that existed when it was taken. A snapshot taken before the current namespace was created, or one whose RSC object is marked deleted, belongs to an earlier namespace and is visible and restorable only by admins.
- R7. A non-admin sees a protection set that covers more than one namespace only when they hold the read grant on every namespace it covers now and every namespace its snapshot covered. Only admins act on such a set, and a set whose coverage RSC does not resolve to namespaces is admin-only.
- R8. On-demand snapshot, SLA assignment and restore each require their own Rubrik write grant in the target namespace. The grant is checked server-side on every request, and a denial is audited.
- R9. Operators get documented example Roles and ClusterRoles for the read and write grants. The guidance says that cluster-admin and other wildcard roles already satisfy every Rubrik grant, and asks operators to audit wildcard bindings before turning on the writes setting. A user with no Rubrik read grant anywhere on the cluster sees how access is granted, not an empty "unprotected" state, and is not told which namespaces Rubrik protects.
- R10. Non-admin Rubrik access, for reads and writes, is available only on the local cluster. On a mapped remote cluster, k8sCenter's existing admin gate applies, so only admins see Rubrik data or act on it there.

**Monitoring**

- R11. For each namespace in a mapped cluster, the Rubrik view shows whether it is protected, its SLA domain assignments, its SLA compliance state, and its last successful snapshot time. When RSC assigns SLAs per protection set, each protection set in the namespace is shown with its own SLA.
- R12. For each namespace, users can browse snapshots (time, status, expiry) and snapshot job history, including failed jobs with the failure reason RSC reports.
- R13. Every Rubrik view shows when its data was last fetched from RSC. When RSC is unreachable or authentication fails, the view says so and never presents namespaces as unprotected.

**Management**

- R14. A user with the snapshot grant can take an on-demand snapshot of a namespace.
- R15. A user with the SLA grant can assign, change or remove a namespace's SLA domain, choosing only from SLA domains the service account can see. A change through k8sCenter never expires or shortens retention of existing snapshots, and a removal or change is confirmed in a step that shows the old and new SLA and, for a removal, says that protection stops. When more than one Rubrik object protects the namespace, the user picks which object the change applies to, and a removal's confirmation says whether the namespace stays protected by another object. (session-settled: user-approved 2026-11-12 — chosen over targeting only the per-namespace object or changing every protecting object at once.)
- R16. A user with the restore grant on the target namespace can restore a namespace snapshot into the same cluster. Restore to another cluster is not offered, and a protection-set snapshot restores only into its own namespace.
- R17. Before sending a restore, k8sCenter looks up the snapshot's source cluster and namespace in RSC on the server, and refuses unless all of these hold: the source belongs to the RSC cluster mapped to the selected cluster, the user holds the Rubrik read grant on the source namespace, and the user's own impersonated Kubernetes identity can create Roles, RoleBindings, ServiceAccounts, Secrets, ConfigMaps, Services, PersistentVolumeClaims, Deployments, StatefulSets and DaemonSets in the target namespace and can bind and escalate roles. For a restore into a namespace other than the source, the user must also be able to get Secrets in the source namespace. A snapshot that may hold cluster-scoped objects (CRDs, ClusterRoles, PersistentVolumes and the like) is restorable only by admins. A refusal is audited and nothing is sent to RSC. (session-settled: user-approved 2026-11-12 — broadened from the RBAC/Secret-only matrix, chosen over admin-only restore.)
- R18. The restore target picker lists only namespaces where the user holds the restore grant. The type-to-confirm text is the target namespace's name, and the confirmation says whether existing objects in the target will be overwritten.
- R19. Every write is audited with user, cluster, namespace, action, result (success, failure or denied) and the RSC job identifier. The UI shows the resulting RSC job's progress and outcome.

**Shared Protection overview**

- R20. A shared Protection overview in the Backup section lists, for the selected cluster, each namespace the user can see, which providers protect it, and the last good recovery point from each provider.
- R21. Each overview row follows its own provider's access rules: Velero data under the existing Velero RBAC, Rubrik data under R5.
- R22. The overview's Rubrik cell has defined states: not set up for this cluster, including an invalid mapping (admins see a setup prompt, others a neutral message), RSC unreachable or failing (with the last successful fetch time), protected, unprotected, and no access. "No access" looks the same as "Rubrik not applicable", so it reveals nothing.
- R23. Existing Velero pages, wizards and Backup Assurance behave exactly as before.

**Alerting**

- R24. The poller raises a Notification Center notification when a Rubrik snapshot job fails, when a namespace falls out of SLA compliance or returns to it, and when the RSC connection starts or stops failing. After a monitoring gap longer than 24 hours, failures older than 24 hours are not raised one by one; instead one admin-only notification says how long monitoring was down and asks the operator to check RSC for failures before the stated time. (session-settled: user-approved 2026-11-12 — chosen over unbounded catch-up and over dropping the gap silently.)
- R25. In the in-app feed, a namespace notification reaches only admins and users holding the Rubrik read grant for that namespace. Connection-level notifications are hidden from non-admins.
- R26. Rubrik notifications use fixed titles that never name a namespace or cluster object. Slack, webhook, mobile push and the email digest carry no namespace identity, following the External Secrets precedent, and live update pushes for Rubrik events carry no title.
- R27. Each transition produces one notification, even when k8sCenter runs with several replicas.

**Rollout and verification**

- R28. The Rubrik provider is off by default behind an operator setting. While it is off, k8sCenter makes no RSC calls and shows no Rubrik UI. While it is on, the UI labels Rubrik as preview.
- R29. Rubrik write actions have their own operator setting, off by default. While it is off, write controls are hidden and the write endpoints refuse.
- R30. Rubrik's remote-cluster support, admin-only per R10, is declared wherever k8sCenter declares remote capabilities: the capability table, the capabilities endpoint and the README.
- R31. Every RSC read and write the feature uses is covered by contract tests against recorded or mocked RSC responses. CI needs no real tenant.

### Access model

```mermaid
flowchart TB
  U[k8sCenter user] --> R{Remote cluster and not admin?}
  R -->|yes| D[Platform admin gate: 403]
  R -->|no| G{Rubrik RBAC grant on mapped cluster + namespace}
  G -->|read grant or admin| V[Rubrik pages, Protection overview rows, in-app notifications]
  G -->|write grant + writes switch on| W[Snapshot / SLA / restore request]
  G -->|no grant| X[Namespace hidden / request denied + audited]
  W --> S[RSC service account executes in RSC]
  P[Rubrik poller] --> N[Notification Center] --> G
  S --> A[Audit log with RSC job id]
```

Every path to Rubrik data goes through the per-namespace grant. Only admins skip it (R5). The RSC service account then acts with its own tenant-wide reach, which is why restore adds the source and own-permission checks in R17.

### Key Flows

- F1. Admin connects Rubrik
  - **Trigger:** An operator turns on the Rubrik provider setting.
  - **Actors:** A1, A3
  - **Steps:** The admin registers the RSC connection. k8sCenter validates the URL and credentials and shows connection health. The admin maps each cluster to its RSC Kubernetes cluster. The operator audits wildcard bindings and applies the example Roles for namespace owners.
  - **Covered by:** R1, R2, R3, R4, R9, R28
- F2. Namespace owner checks protection and takes a snapshot
  - **Trigger:** A namespace owner opens the Backup section on the local cluster.
  - **Actors:** A2, A4
  - **Steps:** The Protection overview shows their namespaces with Velero and Rubrik recovery points. They open the Rubrik view for one namespace, see its SLA, compliance and snapshot history, and take an on-demand snapshot. The job's progress appears in place.
  - **Covered by:** R5, R11, R12, R13, R14, R19, R20, R21, R22
- F3. Restore
  - **Trigger:** A user with the restore grant picks a snapshot.
  - **Actors:** A2 or A1, A4
  - **Steps:** They choose a target from namespaces where they hold the restore grant. k8sCenter runs the source and own-permission checks in R17, asks them to type the target namespace's name, sends the restore, audits it, and tracks the job.
  - **Covered by:** R8, R16, R17, R18, R19, R29
- F4. Failure alert
  - **Trigger:** An RSC snapshot job for a namespace fails.
  - **Actors:** A5, A1, A2
  - **Steps:** The poller detects the transition once across replicas and raises a notification for that namespace. Admins and grant-holders see it in their in-app feed. Configured channels receive it with a fixed title and no namespace identity.
  - **Covered by:** R24, R25, R26, R27

### Acceptance Examples

- AE1. **Covers R5, R20.** **Given** a non-admin holds the Rubrik read grant on `team-a` but not on `team-b`, both protected by Rubrik, **when** they open the Protection overview on the local cluster, **then** `team-a` shows its Rubrik recovery point and `team-b` has no Rubrik data, nor any sign that Rubrik protects it.
- AE2. **Covers R8, R16.** **Given** a user holds the restore grant on `team-a` only, **when** they try to restore a `team-a` snapshot into `team-b`, **then** k8sCenter refuses, sends nothing to RSC, and audits a denial.
- AE3. **Covers R17.** **Given** a user holds the restore grant on `team-b` but no Rubrik read grant on `team-a`, **when** they try to restore a `team-a` snapshot into `team-b`, **then** k8sCenter refuses, sends nothing to RSC, and audits a denial.
- AE4. **Covers R6.** **Given** namespace `team-c` was deleted and a new namespace with the same name now belongs to another team, **when** the new owner, who holds the read grant on `team-c`, opens its Rubrik view, **then** they see only snapshots taken after the current namespace was created, and the earlier snapshots are visible only to admins.
- AE5. **Covers R15.** **Given** namespace `team-a` has an SLA and ten snapshots, **when** a user with the SLA grant removes the SLA after confirming, **then** protection stops and all ten snapshots stay listed and restorable until their existing expiry.
- AE6. **Covers R13, R22.** **Given** RSC returns authentication errors, **when** anyone opens a Rubrik view or the Protection overview, **then** it reports the connection failure and the last successful fetch time, and no namespace appears unprotected.
- AE7. **Covers R25, R26.** **Given** a user can view namespace `team-b` through Kubernetes RBAC but lacks the Rubrik read grant there, **when** a `team-b` snapshot job fails, **then** that user receives no in-app notification, their live connection receives no title for it, and the Slack message the rule sends names no namespace.
- AE8. **Covers R29.** **Given** the provider is on and the writes setting is off, **when** a user with every Rubrik grant opens a namespace, **then** no snapshot, SLA or restore control appears, and a direct API call to any of them is refused.
- AE9. **Covers R27.** **Given** three replicas are running, **when** a namespace falls out of SLA compliance, **then** exactly one notification is created.
- AE10. **Covers R10.** **Given** a non-admin holds every Rubrik grant on a remote cluster, **when** they select that cluster and open a Rubrik view, **then** the existing admin gate refuses the request and no Rubrik data is shown.
- AE11. **Covers R7.** **Given** a cluster-wide protection set covers `team-a` and `team-b`, and an owner holds every Rubrik grant on `team-a` only, **when** they open `team-a`, **then** the set is not shown to them, and a direct snapshot or restore request against it is refused even if they later gain grants on both namespaces.

### Success Criteria

- With the provider setting off, a k8sCenter build behaves exactly as today, including Velero and Backup Assurance, and opens no connection to RSC.
- A planner or reviewer can trace every RSC GraphQL operation the feature uses to a contract test.
- The preview label stays until the integration has been validated against a real RSC tenant. That validation is outside this plan.

### Scope Boundaries

**Deferred for later**

- Extending Release F Backup Assurance (freshness policies, exceptions) to Rubrik.
- Restore to another cluster, restore or export into a new namespace, and file-level recovery.
- Creating or editing SLA domains, and Rubrik protection-set or resource-filter configuration.
- More than one RSC connection per installation.
- Non-admin Rubrik access on remote clusters, which needs the platform's remote admin gate lifted.
- Mobile screens for Rubrik.
- Dashboard widgets and command-palette entries for Rubrik.
- Per-user RSC identities, where each k8sCenter user acts in RSC as themselves instead of through the service account.
- Validation against a live RSC tenant.

**Outside this product's identity**

- On-prem Rubrik CDM support.
- Reading protection state from the in-cluster Rubrik agent instead of RSC.
- Becoming a general Rubrik console for non-Kubernetes workloads (VMs, databases, SaaS apps).

**Deferred to Follow-Up Work**

- Fix Notification Center's general feed filter, which today shows every namespaced notification to every non-admin (the RBAC summary is requested with no namespaces). This plan only adds a strict filter for Rubrik rows (KTD11).
- Validate the plan's GraphQL operation documents in CI against a pinned copy of Rubrik's published schema. It needs a GraphQL parser dependency and a large vendored schema file.
- A Playwright end-to-end test against a mocked RSC server.

**Considered and not built**

- Per-socket targeting of live notification pushes. A title-free refresh frame for Rubrik events (KTD11) closes the leak more cheaply; revisit if the WebSocket hub gains per-user targeting.
- Persisting Rubrik read data in PostgreSQL. The 30-second per-cluster cache is enough for the page and the poller; revisit if RSC rate limits bite.
- Using Rubrik's Go SDK. It carries heavy cloud-provider dependencies and its newest release is inside the 7-day package cooldown; revisit if the in-house client grows past simple queries.

### Dependencies / Assumptions

- **Assumption, must hold before implementation:** the RSC GraphQL API, authenticated as a service account, supports the operations named in KTD4, KTD8 and KTD9, which were confirmed against Rubrik's published schema (version header `v20261102-37`). U3 re-checks each against that schema before coding. Any capability the API lacks drops its requirement and is recorded as deferred, not worked around.
- The RSC service account's own Rubrik role caps what anyone can do through k8sCenter. The operator docs will recommend a role limited to Kubernetes objects.
- Notification Center does not filter non-admins' feeds today. The feed handler asks the RBAC summary for no namespaces, gets an empty set back, and the store then skips its namespace filter. The filter also has no cluster dimension. R25 is therefore met by a Rubrik-specific filter (KTD11), not by the existing one.
- The repo has no feature with a write-only operator switch. The closest precedent, the Cilium exec setting, gates one action, so R29 is a new pattern.
- Backend egress to RSC must be allowed by the Helm NetworkPolicy and any corporate proxy at the work site. The client honors `HTTPS_PROXY` like the existing metrics bindings.

### Outstanding Questions

**Resolve Before Planning**

- None.

**Deferred to Implementation**

- The exact confirmation wording for R18, since RSC does not document whether a restore overwrites existing objects. Until a tenant test settles it, the dialog says existing objects with the same names may be replaced.
- The list query for protection sets, which the published schema exposes through hierarchy queries rather than a single named list. U3 picks it from the schema.
- How to poll a protection-set `AsyncRequestStatus`; the schema has no Kubernetes-specific status query. KTD7 falls back to activity-series correlation.

### Sources / Research

- `backend/internal/velero/handler.go` and `backend/internal/velero/assurance_handler.go`: the access-check, visibility-over-candidates and admin-route patterns to copy.
- `backend/internal/k8s/resources/access.go`: `CanAccessGroupResource` issues a SelfSubjectAccessReview through an impersonated, cluster-aware client with no discovery check, which is what makes virtual RBAC resources possible.
- `backend/internal/server/middleware/cluster.go`: the admin gate that refuses non-admin requests to remote clusters.
- `backend/internal/server/handle_capabilities.go` and its pin tests: the capability rows and how a new row is added.
- `backend/internal/store/cluster_metrics.go` and `backend/internal/server/handle_cluster_metrics.go`: write-only secrets, origin pinning, probe-before-store and the binding audit helper.
- `backend/internal/k8s/cluster_router.go` and `backend/internal/server/ws_helpers.go`: the cluster registration generation and how it is compared.
- `backend/internal/k8s/safe_dialer.go` and `backend/internal/monitoring/resolver.go`: `StrictHTTPTransport`, the origin-bound bearer round tripper, and the no-redirect client.
- `backend/internal/velero/assurance_service.go` and `backend/internal/store/backup_assurance_delivery.go`: the leased collector, durable delivery intents and fixed-title notifications.
- `backend/internal/notifications/` (`handler.go`, `store.go`, `service.go`, `types.go`) and migration `000010_extend_nc_source_enum`: feed filtering, the WebSocket broadcast, field suppression and the source CHECK constraint.
- `docs/solutions/tracked-apply-durable-intent.md`, `docs/solutions/idempotent-create-client-request-id.md`, `docs/solutions/postgres-test-harness-conventions.md`, `docs/solutions/backend-resilience-conventions.md`, `docs/solutions/go-typed-nil-interface.md`.
- Rubrik: `https://developer.rubrik.com/Rubrik-Security-Cloud-API/authentication/` (service-account token exchange) and the published SDL `docs/graphql/schema-public.graphql` in `github.com/rubrikinc/rubrik-powershell-sdk` (MIT).

---

## Planning Contract

### Key Technical Decisions

- KTD1. **A small in-house GraphQL client on `net/http`, with no new dependency.** It uses `k8s.StrictHTTPTransport`, never follows redirects, attaches the bearer only to the stored tenant origin, and caps response bodies. It exchanges the client ID and secret at `/api/client_token` for a token that lasts about 12 hours, caches it in memory, refreshes it through singleflight five minutes before expiry, and re-authenticates once on a 401. Responses map to typed errors: unreachable, auth failed, rate limited (429, honoring `Retry-After`), GraphQL error (HTTP 200 with `errors[]`) and unreadable. Rubrik's Go SDK was rejected (see Considered and not built). A proxy from the environment is exempt from the private-address block, because work-site proxies often sit on private addresses. With a proxy in use, the tenant host is still resolved and checked with `k8s.ValidateRemoteURLContext` before each connection, so R4 holds. The client and service compare the connection row's revision before reusing a cached token or client, and rebuild on mismatch, following `cachedStillCurrent` in `monitoring/resolver.go`, so a save on one replica reaches every replica.
- KTD2. **Virtual RBAC resources live in API group `rubrik.kubecenter.io`.** Reads check `get` on `protections`. On-demand snapshot checks `create` on `snapshots`, SLA changes check `update` on `slaassignments`, and restore checks `create` on `restores`, all in the target namespace through `AccessChecker.CanAccessGroupResource` on the selected cluster. A check error on a remote cluster becomes a classified error and a check error on the local cluster becomes a denial, as in the Velero handler.
- KTD3. **Visibility is computed per request from a per-cluster cache.** Admins see everything. Non-admins reach Rubrik only on the local cluster (R10). Each candidate namespace gets one cached access check, following `assuranceVisibleNamespaces`, and a failed check fails the request rather than shortening the list. The earlier-namespace rule (R6) compares snapshot time with the namespace's `creationTimestamp` from the local informer. It treats an RSC `isRelic` object, and any object whose namespace no longer exists in the informer, as earlier. Multi-namespace sets follow R7, and a set with patterns but no resolved namespace list is admin-only. The detail response carries per-action flags (can snapshot, can change SLA, can restore) computed from these rules and the writes setting, so the UI never offers a control the server would refuse.
- KTD4. **Both RSC families normalize into one internal model.** Per-namespace objects come from `k8sNamespaces` and protection sets from `kubernetesProtectionSet` plus the hierarchy list query. Each object records its family, RSC id, covered namespaces (or "unresolved"), configured and effective SLA, newest snapshot and relic flag. A namespace counts as protected if any current object protects it, and its compliance is the worst of its current objects. Actions target the current per-namespace object first, then a current namespace-scoped set, never both. Objects that KTD3 classes as earlier (relic, or older than the namespace) never count toward protection, compliance or action targets; they stay listed for admins with their snapshots. (session-settled: user-approved — chosen over building one family only: which family the work tenant uses is unknown; governs R7, R11, R16.)
- KTD5. **SLA compliance is derived, with hysteresis owned by the poller.** RSC exposes no compliance field on these objects. A pure function evaluates one instant: in compliance while the newest snapshot is younger than 1.5× the SLA domain's most frequent schedule, read from the `slaDomains` operation, and "unknown" when that frequency cannot be read. The poller turns those evaluations into the persisted condition, which flips to out of compliance only after two consecutive evaluations. The API and pages report compliance from that persisted condition, and show "unknown" before the poller's first evaluation of an object, so pages, overview and notifications always agree across replicas.
- KTD6. **One migration, `000031`, creates every Rubrik table and adds `rubrik` to the notification source CHECK.** The tables are the connection, cluster mappings, tracked operations, poller condition states, failure events, delivery intents, the poller cursor and the poller lease. The connection row is keyed by an `id` that production fixes to `default`, so tests stay isolated under the Postgres harness rules. Mappings cascade-delete with their cluster and store the cluster's registration generation, compared as an instant (or the literal `local`). Changing the tenant URL to a new origin requires re-entering the secret, flushes the token cache, and deletes all mappings and poller state in one transaction, since RSC cluster ids belong to the old tenant. The connection row carries a revision that advances on every save; KTD1 uses it to invalidate caches on every replica.
- KTD7. **Writes use durable operation records, following `docs/solutions/tracked-apply-durable-intent.md`.** The client sends an operation id (`uuidv4()`), which is the row key. The row is written as `applying` before the RSC mutation and finalized by a guarded update. Errors follow the 409 taxonomy `operation_id_reused` / `operation_in_flight`. Each RSC object allows one in-flight restore or SLA change, and a snapshot is refused while a restore is in flight. An indeterminate outcome (timeout, 5xx, unparseable) is never resent, and an `unknown` row keeps blocking the per-object in-flight check until a later refresh (by stored handle, or activity series for the object since the operation started) shows the job finished or shows no job at all. Job tracking stores the family and handle (`taskchainId` or `AsyncRequestStatus.id`). It refreshes lazily on read and falls back to activity series filtered by object id and start time. Terminal states are `succeeded`, `failed`, `partial` and `unknown`. The write is audited once, when the decision is made, with the job id in `Detail`. Reading an operation re-checks access on every read: a non-admin owner must still hold the Rubrik read grant on the operation's namespace (target namespace for a restore), otherwise the read returns 404 (session-settled: user-approved 2026-11-12, chosen over ownership alone).
- KTD8. **SLA and snapshot mutations pin their safety arguments.** `assignSla` always sends `existingSnapshotRetention: RETAIN_SNAPSHOTS` and never `shouldApplyToExistingSnapshots`. "Remove" is `doNotProtect`. An on-demand snapshot always passes an SLA id: the object's effective SLA, or one the user picks when it has none.
- KTD9. **Restore uses `restoreK8sNamespace` for per-namespace objects and `restoreK8sProtectionSetSnapshot` in place for protection sets.** Both export mutations are unused. Before the call, the R17 checks run as one access matrix with the user's identity in the target namespace: `create` on roles, rolebindings, serviceaccounts, secrets, configmaps, services, persistentvolumeclaims, deployments, statefulsets and daemonsets, plus `bind` and `escalate` on roles and clusterroles. A cross-namespace restore adds `get` on secrets in the source namespace. A snapshot that may hold cluster-scoped objects is admin-only: every protection set not of type `namespace`, and any object whose resource selection includes a cluster-scoped kind. Whether a per-namespace object's snapshot can carry cluster-scoped kinds is checked against the SDL in U3; if it can, or if that cannot be determined, those snapshots are admin-only too (fail closed). The resolved source (RSC object, namespace, snapshot time) is stored on the operation row so the audit explains the decision.
- KTD10. **The poller is one leased collector per mapped cluster, modelled on the Release F collector, with its own lease table.** It ticks every 5 minutes. The first run records state silently. It keeps an activity cursor and catches up at most 24 hours. When the cursor is older than that, it raises one admin-only "monitoring gap" notification (fixed title, the gap's start and end in the body, unique per gap) and moves the cursor to 24 hours ago (R24). A failed RSC call freezes state as "unknown" instead of transitioning. The connection-failing condition opens after three consecutive failures, and 429s do not count. State is keyed by (cluster, RSC object, condition). Notifications are sent only from delivery intents that are unique per transition, with `ResourceUID` set to the transition row id so the 15-minute dedup window cannot swallow a real flap. An event for a multi-namespace set, an unresolved-coverage set, or an earlier object (KTD3) is stored with an empty namespace, which makes it admin-only. Each tick also marks operations stuck in `applying` past a grace period as `unknown`, and refreshes `running` and `unknown` operations from RSC instead of expiring them by age, since a restore can run for hours.
- KTD11. **Notification feed rows from source `rubrik` get their own filter, and live pushes for them carry no content.** Admins see every Rubrik row. For anyone else, a Rubrik row passes only when its cluster is `local` and its namespace is in an allowed set. That set comes from the distinct namespaces of Rubrik rows, each checked with the read grant through a visibility provider the Rubrik package supplies. The provider also returns each allowed namespace's creation time, and a non-admin sees a Rubrik row only if it was created at or after that time (R6). Rows with an empty namespace are admin-only. The filter applies to list, unread count, mark-read and mark-all-read, the feed's only id-addressed endpoints. Non-Rubrik rows keep today's predicate unchanged. When no provider is wired, Rubrik rows are admin-only. The WebSocket broadcast for a Rubrik row sends a refresh frame with no title, severity or source.
- KTD12. **Two koanf settings, `rubrik.enabled` and `rubrik.writesenabled` (`KUBECENTER_RUBRIK_ENABLED`, `KUBECENTER_RUBRIK_WRITESENABLED`), drive Helm values `rubrik.enabled` and `rubrik.writesEnabled`.** The handler and poller are built only when the provider is enabled, so routes do not exist otherwise. Write routes re-check the writes setting on every request. The frontend learns both from `GET /v1/rubrik/status`, which returns 404 when the provider is off.
- KTD13. **One static capability row, `rubrik.protection`, supported locally and remotely.** Remote access is admin-only through the platform gate. It authorizes on `list` `protections` in `rubrik.kubecenter.io` and its label says it requires the provider to be enabled. The Go table, the frontend's `CAPABILITY_OPERATION_IDS` (held in step by `TestCapabilityContractParity`) and the README's remote-support table all change together in PR18.
- KTD14. **The Protection overview is assembled in the browser from each provider's own API.** Velero data comes from the existing Velero backups endpoint and Rubrik data from the Rubrik namespaces endpoint, so each provider's access rules apply unchanged (R21). The row set is the namespace list the user already sees in the namespace picker, so a namespace no provider protects still gets a row. Velero's last good recovery point is the newest completed backup that includes the namespace, and an all-namespaces backup applies to every row. The Velero cell has its own states: protected, no backup, Velero not installed or no access, and error. No backend aggregation endpoint is added.
- KTD15. **RSC reads go through a per-mapped-cluster cache with a 30-second TTL and singleflight, shared by the API and the poller in one process.** Per-user filtering runs after the cache. "Last fetched" is the cache's fetch time, and data older than twice the poll interval shows as stale.
- KTD16. **Rubrik nav entries are gated client-side.** `NavItem` gains an optional `requires: "rubrik"` field. The nav renders those entries hidden on the server and on first client render, and reveals them after the status store reports the provider enabled. That respects the hydration guard (`check-no-render-is-browser`). `flattenGroups` in `constants.ts`, which feeds the command palette, skips `requires` items, so the palette never lists Rubrik pages. Only a 404 from the status endpoint means disabled. Any other failure is an error state that pages render as a failing-status banner with retry, while the nav keeps its last known state.

### High-Level Technical Design

Component shape. The `rubrik` package owns everything that talks to RSC, and other packages see it only through narrow interfaces.

```mermaid
flowchart TB
  subgraph rubrik [backend/internal/rubrik]
    C[client: token + GraphQL over StrictHTTPTransport]
    O[operations + model: two RSC families normalized]
    S[service: per-cluster 30s cache + mapping resolution]
    AC[access: grants, earlier-namespace rule, multi-namespace rule]
    H[handler: status, admin, reads, writes, restore]
    P[poller: leased per-cluster collector + operation sweep]
  end
  ST[(store: rubrik tables, migration 000031)]
  N[notifications: source rubrik, Rubrik row filter, title-free push]
  K[AccessChecker / local namespace informer]
  RSC[(Rubrik Security Cloud)]
  C --> RSC
  O --> C
  S --> O
  AC --> K
  H --> S
  H --> AC
  H --> ST
  P --> S
  P --> ST
  P --> N
  N -->|visibility provider| AC
```

Write path (snapshot, SLA and restore share it; restore adds the R17 matrix).

```mermaid
sequenceDiagram
  participant UI
  participant H as handler
  participant DB as rubrik_operations
  participant AC as access checks
  participant R as RSC
  UI->>H: POST write (operationId)
  H->>H: provider on, writes on, mapping valid
  H->>AC: grant + (restore) source, earlier-namespace, own-permission matrix
  AC-->>H: deny -> audit denied, 403
  H->>DB: insert applying (409 if reused / in flight)
  H->>R: mutation
  R-->>H: handle or error
  H->>DB: finalize running / failed / unknown
  H->>H: audit once with job id
  UI->>H: GET operation (lazy refresh from RSC)
```

Poller condition lifecycle for compliance and connection conditions. Failure events are one-shot rows keyed by activity series id.

```mermaid
stateDiagram-v2
  [*] --> Baseline: first tick for a mapped cluster
  Baseline --> Closed: state recorded, no notification
  Closed --> Pending: condition seen once
  Pending --> Closed: not seen next tick
  Pending --> Open: seen twice (compliance) / three failures (connection)
  Open --> Closed: cleared -> resolved delivery intent
  Closed --> Unknown: RSC call failed
  Open --> Unknown: RSC call failed
  Unknown --> Closed: next good tick, no transition emitted
  Unknown --> Open: next good tick, condition still present
```

### Output Structure

```text
backend/internal/rubrik/
  client.go            client_test.go
  operations.go        operations_test.go
  model.go             model_fuzz_test.go
  access.go            access_test.go
  service.go           service_test.go
  handler.go           handler_test.go
  reads.go             reads_test.go
  writes.go            writes_test.go
  restore.go           restore_test.go
  poller.go            poller_test.go
backend/internal/store/
  rubrik.go            rubrik_test.go
  rubrik_operations.go rubrik_operations_test.go
  rubrik_poller.go     rubrik_poller_test.go
  migrations/000031_create_rubrik.{up,down}.sql
frontend/src/pages/backup/rubrik.astro, overview.astro
frontend/src/pages/settings/rubrik.astro
frontend/src/islands/RubrikDashboard.tsx, RubrikSettings.tsx, ProtectionOverview.tsx
frontend/components/rubrik/RubrikWriteDialogs.tsx, RubrikJobStatus.tsx
docs/rubrik-operator-guide.md
```

### Sequencing

```mermaid
flowchart LR
  PR1 --> PR4
  PR2 --> PR3 --> PR4 --> PR5 --> PR6 --> PR7 --> PR8
  PR5 --> PR9 --> PR10
  PR8 --> PR10
  PR6 --> PR18 --> PR11 --> PR12 --> PR13 --> PR14 --> PR15
  PR9 --> PR16
  PR13 --> PR16
  PR18 --> PR17
  PR10 --> PR17
  PR15 --> PR17
  PR16 --> PR17
```

### System-Wide Impact

- **Notification Center (all users).** Every feed list, unread count and id-addressed endpoint gains a source-specific predicate, and the WebSocket broadcast gains a title-free branch. Non-Rubrik behavior must not change, and U9 pins that with a regression test. The general feed leak stays as it is (follow-up work).
- **Authorization model.** This is the first feature that authorizes a non-Kubernetes action with Kubernetes RBAC on a virtual API group. The `rubrik.kubecenter.io` group name becomes an operator-facing contract once Roles reference it, so renaming it later breaks installed Roles.
- **Database.** Migration `000031` alters a shared constraint (`nc_notifications_source_check`), which takes a brief lock on the notifications table. NOTES.txt records the lock impact and rollback.
- **Server startup.** With the provider on, `main` starts one more background collector and holds one more PostgreSQL lease per mapped cluster. Shutdown releases the lease within the existing 2-second release budget.
- **Capabilities and README.** The static capability table and the README's remote-support table each gain one row. Mobile reads the capabilities endpoint and ignores unknown rows.
- **Agents and automation.** No agent or MCP surface exists in k8sCenter, so there is no parity work.

### Implementation Constraints

- Before editing an existing symbol, run GitNexus `impact` and report risk. Before each commit, run `detect_changes` (repo `CLAUDE.md`). Expected touch points include the server route registration, notification store and handler functions, the broadcast, the capability table and `main`.
- Every background goroutine runs under `internal/recoverutil`, with `wg.Done` and channel closes outside the recovered closure.
- Optional collaborators are wired without typed-nil interfaces (`docs/solutions/go-typed-nil-interface.md`).
- New Postgres tests are env-gated and never build-tagged, and every new table has a test-controlled key.
- New islands use `client:load`, theme tokens only, `useIsClient()` for browser-only markup, and `uuidv4()` from the repo's helper, never `crypto.randomUUID`.
- No new dependency is expected. If one becomes necessary, its version must be at least 7 days old and the user approves it first.

---

## Implementation Units

| U-ID | Title | Key files | Depends on |
|---|---|---|---|
| U1 | Rubrik schema and connection store | `store/migrations/000031_*`, `store/rubrik.go` | none |
| U2 | Settings, audit actions and RSC client | `config/config.go`, `rubrik/client.go` | none |
| U3 | RSC operations and normalized model | `rubrik/operations.go`, `rubrik/model.go` | U2 |
| U4 | Access rules and per-cluster service | `rubrik/access.go`, `rubrik/service.go` | U1, U3 |
| U5 | Handler, status, admin API and wiring | `rubrik/handler.go`, `server/routes.go`, `main.go` | U4 |
| U6 | Read endpoints | `rubrik/reads.go`, `rubrik/handler.go` | U5 |
| U7 | Snapshot and SLA writes | `rubrik/writes.go`, `store/rubrik_operations.go` | U6 |
| U8 | Restore | `rubrik/restore.go` | U7 |
| U9 | Notification source and Rubrik row filter | `notifications/*.go` | U5 |
| U10 | Poller, deliveries and operation sweep | `rubrik/poller.go`, `store/rubrik_poller.go`, `main.go` | U8, U9 |
| U11 | Frontend status store and nav gating | `lib/rubrik-types.ts`, `SecondaryNav.tsx` | U6 |
| U12 | Rubrik settings page | `settings/rubrik.astro`, `RubrikSettings.tsx` | U11 |
| U13 | Rubrik namespace pages | `backup/rubrik.astro`, `RubrikDashboard.tsx` | U12 |
| U14 | Write dialogs and job status | `components/rubrik/*` | U13, U8 |
| U15 | Protection overview | `backup/overview.astro`, `ProtectionOverview.tsx` | U14 |
| U16 | Notification UI for Rubrik | `lib/notif-*.ts`, `NotifCenterBadges.tsx` | U9, U13 |
| U17 | Helm settings, README and operator guide | `helm/kubecenter/*`, `README.md`, `docs/rubrik-operator-guide.md` | U10, U15, U16 |
| U18 | Rubrik capability row (lands right after PR6) | `server/handle_capabilities.go`, `lib/capability-types.ts`, `README.md` | U6 |

Every PR group below is separate because repo `CLAUDE.md` Directive 2 requires phases of at most 5 files, each approved by the user before the next.

### PR1: Rubrik schema and connection store

Waits on: nothing.

### U1. Rubrik schema and connection store

**Goal:** Create every Rubrik table in one migration and the store for the connection and cluster mappings.

**Requirements:** R1, R2, R4; KTD6.

**Dependencies:** none.

**Files:**
- `backend/internal/store/migrations/000031_create_rubrik.up.sql` (create)
- `backend/internal/store/migrations/000031_create_rubrik.down.sql` (create)
- `backend/internal/store/migrations/NOTES.txt` (modify)
- `backend/internal/store/rubrik.go` (create)
- `backend/internal/store/rubrik_test.go` (create)

**Approach:**
1. The up migration creates the tables KTD6 lists and DROP+ADDs `nc_notifications_source_check` with `'rubrik'` added. The down migration restores the previous constraint and drops the tables.
2. The connection stores the tenant URL, client ID, encrypted secret (`store.Encrypt` with the database encryption key) and the secret's origin. A read returns a struct with only a `hasSecret` boolean, and the plaintext lives in a separate type documented as never logged or returned.
3. An upsert keeps a stored secret only while the URL origin is unchanged; otherwise it returns a sentinel the handler maps to "re-enter the secret". An origin change deletes mappings and poller state in the same transaction.
4. Mapping CRUD enforces both uniqueness directions and stores the cluster generation.
5. Every connection save advances a revision column, and a cheap read returns the current revision (KTD1, KTD6).
6. A read of the poller's persisted compliance conditions for one cluster, so U4 can report compliance before U10 lands (rows are absent until then, which reads as "unknown").

**Patterns to follow:** `store/cluster_metrics.go` (origin pinning, `MetricsTokens` split), migrations `000027`/`000028` and their NOTES sections, `store/backup_assurance_delivery.go` header comments.

**Test scenarios:**
- Round trip: migration up, down, up leaves the schema and source constraint as expected, and an insert with source `rubrik` succeeds only after up.
- Saving a connection then reading it returns `hasSecret: true` and never the secret bytes.
- Saving with a new URL on the same origin and no secret keeps the stored secret.
- Saving with a URL on a different origin and no secret returns the re-entry sentinel and changes nothing.
- Saving with a new origin and a new secret deletes every mapping and poller state row in the same transaction.
- Mapping a second k8sCenter cluster to an already-mapped RSC cluster returns a conflict.
- Deleting a cluster row cascades to its mapping.
- Each test uses its own connection id, not `default`.

**Verification:** store tests pass against the test database, and the migration round-trip test is named in NOTES.txt.

### PR2: Settings, audit actions and RSC client

Waits on: nothing (can be built and merged in parallel with PR1).

### U2. Settings, audit actions and RSC client

**Goal:** Add the two operator settings, the Rubrik audit actions, and the authenticated GraphQL transport.

**Requirements:** R1, R3, R4, R28, R29, R31; KTD1, KTD12.

**Dependencies:** none.

**Files:**
- `backend/internal/config/config.go` (modify)
- `backend/internal/audit/logger.go` (modify)
- `backend/internal/rubrik/client.go` (create)
- `backend/internal/rubrik/client_test.go` (create)
- `scripts/check-cluster-routing.sh` (modify: add `backend/internal/rubrik` to both handler and remote-routed lists)

**Approach:**
- The config adds a `Rubrik` struct with `Enabled` and `WritesEnabled`, both defaulting to false.
- The audit constants cover connection update and delete, mapping update and delete, snapshot, SLA assign and restore.
- The client takes an injectable base round tripper for tests, and the production constructor uses `k8s.StrictHTTPTransport`.
- The exported probe checks the URL with `k8s.ValidateRemoteURL` and exchanges the credentials.

**Patterns to follow:** `monitoring/resolver.go` (`bearerRoundTripper`, no-redirect client, exported probe over an unexported core), `monitoring/alertmanager.go` (typed errors, `LimitReader` of limit+1), `config.CiliumAgentConfig`.

**Test scenarios:**
- A token exchange posts form-encoded credentials to `/api/client_token` and caches the token for later queries.
- Two concurrent first queries perform one token exchange.
- A 401 on a query triggers exactly one re-exchange and retry, and a second 401 returns the auth-failed error.
- A 429 with `Retry-After` returns the rate-limited error carrying the delay.
- HTTP 200 with a non-empty `errors` array returns the GraphQL error with the message.
- A redirect response is not followed, and the bearer is never sent to another origin.
- A response larger than the cap returns the unreadable error.
- The production constructor refuses a loopback tenant URL and makes no request (strict transport proof).
- With a proxy configured on a private address, the client reaches the proxy, and a tenant URL resolving to a private address is still refused before any request.
- A cached token is discarded and re-exchanged when the stored connection revision changes, even without an explicit flush.
- A canary secret never appears in any returned error string or log line.

**Verification:** `go test ./internal/rubrik/...` passes, and `bash scripts/check-cluster-routing.sh` stays green with the new directory listed.

### PR3: RSC operations and normalized model

Waits on: PR2 (merge order only).

### U3. RSC operations and normalized model

**Goal:** Encode each GraphQL operation the feature uses and decode both RSC families into one model.

**Requirements:** R6, R7, R11, R12, R31; KTD4, KTD5, KTD8, KTD9.

**Dependencies:** U2.

**Files:**
- `backend/internal/rubrik/operations.go` (create)
- `backend/internal/rubrik/model.go` (create)
- `backend/internal/rubrik/operations_test.go` (create)
- `backend/internal/rubrik/model_fuzz_test.go` (create)
- `.github/workflows/fuzz.yml` (modify: add rows for the new fuzz targets)

**Approach:**
- Operations: `k8sClusters`, `k8sNamespaces(k8sClusterId)`, the protection-set list (chosen from the schema), snapshot lists for both families, `activitySeriesConnection` filtered by object id and status, `createK8sNamespaceSnapshots`, `createK8sProtectionSetSnapshot`, `assignSla`, `restoreK8sNamespace`, `restoreK8sProtectionSetSnapshot`, `taskchain`, and `slaDomains` (id, name and snapshot schedule frequencies, for the SLA dialogs and KTD5).
- Each operation is a constant document plus a typed decode into the normalized model, and pagination follows `hasNextPage` with a page cap.
- Before coding, each operation's fields are checked against the published SDL at the pinned version.
- Compliance evaluation (KTD5) is a pure, instantaneous function here: it judges one observation. The "must miss twice" hysteresis lives in the poller (U10), which persists conditions, and the API reads those persisted conditions (U1, U4).
- Relic objects (`isRelic`) decode with a relic flag and never count as protection for a namespace (KTD4).
- Each object decodes a `mayHoldClusterScoped` flag for KTD9: true for every protection set not of type `namespace` and for any resource selection naming a cluster-scoped kind. For per-namespace objects, check the SDL for a resource-selection field. If none exists, or it cannot be read, the flag is true (fail closed), and the implementer records that finding in the PR.

**Patterns to follow:** `velero` parsers and `parsers_fuzz_test.go`, `monitoring/alertmanager_fuzz_test.go`, oracle conventions in `docs/solutions/backend-resilience-conventions.md`.

**Test scenarios:**
- Each operation sends the expected operation name and variables to a fake TLS GraphQL server that dispatches on operation name.
- A namespace list spanning three pages is fully collected, and a cyclic cursor stops at the page cap with an error.
- A cluster-scoped protection set decodes with every namespace covered, and an application set with patterns but no resolved list decodes as "unresolved".
- A namespace that is both a per-namespace object and a namespace-scoped set reports protected, worst compliance, and the per-namespace object as action target.
- `assignSla` for a removal sends `doNotProtect` with `RETAIN_SNAPSHOTS` and no `shouldApplyToExistingSnapshots`. Covers AE5.
- An on-demand snapshot without an explicit SLA sends the object's effective SLA id.
- Instantaneous compliance: newest snapshot at 1.4× frequency judges in compliance, at 1.6× judges late, and a missing frequency judges unknown. (The two-evaluation rule is tested in U10.)
- A namespace whose only matching object is a relic reports unprotected, and the relic stays in the decoded model for admin views.
- `slaDomains` decodes id, name and the shortest snapshot frequency, and a domain with no schedule decodes with no frequency.
- Fuzz: arbitrary bytes into each decoder never panic (oracle A), and a canary secret in the transport context never appears in decoded output or errors (oracle D).

**Verification:** contract tests pass, each fuzz target runs locally for a short time without findings, and the fuzz workflow `-list` guard sees the new targets.

### PR4: Access rules and per-cluster service

Waits on: PR1 and PR3 (merge order only).

### U4. Access rules and per-cluster service

**Goal:** Decide what each user may see and do, and serve cached RSC data per mapped cluster.

**Requirements:** R2, R5, R6, R7, R8, R10, R13; KTD2, KTD3, KTD15.

**Dependencies:** U1, U3.

**Files:**
- `backend/internal/rubrik/access.go` (create)
- `backend/internal/rubrik/access_test.go` (create)
- `backend/internal/rubrik/service.go` (create)
- `backend/internal/rubrik/service_test.go` (create)

**Approach:**
- `service` resolves the selected cluster's mapping. It treats a generation mismatch as an invalid mapping and a missing RSC cluster as "target missing". It fetches through a 30-second singleflight cache keyed by cluster and exposes fetch time and staleness.
- `access` filters objects, snapshots and jobs for a user. It exposes a visibility provider (allowed namespaces for a user on a cluster) for the notifications package, and the grant checks for writes.
- Namespace creation times come from the local namespace informer, because non-admins only reach the local cluster. A source namespace that no longer exists counts as "created later than every snapshot", so its snapshots are admin-only (R7).
- Compliance shown by the API comes from the poller's persisted conditions (U1 read). With no persisted row yet, the API shows "unknown", never an instantaneous judgment, so the page and alerts agree.
- Before using a cached token or cached data, `service` compares the stored connection revision and drops both when it changed (another replica saved a new connection).

**Patterns to follow:** `velero/handler.go` `checkAccess` and `velero/assurance_handler.go` `assuranceVisibleNamespaces`/`exceptionVisible`.

**Test scenarios:**
- Covers AE1: a non-admin with the read grant on `team-a` only sees `team-a` and nothing from `team-b`.
- An admin sees every namespace without access checks.
- An access-check error on a candidate namespace fails the whole request instead of dropping that namespace.
- Covers AE4: snapshots taken before the namespace's creation time, and snapshots of a relic object, are hidden from a non-admin and visible to an admin.
- Covers AE11: a cluster-scoped set is hidden from an owner without grants on every covered namespace. With grants on every namespace it is visible, but its write check still refuses a non-admin.
- A set whose current coverage is `team-a` but whose snapshot covered `team-a` and `team-b` needs grants on both to show that snapshot.
- An unresolved-coverage set is visible only to admins.
- A mapping whose stored generation differs from the cluster's current generation is reported invalid, and write checks refuse it.
- Two concurrent reads of an expired cache make one RSC fetch.
- An RSC failure returns the last good data marked stale with its fetch time, never an empty "unprotected" list. Covers AE6.
- A namespace with a persisted "out of compliance" row reports out; one with no persisted row reports unknown.
- After the stored connection revision changes, the next read discards the cached token and data and re-fetches.
- A snapshot whose source namespace no longer exists is hidden from a non-admin and visible to an admin.

**Verification:** unit tests pass with a fake access checker and a fake RSC server.

### PR5: Handler, status, admin API and wiring

Waits on: PR4 (merge order only).

### U5. Handler, status, admin API and wiring

**Goal:** Expose `/v1/rubrik/status` and the admin connection and mapping API, and wire the package into the server only when the provider is enabled.

**Requirements:** R1, R2, R3, R4, R13, R28, R29; KTD6, KTD12.

**Dependencies:** U4.

**Files:**
- `backend/internal/rubrik/handler.go` (create)
- `backend/internal/rubrik/handler_test.go` (create)
- `backend/internal/server/server.go` (modify)
- `backend/internal/server/routes.go` (modify)
- `backend/cmd/kubecenter/main.go` (modify)

**Approach:**
1. `handler.go` holds the handler struct, a gate that checks authentication and the provider setting, and the route table (`RegisterRoutes`). Later units add their routes to that table.
2. Status returns `enabled`, `preview`, `writesEnabled`, and for admins the connection state and last success.
3. Admin endpoints require `middleware.RequireAdmin` and the write rate limiter. Saving a connection validates the URL, probes the credentials before storing, maps the re-entry sentinel to 409, flushes the token cache and audits without the URL or secret.
4. `main.go` builds the handler only when `cfg.Rubrik.Enabled` is set, passes the encryption key from the database config (falling back to the JWT secret, as other stores do), and registers the cluster-delete evict hook.

**Patterns to follow:** `server/handle_cluster_metrics.go` (order of validate, size cap, re-entry, probe, upsert, evict, audit), `velero/assurance_handler.go` `RegisterAssuranceRoutes`, `routes.go` `registerVeleroRoutes`.

**Test scenarios:**
- With the provider off, the server has no `/v1/rubrik` routes (404).
- A non-admin calling a connection or mapping endpoint gets 403.
- Saving a connection with a private-address URL returns 400 and stores nothing.
- Saving a connection whose probe fails returns the classified error and leaves the previous row untouched.
- A successful save is audited with action and result, and the audit entry contains neither the URL nor the secret.
- Status for a non-admin omits connection details, and for an admin includes connection state.
- Creating a mapping stores the current cluster generation, and re-registering the cluster makes status report the mapping invalid.

**Verification:** handler tests pass, `go vet ./...` and `go test ./...` pass repo-wide, and a homelab build with the setting off behaves as before.

### PR6: Read endpoints

Waits on: PR5 (merge order only).

### U6. Read endpoints

**Goal:** Serve the namespace list, namespace detail, snapshots, jobs and SLA domains. (The capability row is U18, because the capability parity test spans four more files.)

**Requirements:** R5, R6, R7, R9, R10, R11, R12, R13; KTD3.

**Dependencies:** U5.

**Files:**
- `backend/internal/rubrik/reads.go` (create)
- `backend/internal/rubrik/reads_test.go` (create)
- `backend/internal/rubrik/handler.go` (modify: register read routes)

**Approach:**
- `GET /v1/rubrik/namespaces` returns visible namespaces with protection, SLA assignments per object, compliance, newest snapshot, fetch time and stale flag.
- `GET /v1/rubrik/namespaces/{ns}` returns objects, snapshots and recent jobs for one namespace, filtered by U4.
- `GET /v1/rubrik/sla-domains` lists SLA domains the service account can see, for the SLA and snapshot dialogs.
- When the user has the read grant nowhere on the cluster, the list response carries a `noAccess` marker, so the UI can explain how access is granted (R9).
- Each namespace row and each object carries per-action flags (`canSnapshot`, `canChangeSla`, `canRestore`) computed from the user's grants, the writes switch, the in-flight block and the multi-namespace admin rule. The UI shows or disables controls from these flags and never re-derives the rules.

**Patterns to follow:** Velero read handlers for response shape and sorting a copy of cached data, never the shared slice.

**Test scenarios:**
- Covers AE1 at the HTTP layer.
- Covers AE10: a non-admin request with a remote cluster id is refused by the platform gate before any RSC call.
- A user with no read grant anywhere gets `noAccess` and no namespace names.
- Detail for a namespace the user cannot read returns 404, not 403, so it does not confirm the namespace exists in Rubrik.
- A failed job record shows RSC's failure message.
- A user with the read grant but no snapshot grant gets `canSnapshot: false`, and with writes switched off every action flag is false.
- A namespace covered only by a multi-namespace set gets `canSnapshot: false` and `canChangeSla: false` for a non-admin.

**Verification:** read tests pass, and `go vet ./...` and `go test ./...` pass repo-wide.

### PR7: Snapshot and SLA writes

Waits on: PR6 (merge order only).

### U7. Snapshot and SLA writes

**Goal:** Add on-demand snapshot and SLA assign, change and remove, with durable operation records and job tracking.

**Requirements:** R8, R14, R15, R19, R29; KTD7, KTD8.

**Dependencies:** U6.

**Files:**
- `backend/internal/rubrik/writes.go` (create)
- `backend/internal/rubrik/writes_test.go` (create)
- `backend/internal/store/rubrik_operations.go` (create)
- `backend/internal/store/rubrik_operations_test.go` (create)
- `backend/internal/rubrik/handler.go` (modify: register write and operation routes)

**Approach:**
- `POST /v1/rubrik/namespaces/{ns}/snapshots` and `PUT /v1/rubrik/namespaces/{ns}/sla` take an `operationId`. Both also take an `objectId`, which must name an object protecting `{ns}` that the user may manage. When exactly one object protects the namespace the field may be omitted. When several do, omitting it returns 400 `object_required` (R15).
- An SLA removal's response says whether another object still protects the namespace afterwards, for the confirmation text.
- `GET /v1/rubrik/operations/{id}` returns the operation to its owner (or an admin), re-checking the owner's read grant on the operation's namespace on every read (404 when it is gone, KTD7), and lazily refreshes a running job from RSC.
- Every write runs the gate, the writes setting, mapping validity, the grant check and the multi-namespace admin rule, then follows the KTD7 sequence.

**Patterns to follow:** `docs/solutions/tracked-apply-durable-intent.md` and the YAML tracked-apply store, and `docs/solutions/idempotent-create-client-request-id.md` for audit timing.

**Test scenarios:**
- Covers AE8: with writes off, both endpoints refuse with a reason and RSC receives nothing.
- A user without the snapshot grant gets 403, an audited denial, and no operation row.
- A repeated request with the same operation id and payload replays the stored result without a second mutation.
- The same operation id with a different namespace returns 409 `operation_id_reused`.
- An SLA change while another SLA change on the same object is in flight returns 409 `operation_in_flight`.
- An RSC timeout leaves the row `unknown`, and repeating the request does not resend the mutation.
- Covers AE5: removing an SLA sends the retain-existing-snapshots argument, pinned against the fake server.
- `GET` on a running operation refreshes from `taskchain` and reports `partial` for `PARTIAL_SUCCESS`, never success.
- An owner request against a multi-namespace set is refused even with grants on every covered namespace.
- Each write produces exactly one audit entry, carrying the RSC job id.
- With two objects protecting a namespace, an SLA change without `objectId` returns 400 `object_required`, and one with `objectId` changes only that object.
- An `objectId` that does not protect `{ns}` returns 404 and sends nothing to RSC.
- After the owner's read grant on the namespace is revoked, `GET` on their own operation returns 404; an admin still sees it.

**Verification:** write and store tests pass, including the Postgres-backed operation tests.

### PR8: Restore

Waits on: PR7 (merge order only).

### U8. Restore

**Goal:** Add same-cluster restore with the R17 checks and in-place-only restore for protection sets.

**Requirements:** R6, R8, R16, R17, R18, R19, R29; KTD7, KTD9.

**Dependencies:** U7.

**Files:**
- `backend/internal/rubrik/restore.go` (create)
- `backend/internal/rubrik/restore_test.go` (create)
- `backend/internal/rubrik/handler.go` (modify: register restore routes)

**Approach:**
- `GET /v1/rubrik/namespaces/{ns}/restore-targets` lists existing namespaces where the user holds the restore grant. A protection-set snapshot only offers its own namespace.
- `POST /v1/rubrik/restores` takes the snapshot id, target namespace and operation id. It resolves the source on the server, then runs, in order: mapping validity, source cluster match, the multi-namespace admin rule (a snapshot of a set that covers more than one namespace is admin-only, AE11), the cluster-scoped admin rule (an object with `mayHoldClusterScoped` is admin-only, KTD9), the earlier-namespace rule (a source namespace that no longer exists counts as earlier), the source read grant, the target restore grant, the own-permission matrix and the in-flight check, before writing the operation row and calling RSC.
- The response includes the overwrite notice text for the confirmation dialog.

**Patterns to follow:** U7's write sequence, and the Velero delete guard's live, fail-closed check style.

**Test scenarios:**
- Covers AE2: restore grant on `team-a` only, target `team-b`: refused, audited denied, no RSC call.
- Covers AE3: restore grant on `team-b`, no read grant on `team-a`: refused, audited denied, no RSC call.
- A snapshot whose source RSC cluster is not the mapped cluster is refused.
- A snapshot of an earlier same-name namespace is refused for a non-admin and allowed for an admin.
- A snapshot whose source namespace has been deleted is refused for a non-admin restoring into another namespace.
- Covers AE11: a non-admin with every grant is refused a restore from a cluster-scoped or multi-namespace set snapshot, and an admin is allowed.
- A user missing `bind` on clusterroles is refused even with every Rubrik grant.
- A user missing `create` on deployments (or any other kind in the KTD9 matrix) in the target is refused, and the audited denial names the missing permission.
- A cross-namespace restore by a user without `get` on secrets in the source namespace is refused; the same user restoring in place is allowed.
- A snapshot of an object flagged `mayHoldClusterScoped` is refused for a non-admin with every grant and allowed for an admin.
- A protection-set snapshot with a target other than its own namespace returns 400.
- A snapshot that expired between listing and clicking returns 404 and audits a failure.
- The target list excludes namespaces without the restore grant and never lists a namespace that does not exist.
- A successful restore stores the resolved source on the operation row and is audited once with the job id.

**Verification:** restore tests pass, and the routing guard stays green.

### PR9: Notification source and Rubrik row filter

Waits on: PR5 (merge order only). Can be built in parallel with PR6–PR8.

### U9. Notification source and Rubrik row filter

**Goal:** Add the `rubrik` notification source with field suppression, a strict feed filter for Rubrik rows, and title-free live pushes.

**Requirements:** R25, R26; KTD11.

**Dependencies:** U5 (the visibility provider interface shape from U4).

**Files:**
- `backend/internal/notifications/types.go` (modify: source constant, `Valid()`, list option for allowed Rubrik namespaces)
- `backend/internal/notifications/service.go` (modify: suppression list, broadcast)
- `backend/internal/notifications/store.go` (modify: Rubrik predicate in list, unread count, id-addressed queries)
- `backend/internal/notifications/handler.go` (modify: compute allowed set through an optional provider)
- `backend/internal/notifications/rubrik_filter_test.go` (create)

**Approach:** The handler takes an optional visibility provider interface defined in `notifications` (no import of `rubrik`). The store builds one predicate: non-Rubrik rows keep today's clause, and Rubrik rows use the KTD11 clause.

**Patterns to follow:** `velero/assurance_service.go` `notificationFor` (fixed titles, suppression), the ESO entry in `suppressResourceFieldsBySource`, `store_dedup_test.go` for test layout.

**Test scenarios:**
- Covers AE7 (feed): a non-admin with namespace access but no Rubrik grant sees no Rubrik row in list or unread count.
- A non-admin with the grant sees the row, and the unread count matches the visible rows.
- A Rubrik row with an empty namespace is visible only to admins.
- A Rubrik row on a remote cluster id is visible only to admins.
- With no provider wired, every Rubrik row is admin-only.
- Mark-all-read by a non-admin does not mark hidden Rubrik rows read.
- A Rubrik row for a namespace whose current creation time is later than the row's event time (an earlier same-name namespace) is admin-only, and so is a row for a relic object.
- Non-Rubrik rows return exactly what they returned before (regression).
- Covers AE7 (live): the broadcast frame for a Rubrik row has no title, severity or source.
- Slack, webhook and digest payloads for a Rubrik row carry no namespace or name.

**Verification:** notification tests pass, including the existing suites unchanged.

### PR10: Poller, deliveries and operation sweep

Waits on: PR8 and PR9 (merge order only).

### U10. Poller, deliveries and operation sweep

**Goal:** Raise Rubrik notifications from a leased per-cluster collector, and finalize stuck operations.

**Requirements:** R24, R25, R26, R27; KTD5, KTD7, KTD10.

**Dependencies:** U8, U9.

**Files:**
- `backend/internal/rubrik/poller.go` (create)
- `backend/internal/rubrik/poller_test.go` (create)
- `backend/internal/store/rubrik_poller.go` (create)
- `backend/internal/store/rubrik_poller_test.go` (create)
- `backend/cmd/kubecenter/main.go` (modify: start the poller, wire the visibility provider into the notifications handler)

**Approach:**
- The poller ticks under `recoverutil.Tick`, takes the per-cluster lease, and evaluates conditions through U3's instantaneous compliance function. It owns the hysteresis: a late judgment opens "out of compliance" only on the second consecutive late tick, and the persisted condition is what the API reads (U4).
- Events for relic objects are stored with an empty namespace, so they are admin-only.
- The operation sweep refreshes a stuck `applying` or `unknown` operation from `taskchain` when it has a job id, and moves it to `unknown` only when RSC cannot say. It never resends a mutation.
- It writes condition states, failure events and delivery intents in one transaction, then drains intents to `EmitSync` with fixed titles, `SuppressResourceFields` and `ResourceUID` set to the row id.
- The poller never calls a write mutation, and a pin test enforces that.

**Patterns to follow:** `velero/assurance_service.go` (lease, tick timeout, release on shutdown, drain, fixed failure reasons) and `main.go`'s assurance start block.

**Test scenarios:**
- The first tick for a mapped cluster records state and emits nothing.
- Covers AE9: three pollers sharing one database emit exactly one notification for a compliance transition.
- A snapshot failure series produces one notification, and seeing the same series again produces none.
- Hysteresis: one late tick persists no "out" condition and emits nothing, two consecutive late ticks persist "out" and open one notification, and a single on-time tick after that resolves it.
- The hysteresis counter survives a lease handover: a second replica taking the lease after one late tick opens the condition on the next late tick.
- An event for a relic object is stored with an empty namespace.
- A stuck operation with a job id is refreshed from `taskchain` to its real outcome; one without a job id becomes `unknown`.
- An RSC failure in a tick neither opens nor resolves anything.
- Three consecutive connection failures open one admin-only connection notification, and 429s do not count.
- An event for a cluster-scoped set is stored with an empty namespace.
- A namespace's notification carries the namespace in its row but not in its title.
- After a 30-hour outage, catch-up raises individual notifications only for failures in the last 24 hours, plus exactly one admin-only "monitoring gap" notification whose body states the gap; three replicas still produce one gap notification.
- A gap of 20 hours raises no gap notification.
- The poller code path contains no write mutation (pin test).

**Verification:** poller and store tests pass, and `go vet ./...` plus `go test ./...` pass repo-wide.

### PR11: Frontend status store and nav gating

Waits on: PR6 (merge order only).

### U11. Frontend status store and nav gating

**Goal:** Give the frontend Rubrik types, a status store, and nav entries that appear only when the provider is on.

**Requirements:** R28; KTD12, KTD16.

**Dependencies:** U6.

**Files:**
- `frontend/lib/rubrik-types.ts` (create)
- `frontend/src/lib/rubrik-status.ts` (create)
- `frontend/lib/constants.ts` (modify: optional `requires` on `NavItem`; `flattenGroups` leaves out `requires` items)
- `frontend/src/islands/SecondaryNav.tsx` (modify)
- `frontend/src/islands/SecondaryNav_test.tsx` (create or extend)

**Approach:**
- The status store fetches `/v1/rubrik/status` once per page through `lib/api.ts`. Only a 404 means "disabled". Any other failure is an "error" state: nav items stay hidden, and pages show a "could not load Rubrik status" message instead of "not enabled".
- The nav hides `requires` items until the store says enabled.
- `flattenGroups` (`frontend/lib/constants.ts`), which feeds the command palette, leaves out every `requires` item, so the palette never offers a Rubrik page that may be switched off. This keeps the palette unchanged and the PR inside its file budget.

**Patterns to follow:** existing `src/lib` signal stores, and `BackupAssurance.tsx` for status fetching and `useIsClient()`.

**Test scenarios:**
- With status 404, items marked `requires: "rubrik"` never render.
- With status enabled, they render after the fetch resolves, and the server render matches the first client render.
- Items without `requires` render as before.
- With status 500, `requires` items stay hidden and the store reports "error", not "disabled".
- `flattenGroups` output contains no `requires` item and is otherwise unchanged (regression for the command palette; this case lives in `SecondaryNav_test.tsx` to stay within five files).

**Verification:** `bun run check` and `bun test` pass.

### PR12: Rubrik settings page

Waits on: PR11 (merge order only).

### U12. Rubrik settings page

**Goal:** Let admins register the connection, see its health, and map clusters.

**Requirements:** R1, R2, R3, R4; F1.

**Dependencies:** U11.

**Files:**
- `frontend/src/pages/settings/rubrik.astro` (create)
- `frontend/src/islands/RubrikSettings.tsx` (create)
- `frontend/src/islands/RubrikSettings_test.tsx` (create)
- `frontend/lib/constants.ts` (modify: Settings nav entry with `requires: "rubrik"`)

**Approach:**
- The secret field is `type="password"` with `autoComplete="new-password"`, and when a secret is stored it shows "secret set".
- Changing the URL to another origin warns that the secret must be re-entered and that mappings will be cleared.
- Mappings list each k8sCenter cluster with a picker of RSC clusters, and flag invalid or missing ones.

**Patterns to follow:** `MetricsBindingForm.tsx` (secret handling, `sameOrigin`, toasts).

**Test scenarios:**
- A non-admin sees an "admins only" message and no form.
- Saving without re-entering the secret on a new origin shows the re-entry error from the API.
- An invalid mapping renders a re-confirm prompt.
- The secret value never appears in the rendered output after save.

**Verification:** `bun run check`, `bun test` and `bun run build` pass, and the internal-links guard resolves the new nav entry.

### PR13: Rubrik namespace pages

Waits on: PR12 (merge order only).

### U13. Rubrik namespace pages

**Goal:** Show each visible namespace's protection, SLA, compliance and recovery point, with a detail view for snapshots and jobs.

**Requirements:** R5, R9, R11, R12, R13, R28; F2.

**Dependencies:** U12.

**Files:**
- `frontend/src/pages/backup/rubrik.astro` (create)
- `frontend/src/islands/RubrikDashboard.tsx` (create)
- `frontend/src/islands/RubrikDashboard_test.tsx` (create)
- `frontend/lib/constants.ts` (modify: Backup nav "Rubrik" entry with `requires: "rubrik"`)

**Approach:** The island shows a preview badge, a last-fetched or stale banner, the namespace table and a detail drawer with Snapshots and Jobs tabs. It handles the not-set-up, `noAccess` and RSC-failing states.

**Patterns to follow:** `VeleroDashboard.tsx` and `BackupsResourceTable.tsx`.

**Test scenarios:**
- Covers AE6: an RSC-failing status renders the failure banner and last fetch time, and no namespace shows as unprotected.
- A `noAccess` response renders the how-to-get-access message with no namespace names.
- A namespace with two protection sets shows each set's SLA.
- With the provider disabled the page renders a "not enabled" state.

**Verification:** `bun run check`, `bun test` and `bun run build` pass.

### PR14: Write dialogs and job status

Waits on: PR13 and PR8 (merge order only).

### U14. Write dialogs and job status

**Goal:** Add snapshot, SLA and restore dialogs and in-place job status to the Rubrik detail view.

**Requirements:** R14, R15, R16, R18, R19, R29; F2, F3.

**Dependencies:** U13, U8.

**Files:**
- `frontend/components/rubrik/RubrikWriteDialogs.tsx` (create)
- `frontend/components/rubrik/RubrikWriteDialogs_test.tsx` (create)
- `frontend/components/rubrik/RubrikJobStatus.tsx` (create)
- `frontend/src/islands/RubrikDashboard.tsx` (modify)

**Approach:**
- Each dialog creates an operation id with the repo's `uuidv4()` and keeps it across retries of the same submission.
- Controls render from the API's per-action flags (`canSnapshot`, `canChangeSla`, `canRestore`, U6), never from rules re-derived in the browser.
- When several objects protect the namespace, the SLA and snapshot dialogs first list each object with its current SLA and the user picks one (R15). The SLA dialog then shows the old and new SLA. The removal dialog says protection stops, or that the namespace stays protected by the named other object. The snapshot dialog shows an SLA picker (from `/v1/rubrik/sla-domains`) when the object has no effective SLA, because RSC needs one for an on-demand snapshot.
- A namespace covered by a multi-namespace set shows a short "managed by an admin: this set covers several namespaces" note in place of its write controls.
- The restore dialog fills its picker from the restore-targets endpoint and uses `ConfirmDialog` with `typeToConfirm` set to the target namespace, plus the overwrite notice.
- Job status polls the operation endpoint while it is running.

**Patterns to follow:** `ConfirmDialog` usage in `BackupAssurance.tsx`.

**Test scenarios:**
- With writes disabled, no write control renders.
- With `canRestore: false` and `canSnapshot: true`, only the snapshot control renders.
- An object with no effective SLA shows the SLA picker in the snapshot dialog, and submit stays disabled until one is chosen.
- A multi-namespace-set namespace shows the admin note and no write controls for a non-admin.
- With two protecting objects, the SLA dialog requires picking one before submit, and the request carries that `objectId`.
- Removing the SLA from one of two protecting objects shows "still protected by <other object>", not "protection stops".
- An operation poll that starts returning 404 (grant revoked) stops polling and shows "no longer visible".
- The restore confirm button stays disabled until the target namespace name is typed exactly.
- A retried submission after a network error reuses the same operation id.
- A `partial` operation renders as partial, not success.
- A 409 `operation_in_flight` shows an "already running" message.

**Verification:** `bun run check`, `bun test` and `bun run build` pass.

### PR15: Protection overview

Waits on: PR14 (merge order only).

### U15. Protection overview

**Goal:** Show one per-namespace table of Velero and Rubrik protection with each provider's last good recovery point.

**Requirements:** R20, R21, R22, R23; KTD14.

**Dependencies:** U14.

**Files:**
- `frontend/src/pages/backup/overview.astro` (create)
- `frontend/src/islands/ProtectionOverview.tsx` (create)
- `frontend/src/islands/ProtectionOverview_test.tsx` (create)
- `frontend/lib/protection-overview.ts` (create: pure merge and cell-state logic)
- `frontend/lib/constants.ts` (modify: Backup nav "Overview" entry, not gated)

**Approach:**
- Rows come from the namespaces the user can list (`/v1/resources/namespaces`), not from either provider. A namespace neither provider protects still gets a row, which is the point of the overview.
- The overview fetches the Velero backups and, when the Rubrik status is enabled, the Rubrik namespaces. A pure function merges them and computes each cell's state.
- The Rubrik cell follows R22. The Velero cell has its own states: last completed backup time, "no backup covers this namespace", "last backup failed or partially failed" (with the last good time if any), "Velero not installed" and "could not load".

**Patterns to follow:** `velero-utils.ts` for backup phase and namespace inclusion.

**Test scenarios:**
- Covers AE1: an ungranted namespace's Rubrik cell renders identically to "not applicable".
- Covers AE6: the RSC-failing cell shows the last fetch time, not "unprotected".
- A namespace covered by an all-namespaces Velero backup shows that backup's time.
- With Rubrik disabled, the page shows Velero data only and no Rubrik column.
- An invalid mapping renders the not-set-up cell, with a setup link for admins only.
- A namespace with no Velero backup and no Rubrik object still has a row, showing "no backup" and "unprotected" (or "not applicable" when the user has no Rubrik grant).
- A namespace whose newest Velero backup failed shows "last backup failed" and the older completed backup's time.
- With Velero not installed, every Velero cell reads "Velero not installed", not "no backup".

**Verification:** `bun run check`, `bun test` and `bun run build` pass, and Velero pages are unchanged.

### PR16: Notification UI for Rubrik

Waits on: PR9 and PR13 (merge order only).

### U16. Notification UI for Rubrik

**Goal:** Let the notification center filter, label and link Rubrik notifications.

**Requirements:** R24, R26.

**Dependencies:** U9, U13.

**Files:**
- `frontend/lib/notif-center-types.ts` (modify)
- `frontend/components/ui/NotifCenterBadges.tsx` (modify)
- `frontend/lib/notif-action.ts` (modify: click target is the Rubrik page)
- `frontend/src/islands/NotificationFeed_test.tsx` (modify: Rubrik row case)

**Approach:** Follow the existing ESO source entries, and handle the title-free refresh frame by refetching the feed.

**Patterns to follow:** the ESO source in each of those files.

**Test scenarios:**
- A Rubrik row renders with the Rubrik label and badge and links to the Rubrik page.
- A title-free refresh frame triggers a feed refetch and renders no toast text.

**Verification:** `bun run check`, `bun test` and `bun run build` pass.

### PR17: Helm settings, README and operator guide

Waits on: PR10, PR15 and PR16 (merge order only).

### U17. Helm settings, README and operator guide

**Goal:** Expose the two settings in Helm and document setup, RBAC grants and egress.

**Requirements:** R9, R28, R29; KTD12.

**Dependencies:** U10, U15, U16.

**Files:**
- `helm/kubecenter/values.yaml` (modify: `rubrik.enabled`, `rubrik.writesEnabled`, both false)
- `helm/kubecenter/templates/configmap-app.yaml` (modify: env vars only when true)
- `README.md` (modify: a short Rubrik section; the remote-support table row ships in U18)
- `docs/rubrik-operator-guide.md` (create)

**Approach:** The guide covers the RSC service-account role, connection setup, cluster mapping, and example Roles for the read and each write grant. It also covers the wildcard-binding audit before enabling writes, NetworkPolicy and proxy egress to the tenant, and the preview status.

**Test expectation:** none for behavior. This is configuration and documentation, verified by Helm lint and template rendering.

**Verification:** `make helm-lint` passes, and `make helm-template` renders the env vars only when the values are true.

### PR18: Rubrik capability row

Waits on: PR6 (merge order only). Lands before PR11 and PR17.

### U18. Rubrik capability row

**Goal:** Declare `rubrik.protection` in the capability table and keep the Go table, the frontend id list and the README table in step (the repo rule for capabilities).

**Requirements:** R30; KTD13.

**Dependencies:** U6.

**Files:**
- `backend/internal/server/handle_capabilities.go` (modify: add the row)
- `backend/internal/server/handle_capabilities_test.go` (modify: both pin tests and `TestCapabilityContractParity`)
- `frontend/lib/capability-types.ts` (modify: add the id to `CAPABILITY_OPERATION_IDS`)
- `frontend/lib/capability-types_test.ts` (modify: expected id list)
- `README.md` (modify: "Remote cluster support" table row)

**Approach:** Per KTD13, the row is static, local and remote supported, and authorizes on `list` `protections` in the virtual `rubrik.kubecenter.io` group with no GVR probe (no CRD exists). Its label says it requires the Rubrik provider to be enabled.

**Patterns to follow:** the `velero.backups` and `velero.assurance` rows, and how earlier capability PRs touched these five files together. `server/readme_capability_parity_test.go` checks the README table against the Go table, which is why the README row ships here and not in U17.

**Test scenarios:**
- The pin tests include `rubrik.protection` as local and remote supported, authorizing on `list` `protections` in `rubrik.kubecenter.io`.
- The README parity test passes with the new table row.
- `TestCapabilityContractParity` passes with the new id on both sides, and the frontend id-list test matches.

**Verification:** `cd backend && go vet ./... && go test ./...` and `cd frontend && bun run check && bun test` pass, and the capability endpoint lists the new row.

---

## Risks & Dependencies

| Risk | Mitigation |
|---|---|
| RSC operations or fields differ from the published schema at the work tenant's version | U3 checks every operation against the pinned SDL, the provider ships as preview, and validation against a real tenant is the gate for dropping the label |
| Restore overwrite semantics and Secret/RBAC scope are unknown | Own-permission matrix (KTD9), conservative overwrite notice, writes switch off by default |
| Protection-set job status has no documented poll query | Activity-series fallback (KTD7) and an `unknown` terminal state instead of false success |
| RSC rate limits are undocumented | 30-second shared cache, 5-minute poller, 429 handling with `Retry-After`, 429s excluded from connection-failure counting |
| Access-check fan-out on large clusters | One cached check per candidate namespace through `AccessChecker`'s cache, as Velero assurance does; revisit if latency becomes visible |
| Egress blocked at the work site | Documented in the operator guide; the connection health shows "unreachable" instead of empty data |
| Existing notification feed leak for non-Rubrik rows | Out of scope here; listed as follow-up work |

---

## Verification Contract

| When | Command or check | Proves |
|---|---|---|
| Before editing an existing symbol | GitNexus `impact` (MCP or `node .gitnexus/run.cjs impact <symbol> --direction upstream --repo .`) | blast radius reported, no unacknowledged HIGH/CRITICAL |
| Every backend PR | `cd backend && go vet ./... && go test ./...` with `KUBECENTER_TEST_DATABASE_URL` set | builds, unit and Postgres tests green repo-wide |
| PR2 onward | `bash scripts/check-cluster-routing.sh` | the `rubrik` package uses no local-only clients on routed paths |
| PR3 and PR10 | each new fuzz target for a short local run, plus the fuzz workflow `-list` guard | decoders never panic and never leak the secret |
| Every frontend PR | `cd frontend && bun run check && bun test && bun run build` | lint, types, hydration and link guards, tests, build |
| PR17 | `make helm-lint` and `make helm-template` | chart valid, settings render only when enabled |
| PR18 | both the backend and the frontend commands above | capability parity holds across Go, TypeScript and README |
| Before each commit | GitNexus `detect_changes --scope all` | no unexpected graph changes, result not partial or truncated |
| Before each merge | `/ce:review`, then CI green via `gh pr checks <N> --watch` | repo merge rules |
| PR5 and PR17 | homelab smoke with the provider off, then on without a connection | no regression, and the "not set up" state renders |

---

## Definition of Done

- Every unit's verification holds and every PR's checks in the Verification Contract are green.
- With `rubrik.enabled` false, the app behaves exactly as before (Success Criteria).
- Every RSC operation in U3 has a contract test, and every acceptance example AE1–AE11 is covered by a named test.
- No Rubrik secret appears in any API response, log line, audit entry or error string (canary tests in U2 and U3).
- No new dependency was added, or any added one was approved and is at least 7 days old.
- Abandoned or experimental code from approaches that did not pan out is removed from each PR's diff.
- Each PR was approved by the user before the next PR started.
