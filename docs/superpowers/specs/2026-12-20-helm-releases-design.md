# Helm Releases — Design

Date: 2026-12-20 · Status: draft for approval

## Intent

Add a **Helm** item to the left nav, backed by new backend code, that lets an operator see every Helm release on a cluster, learn when a newer chart version is published, upgrade with one reviewed click, roll back, install new charts and uninstall releases. It must work with releases made by Helm 3 and Helm 4.

**Why:** two reasons, both from the requester:
1. Their own homelab charts are drifting out of date unnoticed.
2. Other k8sCenter users will expect Helm management from a "vCenter for Kubernetes". So it must work on clusters we have never seen, with charts from any source, private ones included.

**Success:** an operator opens Helm, sees which releases are behind, gets a notification when a new version lands, and can safely upgrade from the UI after seeing exactly what changes.

## Goals

- List Helm releases (all namespaces the user can see): name, namespace, chart, chart version, app version, status, revision, last deployed, chart source, "update available".
- Release detail: overview, values, history (revisions), rendered manifest, resources.
- Version tracking: link each release to a chart source and check it for newer versions; notify through the existing notification center.
- Manual upgrade with review (values diff + rendered-manifest diff), rollback to a prior revision, install, uninstall.
- Releases from Helm 3 and Helm 4 both handled.

## Non-goals (for now)

- Auto-upgrade policies of any kind (explicitly deferred by the requester).
- Mobile app parity.
- Helm 2 / Tiller (EOL 2020, different storage).
- Values-only edits without a version change (it is technically an upgrade; easy follow-up).
- A form generated from `values.schema.json` (follow-up; install/upgrade use the YAML editor).
- Redis or any new stateful service.

## Anti-goals (failure even if it "works")

- Upgrading a GitOps-managed release from k8sCenter (it would be silently reverted, or fight the controller).
- Alerting on the wrong chart (a false "update available" from a name collision, e.g. many charts named `postgresql`).
- Leaking secrets that live in release values.
- Using the backend service account's permissions for user actions.

## Constraints

- All user-initiated Kubernetes calls use impersonation via `ClusterRouter` (local and remote clusters).
- Writes audit-logged. Destructive actions use the type-to-confirm pattern.
- No default-off feature gates (CLAUDE.md): the feature ships on. Install-specific input (private repos, credentials) is entered under Settings.
- New Go dependency `helm.sh/helm/v4` must respect the 7-day cooldown (pick a version published ≥7 days ago).
- Background goroutines wrap work in `recoverutil`. Parse seams (release decoding, repo `index.yaml`, Artifact Hub JSON) get fuzz tests per `docs/solutions/backend-resilience-conventions.md`.
- Backend runs one replica (`replicaCount: 1`): in-memory caches are adequate.

## Approaches considered

| | Approach | Trade-off |
|---|---|---|
| **A (chosen)** | Helm Go SDK (`helm.sh/helm/v4`) for every operation (list/get/history/install/upgrade/rollback/uninstall), per-request impersonating client, short in-memory cache. | One code path; the SDK owns the storage format, Helm 3 ↔ 4 differences, hooks and SSA. Cost: a large dependency tree, and listing decodes release Secrets on each cache miss. |
| B | Decode `sh.helm.release.v1.*` Secrets ourselves from the informer, SDK only for writes. | Instant local lists, but two code paths, duplicates Helm's internal format (breaks if Helm changes it), large payloads held in informer memory. |
| Dropped | Shelling out to the `helm` binary. | Distroless backend image: no shell and no binary to call. |
| Dropped | Generating Flux `HelmRelease` objects. | Requires Flux and does nothing for existing releases. |

Requester picked **A**. They asked whether to add a DB/Redis cache layer: decided **no Redis**. Durable data (source links, latest-version results) goes in PostgreSQL. The release list uses the existing 30-second in-memory + singleflight cache pattern. Revisit Redis only if the backend scales out.

## Decided behaviour

### Chart sources and version tracking

A release records its chart's full `Chart.yaml` metadata (name, version, appVersion, home, sources, maintainers, icon) but **not** its repo. Each release is linked to a source by one of three methods, recorded and shown in the UI as the "link method":

1. **installed**: installed through k8sCenter, source recorded at install time.
2. **matched**: automatic Artifact Hub match. Search by chart name and keep only packages that publish the **exact deployed version**. Then compare home URL, source URLs, maintainers and icon. Exactly one clear winner → auto-link. Several plausible candidates → show them and ask the user to pick. No alert until a source is linked.
3. **manual**: user picks or overrides the source (an admin repo, an OCI ref or an Artifact Hub package).

Admin-added repositories (Settings, like `helm repo add`: HTTP(S) repo URL or OCI registry, optional credentials) take precedence over Artifact Hub when they carry the chart, so private charts work.

A link is saved once and is not re-matched on every check. A release with no link shows "no source known" with a one-click "link a source" action.

Artifact Hub lookups are **on by default**. Only chart names and versions leave the cluster. When unreachable (air-gapped), the UI says "Artifact Hub unreachable" and tracking falls back to admin repos.

A background job periodically checks each linked source for newer versions and stores the latest version per release in PostgreSQL. The list page reads stored results, so it never waits on the network. When a newer version is first seen, it emits a notification through the existing notification center (new `Source`, e.g. `helm`), so Slack, email and webhook channels work unchanged. Notify **once per new version**, not on every check.

### Upgrade (manual only)

- The Upgrade button opens a review screen with the target version (newest by default, dropdown for any), release notes or changelog link when the chart provides one, and two diffs:
  - user values vs. the new chart's defaults
  - rendered manifests now vs. after the upgrade (reuse the existing YAML diff view)
