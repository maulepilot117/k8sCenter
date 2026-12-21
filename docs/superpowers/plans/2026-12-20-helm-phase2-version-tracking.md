# Helm Phase 2 — Version Tracking and Alerts Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every Helm release shows its chart source and whether a newer chart version exists. A notification fires once for each new version.

**Architecture:** User page loads record release snapshots in PostgreSQL, read with that user's own access. A 6-hour background checker reads only snapshots. It links each release to a source: an Artifact Hub package, matched automatically or picked by a user, or a public HTTP(S) repo URL a user enters. It then stores the latest version and emits a `helm` notification the first time it sees a newer version. The release list joins the stored results, so it never waits on the network.

**Tech Stack:** Go (chi, pgx/v5, golang-migrate, `github.com/Masterminds/semver/v3` already in go.sum via Helm), Astro/React islands.

**Spec:** `docs/superpowers/specs/2026-12-20-helm-releases-design.md` ("Chart sources and version tracking", "Settled after builder check").

## Global Constraints

- The service account's Secret access is never widened. The checker reads snapshots, not the cluster. The only exception is namespaces listed in `rbac.secretsReaderNamespaces` on the local cluster.
- Only chart names and versions leave the cluster. Requests to Artifact Hub carry no user identity and a generic `User-Agent: k8sCenter`.
- A link is saved once and is not re-matched on every check. No alert is sent until a source is linked.
- Notify **once per new version**: there is no repeat after a later check, an upgrade, or a restart.
- The feature ships on: no Helm value or config flag turns it on or off.
- Background work wraps in `recoverutil`. Parse seams (Artifact Hub JSON, repo `index.yaml`) get fuzz targets plus `fuzz.yml` rows.
- User-entered repo URLs are SSRF-checked with `k8s.ValidateRemoteURLContext` and fetched through `k8s.SafeDialContext`.
- Every source-link change is audit-logged.
- Requires PostgreSQL. Without it, the tracking fields are absent and the list still works, as in Phase 1.

**Out of this phase (my calls):** admin-added repositories with credentials, OCI sources, and the "installed" link method all move to Phase 4 with install. That is also when Settings › Helm repositories ships. Phase 2 sources are Artifact Hub packages and public HTTP(S) repo URLs only.

## Review Focus

1. **Name collision.** Two Artifact Hub packages both publish the deployed version and neither wins on metadata. The release must be left **unlinked with candidates**, never auto-linked. A test for this is in Task 2.
2. **Versions that aren't plain semver** (`v1.2.3`, `1.2.3-rc.1`, `2024.01.15`, garbage). Prereleases are never "latest" for a stable deployment. A version that doesn't parse produces no alert and shows "can't compare". A test for this is in Task 3.
3. **Artifact Hub unreachable or rate-limited (429/5xx).** State is `unreachable`, the stored latest version stays, and nothing is re-notified. A test for this is in Task 5.
4. **A user upgrades to the new version from the command line after the alert.** No repeat alert. A later, newer version alerts once. A test for this is in Task 5.
5. **The same namespace and release name on two clusters** get separate snapshots, links and notifications. A test for this is in Task 1.

---

### Task 1: Storage (migration 000042 + store)

**Files:**
- Create: `backend/internal/store/migrations/000042_helm_tracking.up.sql`, `.down.sql`
- Create: `backend/internal/helm/store.go`, `backend/internal/helm/store_db_test.go` (same harness and skip rule as `internal/notifications/digest_db_test.go`)
- Modify: `backend/internal/helm/releases.go`: extend `storedRelease.Chart.Metadata` with `Home string`, `Sources []string`, `Maintainers []struct{Name, Email string}`, and carry them on `ReleaseSummary` as `Match MatchMeta \`json:"-"\``.

