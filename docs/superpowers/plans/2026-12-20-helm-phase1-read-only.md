# Helm Releases — Phase 1 (read-only list + detail) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a "Helm" item to the sidebar. It shows every Helm release (made by Helm 3 or Helm 4) the signed-in user can see, on the local or a remote cluster, plus a detail page with history and the resources each release created.

**Architecture:** A new `backend/internal/helm` package reads releases through Helm v4's own Secrets storage driver (`helm.sh/helm/v4/pkg/storage/driver`). It runs over a typed client that impersonates the user, obtained from `ClusterRouter.ClientForCluster`, so RBAC and multi-cluster behave like every other feature. The all-namespaces list is cached 30 s per (cluster, identity) with the existing `remotecache`. The frontend adds two Astro pages and two React islands modelled on the GitOps pages.

**Tech Stack:** Go 1.27.5, `helm.sh/helm/v4` v4.3.3, client-go v0.37.4, chi; Bun + Astro 7 + React 19 islands, Tailwind v4.

**Spec:** `docs/superpowers/specs/2026-12-20-helm-releases-design.md`

This is the first of four phase plans from the spec's suggested phasing. Each gets its own plan once the previous one ships:

1. Read-only list + detail (this plan).
2. Release snapshots + chart-source linking (Artifact Hub, admin repos) + version checker + notifications.
3. Upgrade + rollback, including values/manifest reveal behind step-up, GitOps read-only detection and the self-release guard.
4. Install + uninstall + Settings › Helm repositories.

## Global Constraints

- Dependency: `helm.sh/helm/v4` **v4.3.3** exactly (published 2026-12-06; satisfies the 7-day cooldown). Do not let `go get` raise `k8s.io/*` above the repo's v0.37.4 or Go above 1.27.5. If it tries to, stop and report.
- All cluster reads go through `ClusterClients.ClientForCluster` as the request user. Never call `LocalFactory()` or a service-account client from this handler (`scripts/check-cluster-routing.sh` enforces this).
- **No release values, rendered manifest text, NOTES.txt or hook bodies leave the backend in Phase 1.** Helm stores Secret data and passwords in all of these; revealing them is Phase 3 behind step-up. Only metadata and the resource list (apiVersion/kind/namespace/name) are returned.
- Every goroutine outside request handling uses `internal/recoverutil`. Phase 1 adds none.
- Response envelope `{data, metadata}` via `httputil.WriteData` / `httputil.WriteError`. JSON keys are camelCase.
- Frontend: Tailwind utilities with `var(--…)` theme tokens only. No `IS_BROWSER`/`typeof window` in render (`check-no-render-is-browser`); gate on `useIsClient()`. All API calls go through `lib/api.ts`.
- Verification before the final commit (CLAUDE.md rule 4): `cd backend && go vet ./... && go test ./...` and `cd frontend && bun run check && bun test`.
- Run GitNexus `impact` before editing any existing symbol, and `detect_changes` before each commit (CLAUDE.md). Rebuild the stale index first: `node .gitnexus/run.cjs analyze --index-only`.

## Review Focus

1. **A user who can read Secrets in some namespaces but not cluster-wide.** The all-namespaces list is Forbidden. Expect a 403 the UI explains ("pick a namespace"), and a working list once a namespace is selected. *Test:* Task 2 `TestListForbiddenAllNamespaces_ThenNamespaced`.
2. **A release uninstalled with `--keep-history`.** Its Secrets remain with status `uninstalled`. Expect it absent from the list, like `helm list`. *Test:* Task 1 `TestListReleases_HidesUninstalled`.
3. **Secret data leaking through the API.** A release whose values contain a password and whose manifest contains a `kind: Secret` with data. Expect neither string anywhere in list or detail JSON. *Test:* Task 1 `TestGetRelease_NoValuesOrManifestText`.
4. **A manifest that won't parse** (a chart with odd YAML, or a hand-edited release). Expect the detail page to still load with metadata and history, and the resource list replaced by a message. *Test:* Task 1 `TestGetRelease_BadManifest`, plus the fuzz target.
5. **A remote cluster that is unreachable.** Expect the same remote-error answer other features give, never local data. *Test:* Task 2 `TestRemoteTargetError`.

---

### Task 1: `internal/helm` release reading

**Files:**
- Modify: `backend/go.mod`, `backend/go.sum` (add `helm.sh/helm/v4 v4.3.3`)
- Create: `backend/internal/helm/types.go`
- Create: `backend/internal/helm/releases.go`
- Create: `backend/internal/helm/releases_test.go`
- Create: `backend/internal/helm/releases_fuzz_test.go`
- Modify: `.github/workflows/fuzz.yml` (matrix row `{ pkg: ./internal/helm/, target: FuzzResourceRefs }`, placed after the gitops row)

