# Helm Phase 3: Upgrade and Rollback Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** From a release's detail page, an operator can upgrade a Helm release to any version its linked source offers, or roll it back to an earlier revision. Each starts from a review of the values and rendered-manifest diffs, runs as the signed-in user, is audited, and the page shows the outcome.

**Architecture:** Writes go through the Helm v4 SDK (`helm.sh/helm/v4@v4.3.3`, already in `go.mod`), configured from an impersonating `rest.Config` for the request's cluster. Helm's storage driver decodes release Secrets without bounds, so before any SDK call on a release, Phase 1's bounded decoder reads every revision (`GetRelease`) and the call is refused if any revision is unreadable. Previews then read releases through the SDK's own `Get`. The new chart comes from the release's linked source: Artifact Hub `content_url`, or the repository index entry's `urls`. It is downloaded through the same SSRF-safe client as the index. The server answers within its 60 s write timeout, so apply returns 202 and runs the SDK call in a `recoverutil` goroutine. The page polls the existing release detail until the new revision settles.

**Tech Stack:** Go 1.27, chi, Helm v4 SDK (`pkg/action`, `pkg/chart/loader`), `github.com/pmezard/go-difflib` (already in `go.sum`, promoted to direct; 2018 release, outside the cooldown). React 19 islands, the existing `YamlEditor`, and the step-up flow in `lib/api.ts`.

**Spec:** `docs/superpowers/specs/2026-12-20-helm-releases-design.md` (sections Upgrade, Rollback, GitOps-managed releases, Permissions and audit, Proposed, Settled after builder check)

## Global Constraints

- Every Kubernetes call a user triggers runs as that user (impersonation) through the cluster the request names (`X-Cluster-ID`), local or remote. Never the service account.
- Values preview and apply for upgrade and rollback require step-up (`s.requireStepUp`, 428 `step_up_required` without a grant).
- Audit actions (snake_case, in `internal/audit/logger.go`): `helm_values_reveal` (each preview), `helm_upgrade`, `helm_rollback`. Write actions are audited at start and again with the outcome.
- Values semantics: the new chart's defaults with the user's overrides on top (`ResetValues: true`, with the reviewed overrides passed as values). Never `ReuseValues`.
- `ServerSideApply: "auto"`: a release keeps the apply method it already uses.
- Read-only releases cannot be upgraded or rolled back. The API answers 409 `release_read_only`, and the UI hides the buttons. A release is read-only when Flux or Argo CD manages it, or when it is k8sCenter's own release (local cluster only).
- Secret objects in any rendered manifest that is sent to a client have every `data` and `stringData` value replaced by `(masked, sha256:<first 8 hex>)`. A changed secret therefore shows as changed without being revealed.
- Size bounds: chart archive ≤ 20 MiB compressed and ≤ 100 MiB decompressed. Values YAML in a request ≤ 1 MiB, passed through `k8syaml.CheckSecurity`. Each diff sent ≤ 1 MiB, with a `…Truncated: true` flag when cut. Changelog text ≤ 8 KiB.
- Before any SDK call on a release (preview or apply), `GetRelease` must have read it with `UnreadableRevisions == 0`; otherwise 422 `release_unreadable` and no SDK call.
- No new third-party dependency beyond promoting `go-difflib`. No default-off flag. Goroutines outside chi wrap their work in `recoverutil`.
- Errors from the SDK or the cluster are logged in full and answered with fixed user-facing text, never raw.
- Repo-wide checks before done: `cd backend && go vet ./... && go test ./...` (with `KUBECENTER_TEST_DATABASE_URL`), `cd frontend && bun run check && bun test`.

## Review Focus

1. **The release changed between preview and apply** (a CLI upgrade, another user): apply answers 409 `release_changed` and nothing runs. Test in Task 4.
2. **Another operation is still running** (latest status `pending-install`, `pending-upgrade` or `pending-rollback`): apply answers 409 `release_busy`. Test in Task 4.
3. **Values YAML that is not a mapping, is over 1 MiB, or is an alias bomb**: 400, and nothing is previewed or applied. Test in Task 4.
4. **A Secret in the rendered manifest**: its values never reach the client. A changed value shows a different digest. Test in Task 2.
5. **A source serves a chart whose name or version is not the one asked for, or an oversized or OCI chart**: 422 with a fixed message, and nothing is applied. Test in Task 3.