**Interfaces:**
- Produces:
  - `type MatchMeta struct { Home string; Sources []string; Maintainers []string /* names */ }`
  - `type Snapshot struct { ClusterID, Namespace, Release, Chart, ChartVersion, AppVersion, Icon string; Match MatchMeta; LastSeen time.Time }`
  - `type SourceKind string` with values `"artifacthub"` and `"repo"`. `type LinkMethod string` with values `"matched"` and `"manual"`.
  - `type Link struct { Kind SourceKind; Ref string /* "repoName/packageName" or the repo URL */; Chart string; Method LinkMethod; LinkedBy string; LinkedAt time.Time }`
  - `type CheckState struct { Status string /* "linked","ambiguous","none","unreachable","error" */; Latest string; CheckedAt time.Time; Detail string; LastNotified string; Candidates []Candidate }`
  - `type Candidate struct { Ref, DisplayName, Publisher string; Verified bool }`
  - `type Tracking struct { Link *Link; State *CheckState; LastSeen time.Time }`
  - Store methods:
    - `UpsertSnapshots(ctx, clusterID string, rels []ReleaseSummary) error`
    - `PruneSnapshots(ctx, clusterID, namespace string, keep []ReleaseSummary) error` (namespace `""` = the whole cluster)
    - `Snapshots(ctx) ([]Snapshot, error)`
    - `Tracking(ctx, clusterID string, keys []ReleaseKey) (map[ReleaseKey]Tracking, error)`
    - `SetLink(ctx, ReleaseKey, *Link) error` (nil deletes the link and the check state)
    - `SaveCheck(ctx, ReleaseKey, CheckState) error`
  - `type ReleaseKey struct{ ClusterID, Namespace, Release string }`

Tables (`helm_` prefix). The primary key is always `(cluster_id, namespace, release)`, and `cluster_id` is normalized like notifications, so `''` is local:
- `helm_release_snapshots`: chart fields, `match jsonb`, `last_seen_at`.
- `helm_source_links`: `kind`, `ref`, `chart`, `method`, `linked_by`, `linked_at`.
- `helm_version_checks`: `status`, `latest`, `checked_at`, `detail`, `last_notified`, `candidates jsonb`.

Deleting a snapshot cascades its link and check (FK `ON DELETE CASCADE`).

- [ ] **Step 1:** Write the tests:
  - `TestStore_SnapshotRoundTrip`: upsert, then `Snapshots` returns the same fields with `LastSeen` set.
  - `TestStore_SameReleaseTwoClusters`: `a/web` on `""` and on `"c2"` give two snapshots, and `SetLink` on one leaves the other unlinked.
  - `TestStore_PruneNamespaceKeepsOthers`: pruning namespace `a` keeps `b`.
  - `TestStore_PruneCascades`: a pruned snapshot's link and check are gone.
  - `TestStore_LinkThenUnlink`: `SetLink(nil)` also clears the check state, so the next check re-matches.
- [ ] **Step 2:** Run `cd backend && go test ./internal/helm/ -run TestStore`. Expected: FAIL (undefined) or SKIP without the DB harness. Run it with the harness the notifications DB tests use.
- [ ] **Step 3:** Write the migration and `store.go` (`Store{pool *pgxpool.Pool}`, `NewStore(pool)`).
- [ ] **Step 4:** Run the same command. Expected: PASS.
- [ ] **Step 5:** Commit `feat(helm): store release snapshots, source links and version checks`.

### Task 2: Artifact Hub client and matcher

**Files:**
- Create: `backend/internal/helm/artifacthub.go`, `match.go`, `artifacthub_test.go`, `match_test.go`, `artifacthub_fuzz_test.go`
- Modify: `.github/workflows/fuzz.yml` (rows `FuzzParseSearch` and `FuzzParsePackage`)

**Interfaces:**
- Produces:
  - `type ArtifactHub struct{ base string; http *http.Client; limiter *rate.Limiter; cache *ttlCache }`
  - `NewArtifactHub(base string) *ArtifactHub`. The base is `https://artifacthub.io/api/v1`, timeout 10 s, rate 1 req/s with burst 5, responses cached 1 h by URL, and bodies capped at 4 MiB.
  - `(*ArtifactHub) Search(ctx, chart string) ([]AHPackage, error)` calls `GET /packages/search?ts_query_web=<chart>&kind=0&limit=60`. Keep only exact `name == chart`.
  - `(*ArtifactHub) Package(ctx, ref string) (*AHPackage, error)` calls `GET /packages/helm/{repo}/{name}`.
  - `(*ArtifactHub) HasVersion(ctx, ref, version string) (bool, error)` calls `GET /packages/helm/{repo}/{name}/{version}`. 404 means false.
  - `type AHPackage struct { Ref /* repo.name + "/" + name */, Name, Version, HomeURL, Icon string; Links []string; Maintainers []string; Versions []string; Repo struct{ Name, DisplayName, URL, Org string; Verified, Official bool } }`
  - `var ErrUnreachable = errors.New("artifact hub unreachable")` covers network errors, 429 and 5xx.
  - `Match(ctx, ah, snap Snapshot) (link *Link, cands []Candidate, err error)`