**Interfaces:**
- Consumes: `helm.sh/helm/v4/pkg/storage/driver` (`NewSecrets(corev1.SecretInterface) *Secrets`, `(*Secrets).List(filter func(release.Releaser) bool) ([]release.Releaser, error)`, `Create(key string, rel release.Releaser) error`), `releasev1 "helm.sh/helm/v4/pkg/release/v1"` (`*Release` with `Name`, `Namespace`, `Version`, `Info` (`Status`, `FirstDeployed`, `LastDeployed`, `Description`), `Chart.Metadata` (`Name`, `Version`, `AppVersion`, `Icon`), `Manifest`, `ApplyMethod`), and `yaml.ParseMultiDoc(data []byte) ([]*unstructured.Unstructured, error)` from `backend/internal/yaml/parser.go`.
- Produces (used by Task 2):
  ```go
  type ReleaseSummary struct {
      Name         string    `json:"name"`
      Namespace    string    `json:"namespace"`
      Revision     int       `json:"revision"`
      Status       string    `json:"status"`       // Helm status string: deployed, failed, pending-install, …
      Chart        string    `json:"chart"`        // chart name
      ChartVersion string    `json:"chartVersion"`
      AppVersion   string    `json:"appVersion"`
      Icon         string    `json:"icon,omitempty"`
      ApplyMethod  string    `json:"applyMethod"`  // "ssa" or "csa"; empty in storage maps to "csa"
      Updated      time.Time `json:"updated"`      // Info.LastDeployed
  }
  type Revision struct {
      Revision     int       `json:"revision"`
      Status       string    `json:"status"`
      ChartVersion string    `json:"chartVersion"`
      AppVersion   string    `json:"appVersion"`
      Description  string    `json:"description"`
      Updated      time.Time `json:"updated"`
  }
  type ResourceRef struct {
      APIVersion string `json:"apiVersion"`
      Kind       string `json:"kind"`
      Namespace  string `json:"namespace,omitempty"`
      Name       string `json:"name"`
  }
  type ReleaseDetail struct {
      ReleaseSummary
      FirstDeployed  time.Time     `json:"firstDeployed"`
      Description    string        `json:"description"`
      History        []Revision    `json:"history"`        // newest first
      Resources      []ResourceRef `json:"resources"`
      ResourcesError string        `json:"resourcesError,omitempty"`
  }
  var ErrReleaseNotFound = errors.New("helm release not found")

  // namespace "" = all namespaces. Sorted by namespace, then name.
  func ListReleases(ctx context.Context, secrets corev1client.SecretsGetter, namespace string) ([]ReleaseSummary, error)
  func GetRelease(ctx context.Context, secrets corev1client.SecretsGetter, namespace, name string) (*ReleaseDetail, error)
  func resourceRefs(manifest string) ([]ResourceRef, error)
  ```
  (`corev1client` = `k8s.io/client-go/kubernetes/typed/core/v1`.)

- [ ] **Step 1: Add the dependency.** Run `cd backend && go get helm.sh/helm/v4@v4.3.3 && go mod tidy`, then `grep -E "k8s.io/client-go|^go " go.mod`. Expected: `client-go v0.37.4`, `go 1.27.5` unchanged.