- **Values semantics:** user overrides on top of the new chart's defaults (`--reset-then-reuse-values` behaviour), never `--reuse-values`, which freezes old defaults. Values are editable before confirming.
- Apply method: leave SDK default `auto`. Upgrades and rollbacks keep the release's previous method (client-side apply for Helm-3-created releases, SSA for Helm-4 installs). New installs default to SSA. (Confirmed in Helm 4 docs.)
- Wait for rollout, then show success or failure.

### Rollback

Pick an earlier revision, see the diff, confirm.

### Install

Search admin repos + Artifact Hub, pick a version, edit values in the YAML editor pre-filled with the chart's defaults, preview the rendered manifests, then install. The source is recorded (link method `installed`).

### Uninstall

Type the release name to confirm. Warn that CRDs and PVCs usually survive an uninstall.

### GitOps-managed releases

Releases owned by Flux (`HelmRelease`) or Argo CD show as **read-only**, with a link to their GitOps page. No upgrade, rollback or uninstall buttons. Version tracking and alerts still apply. Reuse ownership detection from `backend/internal/gitops/ownership.go` where it fits.

### Permissions and audit

- Everything a user does runs as that user via impersonation, so a user can only list, install or change what their own RBAC allows. Seeing releases requires read access to Secrets in the namespace, since that is where Helm stores them.
- Every install, upgrade, rollback, uninstall, source-link change and repo change is audit-logged.

### Multi-cluster

Supported through `ClusterRouter` like other features. Update `capabilityOperations` + README remote-support table accordingly.

## Proposed (my calls; the builder may refine)

- **Release values are treated like Secret data.** Viewing values, and opening the upgrade or rollback review (which shows them), requires the same explicit reveal plus step-up (`s.requireStepUp`) plus audit as Secret reveal. The list and overview pages never include values.
- **Install/upgrade/rollback/uninstall require step-up.** They can create cluster-scoped objects (CRDs, ClusterRoles); same tier as other sensitive actions.
- **Background checker** follows the certmanager/ESO poller precedent (`recoverutil.Tick`). Check interval: 6 hours, plus an on-demand "check now" button.
- **Repo credentials** are stored encrypted with the existing store encryption (AES-256-GCM). Repo URLs are SSRF-validated like cluster URLs (`ValidateRemoteURLContext`), with DNS re-resolution at fetch time.
- **Artifact Hub calls** are rate-limited and cached (search results ~1h), with no user identity in requests.
- **PostgreSQL** (next migration, `000042_*`): tables for admin repositories, per-release source links (cluster, namespace, release name → source kind, URL/package, chart name, link method), and version-check state (latest version, checked at, last notified version).
- **Nav:** top-level "Helm" item, with pages `/helm` (releases), `/helm/[ns]/[name]` (detail), `/helm/install`. Repositories live under Settings.
- **API:** under `/api/v1/helm/...` (releases list/get/history/manifest/values, upgrade preview + apply, rollback preview + apply, install preview + apply, uninstall, source link/match/candidates, check-now). Admin repos under `/api/v1/settings/helm-repositories`. Response shapes follow the existing envelope.

## Settled after builder check

- **Checker identity (requester's decision, chosen as the most secure option): the service account's Secret access is never widened.**
  - Whenever any user loads the release list or a detail page, k8sCenter records each visible release's snapshot (cluster, namespace, release name, chart name, chart version, Chart.yaml metadata used for matching) in PostgreSQL. It does this with that user's impersonated access. This works the same for local and remote clusters.
  - The background checker reads only those snapshots plus repos and Artifact Hub. It never reads the cluster for them.
  - Additionally, for namespaces an operator has listed in the existing opt-in `rbac.secretsReaderNamespaces` (local cluster), the checker refreshes snapshots directly from the cluster with the service account, so command-line installs and upgrades there are caught without a page visit.
  - Accepted limit: elsewhere, a release changed outside k8sCenter is not tracked until someone next opens the Helm page. The UI shows each release's "last seen" time.
  - A snapshot whose release has disappeared on a later full list by a user with access to that namespace is removed.

- **Dependency:** `helm.sh/helm/v4` **v4.3.3** (published 2026-12-06, outside the 7-day cooldown). It requires Go ≥1.26 and client-go v0.37.2; the repo is on Go 1.27.5 / client-go v0.37.4, so Go's minimum-version selection keeps v0.37.4. No forced Kubernetes library upgrade. (CLAUDE.md's "client-go v0.35.2" is stale.)
- **k8sCenter's own release** (identified from the backend's own release name and namespace, passed in by the chart) is always read-only in the UI and refused by the API for upgrade, rollback and uninstall. Upgrading it from inside would kill the process doing the upgrade. Version tracking still applies.
- **Helm notification audience** = the release list audience: users who can read Secrets in that namespace, and admins. Add a source-specific filter in `notifications/store.go`, as rubrik and security already have.
- **GitOps read-only detection:** a release is Flux-owned when a Flux `HelmRelease` targets it (match release name + storage namespace from the HelmRelease spec/status), or its Secret or manifest objects carry `helm.toolkit.fluxcd.io/*` labels. Argo CD normally renders charts with `helm template` and creates no Helm release, so those apps never appear in the list: an explicit non-goal. An Argo app that genuinely owns a Helm release (rare) is detected through the Argo tracking label on its manifest objects.

## Left to the builder

- Exact SDK wiring for an impersonating `RESTClientGetter` per request and per cluster.
- Cache keys and TTLs beyond what's stated, table and column names, the endpoint list in detail.
- Artifact Hub match scoring details within the rule above (exact version required, one clear winner auto-links).
- UI layout within the Liquid Glass design system and existing ResourceTable / WizardStepper / YAML-diff components.
- Phasing (suggested: read-only list + detail → source linking + checker + alerts → upgrade/rollback → install/uninstall + repos settings).