**Match rule (spec: exact version required, one clear winner auto-links):**
1. Search candidates. Keep only those where `HasVersion(ref, snap.ChartVersion)` is true. Check at most 10, preferring verified or official repos. If none remain, the result is `none`.
2. Score each candidate:
   - +3 for a home URL equal to `snap.Match.Home` (after normalizing scheme, trailing `/` and `www.`);
   - +3 for any shared source URL (`Sources` against `Links`);
   - +1 for any shared maintainer name;
   - +1 for the same icon URL.
3. Exactly one candidate is a **clear winner** when its score is ≥ 3 and beats every other candidate by ≥ 2. Return that link with `Method: matched`. Otherwise return no link plus the candidates, which gives status `ambiguous`. A single candidate with a score of 0 still auto-links only if it is the **only** package with that name on Artifact Hub; otherwise the result is `ambiguous`.

The field names in `AHPackage` must be checked against `https://artifacthub.io/docs/api/openapi.yaml` (`home_url`, `links[].url`, `maintainers[].name`, `available_versions[].version`, `repository.{name,display_name,url,organization_name,verified_publisher,official}`). Test fixtures are copied from real responses.

- [ ] **Step 1:** Write the tests, using an `httptest.Server` that serves fixtures:
  - `TestMatch_ClearWinnerAutoLinks`
  - `TestMatch_TwoEqualCandidatesAmbiguous` (Review Focus 1: two `postgresql` packages publish `15.2.0` with no metadata match, so the result is no link and 2 candidates)
  - `TestMatch_ExactVersionRequired` (a candidate without the deployed version is dropped)
  - `TestMatch_NoCandidates`
  - `TestArtifactHub_429IsUnreachable`
  - `TestArtifactHub_CachesSearch` (two `Search` calls make one HTTP request)
  - `TestArtifactHub_NoIdentityHeaders` (no `Authorization` or `Cookie` header, and the UA is `k8sCenter`)
- [ ] **Step 2:** Run `go test ./internal/helm/ -run 'TestMatch|TestArtifactHub'`. Expected: FAIL.
- [ ] **Step 3:** Implement. `ttlCache` is a small mutex-guarded map with expiry and a 500-entry cap.
- [ ] **Step 4:** Run the same command. Expected: PASS. Run each fuzz target for 30 s.
- [ ] **Step 5:** Commit `feat(helm): Artifact Hub lookup and source matching`.

### Task 3: Versions and repo-URL sources

**Files:**
- Create: `backend/internal/helm/versions.go`, `repoindex.go`, `versions_test.go`, `repoindex_test.go`, `repoindex_fuzz_test.go`
- Modify: `backend/go.mod` (promote `github.com/Masterminds/semver/v3 v3.5.0` to direct, same version), `.github/workflows/fuzz.yml` (row `FuzzParseIndex`)

**Interfaces:**
- Produces:
  - `Latest(deployed string, available []string) (latest string, newer bool, ok bool)`. `ok` is false when `deployed` doesn't parse. Prereleases count only when `deployed` is itself a prerelease. Strings that don't parse are ignored.
  - `RepoVersions(ctx, repoURL, chart string) ([]string, error)` fetches `<repoURL>/index.yaml` after `ValidateRemoteURLContext`, over a client whose dialer is `k8s.SafeDialContext`, with a 10 s timeout. The body is capped at 10 MiB (`errIndexTooLarge`, whose message is "repository index too large; link its Artifact Hub package instead"). It returns `entries[chart][].version`.
  - `ValidateRepoURL(ctx, raw string) error`: the URL must be https or http, and must have no userinfo, query or fragment.