- [ ] **Step 2: Write the failing tests** in `releases_test.go`. Build fixtures by writing real Helm storage objects into a fake clientset with `driver.NewSecrets(fake.NewClientset().CoreV1().Secrets(ns)).Create(fmt.Sprintf("sh.helm.release.v1.%s.v%d", name, rev), rel)`, so the tests exercise Helm's real encoding. A helper `mkRelease(ns, name string, rev int, status common.Status, chartVersion, manifest string, config map[string]any) *releasev1.Release` keeps fixtures short.
  - `TestListReleases_LatestRevisionOnly`: `web` rev 1 `superseded` (chart 1.0.0) and rev 2 `deployed` (chart 1.1.0) → one summary, `Revision==2`, `ChartVersion=="1.1.0"`, `Status=="deployed"`.
  - `TestListReleases_HidesUninstalled`: `old` rev 1 `uninstalled` → absent from the result.
  - `TestListReleases_AllNamespacesSorted`: `b/x`, `a/z`, `a/y` → order `a/y`, `a/z`, `b/x` with namespace `""`; with namespace `"a"` → only `a/y`, `a/z`.
  - `TestListReleases_ApplyMethodDefault`: empty `ApplyMethod` → `"csa"`; `"ssa"` → `"ssa"`.
  - `TestGetRelease_HistoryAndResources`: revs 1–3 → `History` revisions `[3,2,1]`. Manifest with a Deployment `web` in `a` and a ClusterRole `web-reader` → `Resources` equals those two refs in manifest order, ClusterRole with empty namespace.
  - `TestGetRelease_NotFound`: `errors.Is(err, ErrReleaseNotFound)`.
  - `TestGetRelease_NoValuesOrManifestText`: config `{"password": "hunter2-sentinel"}` and a manifest containing `kind: Secret` with `data: {token: c2VjcmV0LXNlbnRpbmVs}`. `json.Marshal` of the detail and of the list must not contain `hunter2-sentinel` or `c2VjcmV0LXNlbnRpbmVs`.
  - `TestGetRelease_BadManifest`: manifest `"kind: [unclosed"` → no error, `Resources` empty, `ResourcesError == "the release manifest could not be parsed"`, `History` still populated.

- [ ] **Step 3: Run and see them fail.** `cd backend && go test ./internal/helm/...`. Expected: compile failure (undefined `ListReleases`).

- [ ] **Step 4: Implement `types.go` and `releases.go`.**
  - The driver's `List` uses `context.Background()`. Wrap the `SecretInterface` in an unexported `ctxSecrets struct{ corev1client.SecretInterface; ctx context.Context }` whose `List(_ context.Context, o metav1.ListOptions)` calls the embedded `List(s.ctx, o)`, so the request context and deadline govern the call.
  - Type-assert each `release.Releaser` to `*releasev1.Release` and skip anything else, so a future storage version is ignored rather than crashing.
  - Group by (namespace, name), keep the highest `Version`, and drop groups whose latest status is `uninstalled`.
  - `GetRelease` uses the same list with a filter on name, builds `History` from all revisions newest first, and returns `ErrReleaseNotFound` when none exist.
  - `resourceRefs` splits with `yaml.ParseMultiDoc` and maps each object to a `ResourceRef`. On error, `GetRelease` sets `ResourcesError` to the fixed copy above and leaves `Resources` as `[]ResourceRef{}`, never nil, so JSON is `[]`.

- [ ] **Step 5: Run the tests.** `cd backend && go test ./internal/helm/...`. Expected: PASS.

- [ ] **Step 6: Fuzz target.** In `releases_fuzz_test.go`, add `FuzzResourceRefs(f *testing.F)` seeded with the Task 1 good manifest, the bad manifest, `""` and `"---\n---"`. Oracles: no panic, and on success every ref has non-empty `Kind`. Run `go test ./internal/helm/ -run=^$ -fuzz=FuzzResourceRefs -fuzztime=20s`. Expected: no failures. Add the `fuzz.yml` row.

- [ ] **Step 7: Commit.** `git add backend/go.mod backend/go.sum backend/internal/helm .github/workflows/fuzz.yml && git commit -m "feat(helm): read Helm 3/4 releases through the Helm v4 storage driver"`

### Task 2: HTTP handler, routes, wiring and capability row

**Files:**
- Create: `backend/internal/helm/handler.go`
- Create: `backend/internal/helm/handler_test.go`
- Modify: `backend/internal/server/server.go` (deps struct ~L124 and Server struct ~L299: `HelmHandler *helm.Handler`; copy in the constructor next to `LimitsHandler` ~L566)
- Modify: `backend/internal/server/routes.go` (register next to limits ~L271; new `registerHelmRoutes`)
- Modify: `backend/cmd/kubecenter/main.go` (construct next to `limits.NewHandler` ~L879)
- Modify: `backend/internal/server/handle_capabilities.go` (new `capabilityOperations` row), `backend/internal/server/handle_capabilities_test.go` (`wantRemoteSupported` ~L259), `README.md` ("Remote cluster support" table)