---

### Task 1: Impersonating REST config and the Helm action configuration

**Files:**
- Modify: `backend/internal/k8s/cluster_router.go` (new exported method)
- Create: `backend/internal/helm/sdk.go`
- Test: `backend/internal/k8s/cluster_router_restconfig_test.go`, `backend/internal/helm/sdk_test.go`

**Interfaces:**
- Produces: `func (cr *ClusterRouter) RESTConfigForCluster(ctx context.Context, clusterID, username string, groups []string) (*rest.Config, error)`. Local returns a copy of `localFactory.BaseConfig()` with `Impersonate{UserName, Groups}`. Remote returns a copy of `remoteConfig(...)`. Its fail-closed rules match `ClientForCluster`. Do **not** add it to `k8s.ClusterClients`, which ~13 test fakes implement.
- Produces in `helm`: `type RESTConfigs interface { RESTConfigForCluster(ctx context.Context, clusterID, username string, groups []string) (*rest.Config, error) }`; `func (h *Handler) SetRESTConfigs(r RESTConfigs)`; `func newActionConfig(cfg *rest.Config, namespace string, logger *slog.Logger) (*action.Configuration, error)`, which calls `action.NewConfiguration()` then `Init(newRESTGetter(cfg, namespace), namespace, "secret")` and sets the logger.
- Produces: `type restGetter struct` implementing `genericclioptions.RESTClientGetter` over a fixed `*rest.Config`. Methods: `ToRESTConfig` (a copy), `ToDiscoveryClient` (memory-cached), `ToRESTMapper` (deferred discovery mapper), and `ToRawKubeConfigLoader`, whose `Namespace()` returns the namespace.

- [ ] **Step 1: Write the failing tests**
  - `TestRESTConfigForCluster_LocalImpersonates`: build a router with a local factory, call `RESTConfigForCluster(ctx, "local", "alice", []string{"devs"})`, and assert `Impersonate.UserName == "alice"` and `Groups == ["devs"]`. Mutating the returned config must not change `BaseConfig()`.
  - `TestRESTConfigForCluster_RemoteWithoutStoreFailsClosed`: with no cluster store, `"remote-1"` returns an error and a nil config.
  - `TestRESTGetter_KeepsImpersonationAndNamespace`: `newRESTGetter(cfg, "team-a")`. `ToRESTConfig().Impersonate` equals cfg's. `ToRawKubeConfigLoader().Namespace()` returns `"team-a"`, with no error.
- [ ] **Step 2: Run and see them fail.** `cd backend && go test ./internal/k8s/ -run RESTConfigForCluster && go test ./internal/helm/ -run RESTGetter`. Expected: build failure (undefined).
- [ ] **Step 3: Implement** the method, `restGetter`, `newActionConfig` and `SetRESTConfigs`. Wire `helmHandler.SetRESTConfigs(clusterRouter)` in `cmd/kubecenter/main.go` next to `SetChecker`.
- [ ] **Step 4: Run and see them pass.** Then run `bash scripts/check-cluster-routing.sh`. Expected: PASS, and the script reports nothing new.
- [ ] **Step 5: Commit** `feat(helm): impersonating REST config for the Helm SDK`

### Task 2: Manifest masking, diffs and read-only detection

**Files:**
- Modify: `backend/internal/helm/releases.go`, `backend/internal/helm/types.go` (update the package comment: the read path still returns no values or manifests; the step-up preview handlers in `upgrade.go`/`rollback.go` are the only place they leave the backend, Secret data masked)
- Create: `backend/internal/helm/manifest.go`
- Modify: `backend/internal/config/config.go` (`HelmConfig.SelfReleaseName`, `SelfReleaseNamespace`, with koanf keys `selfreleasename` and `selfreleasenamespace`), `helm/kubecenter/templates/deployment-backend.yaml` (env `KUBECENTER_HELM_SELFRELEASENAME={{ .Release.Name }}`, `KUBECENTER_HELM_SELFRELEASENAMESPACE={{ .Release.Namespace }}`)
- Test: `backend/internal/helm/manifest_test.go`, `backend/internal/helm/releases_test.go`