- [ ] **Step 1:** Write the tests:
  - `TestLatest` (table): `("1.2.0", ["1.2.0","1.3.0","1.4.0-rc.1"]) → "1.3.0", true, true`; `("v1.2.0", ["v1.10.0"]) → "v1.10.0", true, true`; `("1.4.0-rc.1", ["1.4.0-rc.2"]) → "1.4.0-rc.2", true, true`; `("1.2.0", ["1.1.0"]) → "1.2.0", false, true`; `("latest", ["1.0.0"]) → "", false, false`; `("1.2.0", ["garbage"]) → "1.2.0", false, true`.
  - `TestRepoVersions_ReadsIndex`
  - `TestRepoVersions_TooLarge`
  - `TestValidateRepoURL_RejectsPrivateAndUserinfo` (`http://169.254.169.254/`, `https://u:p@x.io/`, `file:///`)
- [ ] **Step 2:** Run `go test ./internal/helm/ -run 'TestLatest|TestRepoVersions|TestValidateRepoURL'`. Expected: FAIL.
- [ ] **Step 3:** Implement. For SSRF tests that need a loopback `httptest` server, inject the validator and dialer through package variables, as `internal/k8s` tests do.
- [ ] **Step 4:** Run the same command. Expected: PASS. Fuzz `FuzzParseIndex` for 30 s.
- [ ] **Step 5:** Commit `feat(helm): version comparison and repo index sources`.

### Task 4: API: snapshots, tracking fields, source linking

**Files:**
- Modify: `backend/internal/helm/handler.go`, `types.go`, `handler_test.go`
- Modify: `backend/internal/server/routes.go`, `backend/cmd/kubecenter/main.go` (wire `Store`, `ArtifactHub` and the audit logger into `NewHandler`)

**Interfaces:**
- Consumes: Task 1 `Store`, Task 2 `ArtifactHub.Search`, Task 3 `ValidateRepoURL` and `RepoVersions`.
- Produces:
  - `ReleaseSummary.Tracking *TrackingView \`json:"tracking,omitempty"\`` with `TrackingView{ Source *SourceView; Status string; Latest string; UpdateAvailable bool; Comparable bool; CheckedAt *time.Time; LastSeen time.Time; Candidates []Candidate }`, where `SourceView{Kind, Ref, Method}`.
  - Routes:
    - `GET /helm/releases/{ns}/{name}/source` returns the link and candidates.
    - `PUT /helm/releases/{ns}/{name}/source` takes `{kind, ref}`. For a repo, the chart defaults to the release's chart. It returns the new `TrackingView`.
    - `DELETE /helm/releases/{ns}/{name}/source` unlinks.
    - `GET /helm/artifacthub/search?chart=` returns `[]AHPackage`, trimmed to `Ref`, `Repo.DisplayName`, `Repo.Verified`, `Version`.
    - `POST /helm/check`: admin only, calls `Checker.Trigger()` (Task 5), and returns 202. A second call within 60 s returns 429.

Behaviour:
- **Recording snapshots.** On a *fresh* list fetch (inside the cache loader, not on a cache hit) and on every detail read, upsert snapshots for what the user saw and prune that scope: the namespace, or the whole cluster for an all-namespaces list. Do it after the response data is ready, on a detached context with a 5 s timeout. A store error is logged and never fails the request.
- **Joining tracking.** After the list (cached or not) is built, attach each release's `Tracking` from one `Store.Tracking` call. `UpdateAvailable` comes from `Latest(rel.ChartVersion, [state.Latest])` (the stored latest version). A release with no row gets `Status:"pending"` (not checked yet).
- **Linking a source.** The handler first runs `GetRelease` as the user, so 403 and 404 pass through unchanged: you can only link a release you can read. A `repo` ref must pass `ValidateRepoURL` (400 on failure). An `artifacthub` ref must match `^[a-z0-9-]+/[a-z0-9-]+$` and pass `HasVersion`; it is not required to contain the deployed version, because a manual pick is the user's call. Store `Method: manual` and `LinkedBy: user.Username`. Audit-log the link and the unlink with action `helm_source_link` / `helm_source_unlink`, the resource `HelmRelease ns/name`, the cluster, and the ref. Linking also clears the check state, so the next check uses the new source. Trigger a check for that one key.