**Interfaces:**
- Consumes: Task 1's `ListReleases`, `GetRelease`, `ErrReleaseNotFound`, `ReleaseSummary`. `k8s.ClusterClients`, `remotecache.New[T](ttl, max, logger)` / `(*Cache[T]).Get(ctx, clusterID, username, groups, fetch)` / `EvictCluster(clusterID)`, `auth.UserFromContext`, `middleware.ClusterIDFromContext`, `httputil.WriteTargetError`, `httputil.WriteRemoteError`, `httputil.WriteData`, `httputil.WriteError`.
- Produces:
  ```go
  func NewHandler(clients k8s.ClusterClients, logger *slog.Logger) *Handler
  func (h *Handler) HandleListReleases(w http.ResponseWriter, r *http.Request)  // GET /api/v1/helm/releases[?namespace=]
  func (h *Handler) HandleGetRelease(w http.ResponseWriter, r *http.Request)    // GET /api/v1/helm/releases/{namespace}/{name}
  func (h *Handler) EvictRemoteCache(clusterID string)
  ```
  Wire contract (consumed by Task 3): the list returns `data: ReleaseSummary[]` and `metadata: {total}`. The detail returns `data: ReleaseDetail`. A 403 on the list when `namespace` is empty means "not allowed cluster-wide". A 404 means no such release.

- [ ] **Step 1: Write the failing handler tests** with a fake `k8s.ClusterClients` returning a `fake.NewClientset()` seeded as in Task 1. For the Forbidden case, add a reactor: `list secrets` with namespace `""` returns `apierrors.NewForbidden`.
  - `TestListReleases_OK`: 200, `data` length 2, `metadata.total == 2`.
  - `TestListForbiddenAllNamespaces_ThenNamespaced`: no `namespace` → 403. `?namespace=a` → 200 with `a`'s releases.
  - `TestListCachedPerIdentity`: two calls by the same user → the fake's list action count for namespace `""` is 1.
  - `TestGetRelease_404`: unknown name → 404.
  - `TestRemoteTargetError`: the fake `ClientForCluster` returns `errors.New("dial refused")` for cluster `remote-1` → the status `httputil.WriteTargetError` produces for that error, and the body has no releases.
  - `TestNoUser_401`: no user in context → 401.

- [ ] **Step 2: Run and see them fail.** `go test ./internal/helm/ -run Handler`. Expected: compile failure.

- [ ] **Step 3: Implement `handler.go`.**
  - The all-namespaces list goes through `remotecache` (TTL 30 s, `remotecache.DefaultMaxEntries`) for local and remote clusters alike. When `?namespace=` is given, read live and do not cache. That keeps the cache key (cluster, identity) unambiguous.
  - Client-resolve errors go to `WriteTargetError`. Kubernetes API errors (including Forbidden) go to `WriteRemoteError`. `ErrReleaseNotFound` → 404 "Helm release not found".
  - The detail route uses `resources.ValidateURLParams` like other `{namespace}/{name}` routes.

- [ ] **Step 4: Register routes and wire.** In `routes.go`, `if s.HelmHandler != nil { s.registerHelmRoutes(ar) }`. `registerHelmRoutes` mirrors `registerLimitsRoutes`: the same `YAMLRateLimiter`-or-`RateLimiter` middleware, then `Get("/releases", …)` and `With(resources.ValidateURLParams).Get("/releases/{namespace}/{name}", …)` under `/helm`. In `main.go`: `helmHandler := helm.NewHandler(clusterRouter, logger)`, `clusterRouter.RegisterEvictHook(helmHandler.EvictRemoteCache)`, then pass it in deps.

- [ ] **Step 5: Capability row.** Add `{ID: "helm.list", Label: "List Helm releases", LocalSupported: true, RemoteSupported: true, AuthVerb: "list", AuthGroup: "", AuthResource: "secrets"}`. Its comment states that remote support is real because every read goes through `ClusterClients.ClientForCluster` as the user (`internal/helm/handler.go`). Add `"helm.list"` to `wantRemoteSupported`, and a matching README row ("List Helm releases | Yes | Yes").

- [ ] **Step 6: Run everything backend.** `cd backend && go vet ./... && go test ./...` and `bash scripts/check-cluster-routing.sh` from the repo root. Expected: all PASS.

- [ ] **Step 7: Commit.** `git commit -m "feat(helm): list and detail API for Helm releases (local + remote)"`, with the files above.

### Task 3: Frontend — Helm nav item, release list and detail pages

**Files:**
- Create: `frontend/lib/helm-types.ts`
- Create: `frontend/lib/helm-types_test.ts`
- Create: `frontend/src/islands/HelmReleases.tsx`
- Create: `frontend/src/islands/HelmReleaseDetail.tsx`
- Create: `frontend/src/pages/helm/index.astro`
- Create: `frontend/src/pages/helm/[namespace]/[name].astro`
- Modify: `frontend/lib/constants.ts` (new nav section after the `gitops` entry ~L651)
- Modify: `frontend/src/islands/IconRail.tsx` (new `package` icon in the icon map ~L60–110, plus the icon-name type if one exists)