**Interfaces:**
- Produces: `func maskSecrets(manifest string) string`. In every document with `kind: Secret`, it replaces each `data` and `stringData` value with `(masked, sha256:<8 hex of the original value>)` and keeps document order. A document that fails to parse is replaced by `# document <n> could not be parsed`.
- Produces: `func unifiedDiff(from, to, fromName, toName string) (diff string, truncated bool)`. It uses `difflib.UnifiedDiff` with 3 context lines and caps the output at `maxDiffBytes = 1 << 20`.
- Produces on `ReleaseDetail`: `ManagedBy *ManagedBy` (`json:"managedBy,omitempty"`) with `type ManagedBy struct { Tool string json:"tool"; Namespace string json:"namespace,omitempty"; Name string json:"name,omitempty" }`. Tool is one of `"flux"`, `"argocd"` or `"k8scenter"`. Also `UnreadableRevisions int json:"-"`, a count of history entries `readRelease` could not decode.
- Detection, inside the existing manifest pass (`manifestObject` gains `metadata.labels` and `metadata.annotations`), takes the first object that matches:
  - Flux: label `helm.toolkit.fluxcd.io/name`. The name comes from that label and the namespace from `helm.toolkit.fluxcd.io/namespace`.
  - Argo CD: annotation `argocd.argoproj.io/tracking-id`, where the app is the text before the first `:`, and an `ns_app` form splits into namespace and name. Otherwise the label `argocd.argoproj.io/instance`, with the name only.
  - k8sCenter is decided in the handler (Task 4): a local cluster, plus the configured self name and namespace.

- [ ] **Step 1: Write the failing tests**
  - `TestMaskSecrets_HidesValuesShowsChange`: two manifests whose Secret `password` differs (`a` vs `b`). Neither masked output contains `a` or `b` as a value. The two digests differ. A ConfigMap's data is untouched.
  - `TestMaskSecrets_UnparsableDocument`: the output holds the placeholder line and not the original text.
  - `TestUnifiedDiff_Truncates`: inputs whose diff exceeds 1 MiB give `truncated == true` and `len(diff) <= 1<<20`.
  - `TestGetRelease_ManagedBy`: three cases. Flux labels give `{flux, <ns>, <name>}`. A tracking-id of `apps_web:apps/Deployment:a/web` gives `{argocd, apps, web}`. No labels gives nil.
  - `TestGetRelease_CountsUnreadableRevisions`: one oversized revision gives `UnreadableRevisions == 1`.
- [ ] **Step 2: Run and see them fail.** `go test ./internal/helm/ -run 'MaskSecrets|UnifiedDiff|ManagedBy|Unreadable'`
- [ ] **Step 3: Implement.** Promote `go-difflib` to a direct requirement with `go get github.com/pmezard/go-difflib@v1.0.1-0.20181226105442-5d4384ee4fb2`. Add a fuzz target `FuzzMaskSecrets` to `manifest_test.go` (Oracle A no-panic, Oracle D: no input byte sequence placed as a Secret `data` value appears in the output) plus its `fuzz.yml` row.
- [ ] **Step 4: Run and see them pass**, with `make helm-lint` for the chart change.
- [ ] **Step 5: Commit** `feat(helm): secret-masked manifest diffs and managed-by detection`

### Task 3: Fetching a chart from the linked source

**Files:**
- Modify: `backend/internal/helm/artifacthub.go` (`content_url` into `AHPackage.ContentURL`, read by `packageVersion`), `backend/internal/helm/repoindex.go`
- Create: `backend/internal/helm/chartfetch.go`
- Test: `backend/internal/helm/chartfetch_test.go`, plus `repoindex_fuzz_test.go` for a new fuzz target