- [ ] **Step 1:** Write the tests:
  - `TestList_RecordsSnapshotsOnFreshFetchOnly`
  - `TestList_AttachesTracking` (a seeded link plus a check with latest `1.3.0` and deployed `1.2.0` gives `updateAvailable:true`)
  - `TestLinkSource_RequiresReadAccess` (403 from Secrets gives 403, and nothing is stored)
  - `TestLinkSource_RejectsPrivateRepoURL`
  - `TestLinkSource_AuditsAndClearsState`
  - `TestCheckNow_AdminOnlyAndRateLimited`
  - `TestList_NoStoreStillWorks` (nil store gives no `tracking` field)
- [ ] **Step 2:** Run `go test ./internal/helm/`. Expected: FAIL.
- [ ] **Step 3:** Implement and wire the routes and `main.go`.
- [ ] **Step 4:** Run `go vet ./... && go test ./...` and `bash scripts/check-cluster-routing.sh`. Expected: PASS and OK.
- [ ] **Step 5:** Commit `feat(helm): release tracking fields and source linking API`.

### Task 5: Checker and notifications

**Files:**
- Create: `backend/internal/helm/checker.go`, `checker_test.go`, `visibility.go`
- Modify: `backend/internal/notifications/types.go` (`SourceHelm Source = "helm"`, added to `Valid`), `store.go` and `handler.go` (a Helm feed clause mirroring Rubrik)
- Modify: `backend/internal/config/*.go` (`Helm.SecretsReaderNamespaces []string`), `helm/kubecenter/templates/backend-deployment.yaml` (env `KUBECENTER_HELM_SECRETSREADERNAMESPACES` from `rbac.secretsReaderNamespaces`, comma-joined), `cmd/kubecenter/main.go`

**Interfaces:**
- Consumes: Tasks 1–3.
- Produces:
  - `NewChecker(store *Store, ah *ArtifactHub, notif Notifier, sa kubernetes.Interface, readerNamespaces []string, logger *slog.Logger) *Checker`
  - `(*Checker) Start(ctx)` ticks every 6 h through `recoverutil.Tick`, starting 2 min after boot.
  - `(*Checker) Trigger()` (non-blocking, coalesced) and `(*Checker) TriggerOne(ReleaseKey)`.
  - `type Notifier interface{ Emit(context.Context, notifications.Notification) }`
  - `type HelmScope struct{ All bool; Namespaces []string }` on `FeedScope`, plus `HelmVisibility` with `SecretNamespaces(ctx, user, candidates []string) (allowed []string, admin bool, err error)`, implemented in `helm/visibility.go` with `AccessChecker.CanAccess(ctx, local, user, groups, "list", "secrets", ns)`.

**Check pass, per snapshot:**
1. **Refresh.** If the namespace is in `readerNamespaces`, refresh snapshots there first: run `ListReleases` with the service-account client on the local cluster only, then upsert and prune.
2. **Linking.** With no link, run `Match`:
   - a clear winner is saved with `matched`;
   - candidates give `ambiguous` (stored);
   - none gives `none`;
   - `ErrUnreachable` gives `unreachable`.
   In every one of these cases there is no notification.
3. **Versions.** With a link, get the versions (`Package().Versions` or `RepoVersions`). Fetch each distinct source once per pass. Then `Latest(snapshot.ChartVersion, versions)`:
   - On a fetch error, set `unreachable` or `error`. **Keep `Latest` and `LastNotified`.**
   - `newer && latest != LastNotified` emits one notification, then saves `LastNotified = latest`:
     - Source `helm`, severity `info`;
     - title `"<release>: chart <chart> <latest> available"`;
     - message `"Deployed <chartVersion>. Source: <ref>."`;
     - `ResourceKind:"HelmRelease"`, `ResourceNS`, `ResourceName`, `ClusterID`, and `ResourceUID = "<chart>@<latest>"`, so dedup is per version.
   - Not newer leaves `LastNotified` as is, so going back to an old version never re-alerts. A later, newer version alerts once.

**Feed visibility (spec: release-list audience):**
- An admin sees every `helm` row.
- Anyone else sees local-cluster `helm` rows in namespaces where they can list Secrets. Candidates come from `SELECT DISTINCT resource_ns ... WHERE source='helm'`.
- Remote rows are admin-only.
- A provider error hides `helm` rows: fail closed, as Rubrik does.