**Interfaces:**
- Consumes: Task 2's wire contract. `apiGet` from `@/lib/api.ts`. `ResourceTable`, `SearchBar`, `Spinner`, `StatusDot` from `@/components/ui/`. `selectedNamespace` from `@/src/lib/namespace.ts`. `useIsClient`, `useSignalValue`.
- Produces:
  ```ts
  export interface HelmReleaseSummary { name: string; namespace: string; revision: number; status: string; chart: string; chartVersion: string; appVersion: string; icon?: string; applyMethod: "ssa" | "csa"; updated: string }
  export interface HelmRevision { revision: number; status: string; chartVersion: string; appVersion: string; description: string; updated: string }
  export interface HelmResourceRef { apiVersion: string; kind: string; namespace?: string; name: string }
  export interface HelmReleaseDetail extends HelmReleaseSummary { firstDeployed: string; description: string; history: HelmRevision[]; resources: HelmResourceRef[]; resourcesError?: string }
  export function helmStatusTone(status: string): "success" | "error" | "info" | "neutral"
  export function helmReleaseHref(namespace: string, name: string): string
  ```

- [ ] **Step 1: Failing unit tests** in `helm-types_test.ts`:
  - `helmStatusTone`: `deployed`→`success`; `failed`→`error`; `pending-install`, `pending-upgrade`, `pending-rollback`, `uninstalling`→`info`; `superseded`, `unknown`, `""`→`neutral`.
  - `helmReleaseHref("kube-system", "a b")` → `"/helm/kube-system/a%20b"`.

  Run `cd frontend && bun test lib/helm-types_test.ts`. Expected: FAIL (module not found).

- [ ] **Step 2: Implement `helm-types.ts`.** Run the test. Expected: PASS.

- [ ] **Step 3: Nav + icon.** Add a top-level section `{ id: "helm", label: "Helm", icon: "package", href: "/helm", groups: [{ header: "Helm", items: [{ label: "Releases", href: "/helm" }] }] }` after `gitops`. Add a 20×20, stroke-based `package` (box) icon in the same style as its neighbours.

- [ ] **Step 4: List island `HelmReleases.tsx`** (pattern: `GitOpsApplications.tsx`).
  - It fetches `/v1/helm/releases`, adding `?namespace=` when a namespace is selected, and refetches when the selection changes.
  - Columns: Name (link via `helmReleaseHref`), Namespace, Chart, Chart Version, App Version, Status (`StatusDot` + `helmStatusTone`), Revision, Updated (relative time).
  - Search box filters by name and chart.
  - A 403 with no namespace selected shows: "You don't have access to list Helm releases in every namespace. Pick a namespace to see the releases you can access." Any other error shows the API message.
  - An empty list shows: "No Helm releases found."

  The page `src/pages/helm/index.astro` renders `<ChromeLayout><HelmReleases client:load /></ChromeLayout>`.

- [ ] **Step 5: Detail island `HelmReleaseDetail.tsx`.**
  - Props `{ namespace: string; name: string }`. It fetches `/v1/helm/releases/{ns}/{name}`.
  - Header: name, namespace, status, chart and version, app version, revision, last updated, apply method shown as "Server-side apply" or "Client-side apply".
  - Sections: **History** (table of revisions newest first) and **Resources** (kind / namespace / name, each linking to the existing resource detail route where k8sCenter has one, else plain text). When `resourcesError` is set, it shows that text instead of the Resources table.
  - 404 shows "Helm release not found."

  The page `src/pages/helm/[namespace]/[name].astro` decodes both params (as `gitops/applications/[id].astro` does) and passes them as props.

- [ ] **Step 6: Run frontend checks.** `cd frontend && bun run check && bun test && bun run build`. Expected: all PASS.

- [ ] **Step 7: Manual check against the dev stack** (`make dev-db`, `make dev-backend`, `make dev-frontend`) on a cluster with at least one Helm release (`helm install demo oci://ghcr.io/stefanprodan/charts/podinfo -n default` if none). The Helm nav item appears, the list shows the release, and the detail page shows history and resources. Selecting a remote cluster lists that cluster's releases.

- [ ] **Step 8: Commit.** `git commit -m "feat(helm): Helm nav item with release list and detail pages"`, with the files above.

### Finish

- [ ] Repo-wide verification (Global Constraints), `detect_changes({scope: "compare", base_ref: "main"})`, then `/ce:review` before opening the PR (CLAUDE.md branching rules).