**Interfaces:**
- Produces: `func RepoChartURL(ctx context.Context, repoURL, chart, version string) (string, error)`. It runs the same fetch and streaming parser as `RepoVersions`, with a sink that, for `entries[chart][]` with `sameVersion(version)`, captures the entry's first `urls` item. Relative URLs resolve against `repoURL + "/"`. It returns `errChartNotInSource` when the entry is missing or lists no URL.
- Produces: `func (a *ArtifactHub) ChartURL(ctx context.Context, ref, version string) (string, error)`, which returns `ContentURL`, or `errChartNotInSource` when it is empty.
- Produces: `func FetchChart(ctx context.Context, chartURL, wantName, wantVersion string) (chart.Charter, error)`. An `oci://` URL returns `ErrOCIUnsupported`. Otherwise it applies `validateURL`, `dialContext`, re-checked redirects (≤ 5) and no proxy, the same client shape as `RepoVersions`. The body is capped at `maxChartBytes = 20 << 20`. It loads with `archive.LoadArchiveFilesWithBudget` (budget `maxChartDecompressed = 100 << 20`) then `loader.LoadFiles`. It checks the chart metadata name equals `wantName` and the version `sameVersion(wantVersion)`; otherwise it returns `errChartMismatch`.
- Produces: `func (h *Handler) chartFor(ctx context.Context, link *Link, version string) (chart.Charter, error)`, which dispatches on `link.Kind`.
- Errors exported for the handler's 422 mapping: `ErrOCIUnsupported`, `errChartNotInSource`, `errChartMismatch`, `errChartTooLarge`.

- [ ] **Step 1: Write the failing tests** (httptest servers, using `allowLoopback` as `repoindex_test.go` does)
  - `TestRepoChartURL_RelativeAndAbsolute`: an index with `nginx 1.3.0 urls: [charts/nginx-1.3.0.tgz]` resolves to `<srv>/charts/nginx-1.3.0.tgz`, and an absolute URL is returned as is. A missing version gives `errChartNotInSource`.
  - `TestFetchChart_LoadsAndChecks`: a served `.tgz` built in the test (`chartutil`/`archive` writer from Helm, or a hand-built tar.gz with `Chart.yaml`) for `nginx 1.3.0` loads. Asking for `1.4.0` gives `errChartMismatch`. Asking for name `redis` gives `errChartMismatch`.
  - `TestFetchChart_Bounds`: a 21 MiB body gives `errChartTooLarge`. An `oci://` URL gives `ErrOCIUnsupported`. A private address (with loopback not allowed) gives an `ErrRepoURLNotAllowed`-wrapped error.
  - `TestArtifactHubChartURL`: a fake package-version body with `content_url` is returned. An empty one gives `errChartNotInSource`.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** Add `FuzzRepoChartURL` (Oracle A no-panic; Oracle B: the returned URL is either "" or one of the `urls` items in the input, or that item resolved against the base) plus its `fuzz.yml` row.
- [ ] **Step 4: Run and see them pass**, including `go test ./internal/helm/ -run Fuzz`.
- [ ] **Step 5: Commit** `feat(helm): fetch the target chart from the linked source`

### Task 4: Upgrade API: versions, preview, apply

**Files:**
- Create: `backend/internal/helm/upgrade.go`, `backend/internal/helm/guards.go`
- Modify: `backend/internal/helm/handler.go` (an `isSelf` helper and config injection through `NewHandler` options or a setter `SetSelfRelease(name, namespace string)`), `backend/internal/audit/logger.go`, `backend/internal/server/routes.go`, `backend/internal/server/handle_capabilities.go` (+ its test), `README.md` (remote support table)
- Test: `backend/internal/helm/upgrade_test.go`

**Interfaces:**
- Consumes: Task 1 `newActionConfig` and `RESTConfigs`. Task 2 `maskSecrets`, `unifiedDiff`, `ManagedBy` and `UnreadableRevisions`. Task 3 `chartFor`.
- Produces (guards.go, used by Task 5):
  - `func (h *Handler) writeGuard(w http.ResponseWriter, r *http.Request, d *ReleaseDetail, clusterID string, expectRevision int) bool`. It answers, in order:
    - 409 `release_read_only` when `d.ManagedBy != nil` or the release is self;
    - 409 `release_changed` when `d.Revision != expectRevision`;
    - 409 `release_busy` when `d.Status` starts with `pending-`;
    - 422 `release_unreadable` when `d.UnreadableRevisions > 0`.
  - `func previewGuard(w http.ResponseWriter, d *ReleaseDetail) bool`: only the `release_unreadable` check, which every preview runs before any SDK call.
  - `func valuesYAML(ch chart.Charter, overrides map[string]any) string`: `util.CoalesceValues` (`helm.sh/helm/v4/pkg/chart/common/util`) of the chart and overrides, marshalled as YAML. These are the effective values a diff compares.
  - The handler sets `ManagedBy{Tool:"k8scenter"}` on `GET /releases/{ns}/{name}` for the self release, so the UI sees it too.
  - `func parseValues(raw string) (map[string]any, error)`: ≤ 1 MiB, `k8syaml.CheckSecurity`, must decode to a mapping (empty means `{}`). Errors are 400 `invalid_values`.
  - `func (h *Handler) runAsync(user *auth.User, clusterID string, action audit.Action, d *ReleaseDetail, detail string, fn func(ctx context.Context) error)`. It audits the start, runs `fn` under `recoverutil.Go` with `context.WithoutCancel` and a 10 min timeout, and audits the outcome with the error text logged (not returned).
