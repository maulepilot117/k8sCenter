# Access decision inventory

This is the compatibility baseline for the managed-access rollout. The current release runs in legacy mode. The optional shadow store has no role in these decisions. No workload request should consume its output. For each managed path below the intended boundary is an additional condition on the current checks. Unsupported paths stay closed when managed enforcement is introduced.

## Request boundaries

Paths are under `/api/v1`. The authoritative method, handler and middleware lists are in [server routes](../backend/internal/server/routes.go), [AI routes](../backend/internal/server/ai_routes.go), [Rubrik](../backend/internal/rubrik/handler.go) and [Velero assurance](../backend/internal/velero/assurance_handler.go). The registry and cluster-related administration endpoints require application admin. Legacy REST workload calls use the local target by default and require application admin for a non-local `X-Cluster-ID`. Streams authenticate in-band. A remote ID must agree with the selected target and pass the WebSocket admin check. An application role does not create a Kubernetes binding.

| Owner and route family | Current boundary and data source | Managed scope and proof required before enablement |
|---|---|---|
| Server health, setup, auth, providers and enrollment | Public probes, setup guard, verified credentials, session and passkey rules | No target selector. Permit recovery before the first assignment. Keep enrollment scope restricted. |
| Server `auth/me`, step-up, own passkeys, preferences | Signed-in account. RBAC summary currently uses the local client and informers. Saved views are per user. | Separate identity from scoped permissions. Verify restored pins against current assignments. |
| Server `users`, `settings`, `audit/logs`, `clusters`, `admin/access/targets` | Application admin, existing step-up for sensitive edits. Registry and settings in PostgreSQL. Includes endpoint credentials, logs, metrics and compliance identities. | Admin-only configuration, no workload grant implied. Use a separate filtered discovery response. |
| Server `capabilities/{clusterID}`, `cluster/info`, dashboard summary and trends | Target-specific support checks and aggregate sources | Require current target, filter constituent data before aggregation. No local fallback for unknown remote data. |
| Resource handler `resources`, counts, actions and tasks | Typed and dynamic clients, local informer caches, remote lists and queued operations | Check verb, API group, kind, name, namespace and subresource for each operation. Bind task status and results to the original target and owner. |
| YAML, Wizards and extensions including custom resources | Preview and apply, discovery, direct clients, dynamic lists | Check each manifest and namespace at apply. Enforce managed object ownership. Recheck previews showing live data. |
| Storage, networking, certificates, external secrets, gateway, mesh | Feature clients, local caches, discovery and bulk jobs | Guard underlying resources, including cluster-scoped metadata. Require per-object scope for bulk operations. |
| Monitoring, logs, alerts and topology | Prometheus, Loki, graph and alert state, feature-specific service credentials | Enforce namespace and resource filters at source. Keep unrestricted query and label discovery behind separate admin restrictions. |
| Grafana proxy | Cookie or bearer plus admin, read methods only | Retain independent admin gate. Disable on managed targets until data scoping is demonstrated. |
| `ws/resources`, `ws/logs`, `ws/exec`, `ws/flows`, `ws/logs-search` | Hub subscriptions, pod logs or exec, Hubble and Loki. Individual streams have different remote support. | Pin target generation, check each subscription and operation, terminate on expiry or revocation. Keep local-only streams local. Preserve step-up and recording requirements. |
| Diagnostics, scanning, policies and limits | Cluster objects plus derived or cached reports | Filter source objects and historical rows by target and namespace. Restrict cluster-level reports to approved cluster scope. |
| Changes, incidents and GitOps | Resource clients, Git and tracked evidence in PostgreSQL | Check the pinned generation, each affected object, repository authorization and result visibility. Repeat before delayed work. |
| Helm | Release records and workload clients, revision and step-up checks | Preserve existing repository and Secret restrictions. Enforce rendered object permissions, including cluster scope. |
| Velero, assurance and Rubrik | Provider identities, mappings and backup history | Recheck source and destination independently at restore, include source ownership for snapshots. Preserve provider-specific controls. |
| Notifications, devices, rules and channels | Feed, unread counts, summaries, WebSockets and outbound delivery | Match target, namespace, recipient and current resource rights before reads, delivery or marking read. Keep configuration admin-only where required. |
| AI operations, actions, approvals, investigations and monitors | Per-feature policies, actor sessions and background processing | Keep product groups separate from cluster groups. Recheck actor, target, evidence and action on dispatch, approval, execution and retrieval. |
| Internal client proxy list and alert webhook | Internal trust or webhook credentials | These are independent infrastructure feeds. No end-user workload authority. |

## Background operations

- The hub's system clients support informers, health probes, discovery and inventory. Registration probes may check their own identity and named impersonation rights. Neither source grants a user access to cached data.
- Configured remote compliance snapshots, scheduled checks and service integrations keep their own identities. Evaluate current recipient rights before displaying or sending the result.
- User-originated changes, bulk jobs, deferred remediation, exports and retries must retain actor and target generation. Check current authorization before each later side effect. No automatic substitution of a service identity on expiration.
- The proposed access reconciler owns only approved, named bindings and impersonation entries. Shadow work is non-executable. Enrollment, trust verification and observed readiness must precede the first managed user request.

## Release checks

Run legacy request and WebSocket tests before changing route gates. When adding managed enforcement, exercise each registered method with a fully populated router, including optional features and aliases. A route missing an explicit classification must be unavailable in managed mode. Exercise mixed legacy and managed targets, a target with no assignments, an account with no local grant and an expired session. Compare authorization results with underlying resource decisions, including cache hits, stale generations and partial responses.