- [ ] **Step 1:** Write the tests:
  - `TestChecker_NotifiesOncePerVersion` (two passes give one emit; after `1.4.0` appears, one more)
  - `TestChecker_CLIUpgradeNoRepeat` (Review Focus 4: the snapshot moves to `1.3.0` after the `1.3.0` alert, and nothing more is sent)
  - `TestChecker_UnreachableKeepsState` (Review Focus 3)
  - `TestChecker_AmbiguousNoAlert`
  - `TestChecker_UnparseableNoAlert`
  - `TestChecker_FetchesEachSourceOnce`
  - `TestChecker_ReaderNamespacesRefreshUsesServiceAccountOnlyThere`
  - In `internal/notifications`: `TestFeed_HelmRowsBySecretAccess` (a non-admin sees `a` but not `b`, and no remote row), plus a `TestSourceValid_Helm` rule-editor check
- [ ] **Step 2:** Run `go test ./internal/helm/ ./internal/notifications/`. Expected: FAIL.
- [ ] **Step 3:** Implement and wire it in `main.go`: the checker starts only when PostgreSQL is configured, and the `HelmVisibility` provider is set on the notifications handler. Run `helm template` to confirm the env var renders.
- [ ] **Step 4:** Run `go vet ./... && go test ./...`, `make helm-lint`, and fuzz for 30 s per new target. Expected: PASS.
- [ ] **Step 5:** Commit `feat(helm): background version checker and helm notifications`.

### Task 6: Frontend

**Files:**
- Modify: `frontend/lib/helm-types.ts`, `frontend/src/islands/HelmReleases.tsx`, `frontend/src/islands/HelmReleaseDetail.tsx`, `frontend/lib/notif-center-types.ts` (`"helm"` source, label "Helm"), `frontend/lib/notif-action.ts` (a `helm` row links to `helmReleaseHref`)
- Create: `frontend/src/islands/HelmSourcePicker.tsx`, `HelmSourcePicker_test.tsx`, plus tests in `HelmReleases_test.tsx`

**Interfaces:**
- Consumes: the Task 4 wire shape (`tracking`).

UI (Liquid Glass, existing components):
- **List: a "Latest" column.**
  - `latest` with an "Update" pill (`var(--accent)`) when `updateAvailable`.
  - "Pick source" when `ambiguous`, and "No source" when `none`. Each links to the detail page's Source section.
  - "Can't compare" when `comparable` is false.
  - "Checking…" when `pending`.
  - "Artifact Hub unreachable" when `unreachable` (`var(--warning)` text).
- **Admins get a "Check now" button**, which calls `POST /v1/helm/check` and toasts "Version check started".
- **Detail: a "Source" section.**
  - It shows the source (kind, ref, how linked: "matched automatically" or "set by <user>"), the latest version, when it was last checked, and when the release was last seen.
  - Buttons "Change source" and "Unlink". Unlink uses `ConfirmDialog`, not type-to-confirm, because it isn't destructive.
- **`HelmSourcePicker` modal**, with three ways to set a source:
  - the stored candidates as radio rows (verified badge);
  - an Artifact Hub search box (debounced 400 ms, calls `/v1/helm/artifacthub/search?chart=`, prefilled with the chart name);
  - a "Repository URL" text field.
  - Save calls `PUT .../source`. It sends `X-Cluster-ID` from the page's cluster, as other calls do through `lib/api.ts`.

- [ ] **Step 1:** Write the tests:
  - `HelmReleases_test`: `"shows Update when a newer version exists"` and `"shows Pick source for an ambiguous match"`.
  - `HelmSourcePicker_test`: `"saving a candidate PUTs kind artifacthub with its ref"` and `"a repository URL PUTs kind repo"`.
- [ ] **Step 2:** Run `cd frontend && bun test src/islands/Helm`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run `bun run check && bun test && bun run build`. Expected: PASS, except the known `ws-proxy` idle-reap test if PR #883 hasn't landed.
- [ ] **Step 5:** Commit `feat(helm): show latest versions and link chart sources`.