- Produces (types): `UpgradeVersions{Deployed string; Versions []string}`; `UpgradePreviewRequest{Version string; Values *string}` (a nil `Values` means the current user values); `UpgradePreview{FromVersion, ToVersion string; Revision int; Values string; ValuesDiff string; ValuesDiffTruncated bool; ManifestDiff string; ManifestDiffTruncated bool; Changelog string; Home string}`; `UpgradeRequest{Version, Values string; ExpectRevision int}`; `WriteAccepted{Revision int}` (the revision being replaced, for the client to poll past).
- Routes (all on the existing `rel` group, POSTs wrapped in `s.requireStepUp`):
  - `GET /helm/releases/{ns}/{name}/versions` (no step-up, no values)
  - `POST /helm/releases/{ns}/{name}/upgrade/preview`
  - `POST /helm/releases/{ns}/{name}/upgrade`
- Behaviour:
  - **versions** needs a linked source (409 `no_source` otherwise). It lists the source's versions newest first, by the same prerelease rule as `Latest`.
  - **preview** runs `GetRelease` and `previewGuard`, reads the current release with `action.NewGet(cfg).Run(name)`, and fetches the chart for `Version`.
    - It runs `action.NewUpgrade` with `DryRunStrategy: action.DryRunServer`, `ResetValues: true`, `ServerSideApply: "auto"`, and the request values (or the current release's `Config`).
    - `ValuesDiff` is `unifiedDiff(valuesYAML(current chart, current Config), valuesYAML(new chart, overrides))`. `ManifestDiff` diffs the masked current manifest against the masked dry-run manifest.
    - `Values` is the YAML of the overrides used. `Changelog` is the chart annotation `artifacthub.io/changes` (≤ 8 KiB). `Home` comes from the chart metadata.
    - It audits `helm_values_reveal`.
  - **apply** runs `writeGuard` and `parseValues`, then fetches the chart synchronously, so source errors still return 422 before the 202.
    - It answers 202 `WriteAccepted`, then in `runAsync` runs `action.NewUpgrade` with `WaitStrategy: kube.StatusWatcherStrategy`, `Timeout: 5*time.Minute`, `ResetValues: true`, `ServerSideApply: "auto"` and `MaxHistory: 10`.
    - It audits `helm_upgrade`.
- Error mapping: Task 3 errors give 422, each with a fixed message ("OCI charts are not supported yet", "The source does not offer this version", "The source served a different chart than requested", "The chart is too large"). `ErrUnreachable` gives 502 "Chart source unreachable". A missing release gives 404. Other SDK errors give 500 "Upgrade preview failed" and are logged.
- Capabilities: add `helm.upgrade` ("Upgrade Helm releases") and `helm.rollback` ("Roll back Helm releases"), both supported locally and remotely. Update the capabilities test and the README table row by row.

- [ ] **Step 1: Write the failing tests.** These are handler-level. The SDK calls sit behind `type releaseOps interface { current(ctx, …, revision int) (*release.Release, error); dryRunUpgrade(ctx, …) (*release.Release, error); upgrade(ctx, …) error; rollback(ctx, …) error }` on the handler (revision 0 = latest), so the tests swap a fake; the guards, parsing, masking and diffing are tested for real. The release list and detail still come from the existing fake clientset with Secrets written by Helm's real encoder.
  - `TestUpgradeApply_ReleaseChanged`: `ExpectRevision: 1` against a release at revision 2 gives 409 `release_changed`, and the fake upgrader is never called.
  - `TestUpgradeApply_Busy`: latest status `pending-upgrade` gives 409 `release_busy`.
  - `TestUpgradePreview_UnreadableRefusedBeforeSDK`: a release with one oversized revision gives 422 `release_unreadable`, and the fake `releaseOps` records no call.
  - `TestUpgradeApply_ReadOnly`: a Flux-managed release gives 409 `release_read_only`. The self release (configured name and namespace, local cluster) gives 409. The same name on a remote cluster is **not** self.
  - `TestUpgrade_ValuesRejected`: `"- a\n- b"` (not a mapping), a 1 MiB + 1 byte string, and an alias-bomb document each give 400 `invalid_values`, on both preview and apply.
  - `TestUpgradePreview_MasksAndAudits`: the fake upgrader returns a manifest holding a Secret with `password: c2VjcmV0`. The response never contains `c2VjcmV0`. One `helm_values_reveal` audit entry is recorded.
  - `TestUpgradeApply_AcceptedThenAudited`: 202 with `{revision: 2}`. Once the fake upgrader returns, two `helm_upgrade` entries are recorded: start, then outcome success. A failing upgrader gives an outcome of failure, with no SDK text in any response.
  - `TestUpgradeSourceErrors`: each Task 3 error maps to 422 with its fixed message. `ErrUnreachable` gives 502.
  - `TestVersions_NoSource`: an unlinked release gives 409 `no_source`.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.** The real `releaseOps` wraps `newActionConfig(h.restConfigs.RESTConfigForCluster(...))`. Add the routes and audit actions, and wire the self-release config in `main.go`.
- [ ] **Step 4: Run and see them pass.** Also run `go vet ./...`, `bash scripts/check-cluster-routing.sh`, and `go test ./internal/server/ -run Capabilit`.
- [ ] **Step 5: Commit** `feat(helm): upgrade preview and apply`

### Task 5: Rollback API: preview and apply

**Files:**
- Create: `backend/internal/helm/rollback.go`
- Modify: `backend/internal/server/routes.go`
- Test: `backend/internal/helm/rollback_test.go`

**Interfaces:**
- Consumes: Task 4 `writeGuard`, `previewGuard`, `runAsync`, `valuesYAML`, `releaseOps`, and the Task 2 masking and diff helpers.
- Produces: `RollbackPreviewRequest{Revision int}`; `RollbackPreview{FromRevision, ToRevision int; FromVersion, ToVersion string; ValuesDiff string; ValuesDiffTruncated bool; ManifestDiff string; ManifestDiffTruncated bool}`; `RollbackRequest{Revision, ExpectRevision int}`.
- Routes (step-up): `POST /helm/releases/{ns}/{name}/rollback/preview` and `POST /helm/releases/{ns}/{name}/rollback`.
- Behaviour:
  - **preview** runs `GetRelease` and `previewGuard`, reads the current and target revisions with `releaseOps.current`, and diffs `valuesYAML(chart, Config)` of each and their masked manifests. It audits `helm_values_reveal`.
  - `Revision` below 1 or not below the current revision gives 400 `invalid_revision`; one missing from the history gives 404 `revision_not_found`.
  - **apply** runs `writeGuard` and the same revision checks, answers 202, and runs `action.NewRollback` with `Version`, `WaitStrategy: kube.StatusWatcherStrategy`, `Timeout: 5*time.Minute`, `ServerSideApply: "auto"` and `MaxHistory: 10` through `releaseOps.rollback`. It audits `helm_rollback`.

- [ ] **Step 1: Write the failing tests**
  - `TestRollbackPreview_DiffsRevisions`: the fake `releaseOps` returns revisions 1 and 2 with different values and a Secret. The values diff shows the change. The manifest diff holds no Secret value. One audit entry is recorded.
  - `TestRollbackPreview_BadRevision`: `0` and the current revision give 400 `invalid_revision`; a revision missing from the history gives 404 `revision_not_found`.
  - `TestRollbackApply_GuardsAndAccepts`: the four `writeGuard` cases return their codes. A clean request gives 202 and two `helm_rollback` audit entries.
- [ ] **Step 2: Run and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit** `feat(helm): rollback preview and apply`

### Task 6: Frontend: review screens, progress and read-only state

**Files:**
- Create: `frontend/src/components/UnifiedDiff.tsx`, `frontend/src/islands/HelmUpgradeReview.tsx`, `frontend/src/islands/HelmRollbackReview.tsx`
- Modify: `frontend/lib/helm-types.ts`, `frontend/src/islands/HelmReleaseDetail.tsx`
- Test: `frontend/src/components/UnifiedDiff_test.tsx`, `frontend/src/islands/HelmUpgradeReview_test.tsx`, `frontend/src/islands/HelmRollbackReview_test.tsx`, `frontend/src/islands/HelmReleaseDetail_test.tsx`

**Interfaces:**
- Consumes: the Task 4 and 5 routes and JSON shapes (camelCase, mirrored in `helm-types.ts` as `HelmUpgradePreview`, `HelmRollbackPreview`, `HelmManagedBy`, `HelmWriteAccepted`, `HelmUpgradeVersions`).
- `UnifiedDiff({ diff, truncated }: { diff: string; truncated: boolean })`: a `<pre>` with one element per line. Lines starting `+` use `text-success`, `-` use `text-danger` (exclude `+++`/`---` headers), and `@@` uses `text-text-muted`. Empty `diff` shows "No changes". `truncated` adds "Diff cut at 1 MiB" below. Tailwind theme tokens only.
- `HelmUpgradeReview` props `{namespace, name, revision, currentVersion, onClose, onStarted}`:
  - It loads `/versions` (select, newest first, default newest), then posts `/upgrade/preview` (step-up is handled by `lib/api.ts`).
  - It shows a `YamlEditor` prefilled with `preview.values`, a "Preview again" button that re-posts with the edited values, and the changelog as plain text with a Home link (`rel="noopener noreferrer"`).
  - It shows two `UnifiedDiff`s headed "Values" and "Rendered manifests". Secret values are masked in the manifest diff: say so in one line.
  - Confirm is "Upgrade to <version>", disabled while the values were edited after the last preview. It posts `/upgrade` with `{version, values, expectRevision: revision}`, then calls `onStarted`.
- `HelmRollbackReview` props `{namespace, name, revision, target, onClose, onStarted}` has the same shape: no editor, Confirm reads "Roll back to revision <target>".
- `HelmReleaseDetail`:
  - It shows an "Upgrade" button when a source is linked and `managedBy` is absent, and "Roll back" on each history row with `revision < current`. Both are hidden when `managedBy` is set.
  - In that case a notice shows instead. Flux and Argo CD: "Managed by <Flux|Argo CD>; change it there." with a link to `/gitops/applications` (and to `/gitops/applications/<encodeURIComponent(tool:ns:name)>` when both are known). k8sCenter: "This is k8sCenter's own release; upgrade it with Helm or your GitOps tool."
  - After `onStarted`, it polls the detail every 3 s, for at most 10 min, until `revision > startedFrom` and the status no longer starts with `pending-`. It shows "Upgrading…" or "Rolling back…", then "Upgraded to <version>" or "Upgrade failed: <latest history description>".
  - 409 codes from the server show their message and refresh the detail.
- Every new island follows the render-purity guard (no browser reads in render).

- [ ] **Step 1: Write the failing tests**
  - `UnifiedDiff`: `+a` and `-b` lines get their classes, headers do not, and an empty diff reads "No changes".
  - `HelmUpgradeReview`: it posts the preview with the newest version. Editing values disables Confirm until "Preview again". Confirm posts `{version, values, expectRevision}`. A 409 `release_changed` shows its message.
  - `HelmRollbackReview`: Confirm posts `{revision: target, expectRevision}`.
  - `HelmReleaseDetail`:
    - a release with `managedBy.tool === "flux"` shows the notice and no Upgrade or Roll back buttons;
    - after a 202 it polls until the revision advances, then shows "Upgraded to 1.3.0";
    - with a failed final status it shows "Upgrade failed: " plus the description.
- [ ] **Step 2: Run and see them fail.** `cd frontend && bun test src/islands/HelmUpgradeReview_test.tsx src/islands/HelmRollbackReview_test.tsx src/islands/HelmReleaseDetail_test.tsx src/components/UnifiedDiff_test.tsx`
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run and see them pass**, then `bun run check` and `bun test` (one known failure, the ws-proxy idle reap, fixed by #883).
- [ ] **Step 5: Commit** `feat(helm): upgrade and rollback review in the release page`
