# Helm Phase 4: Install, Uninstall and Repositories Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator can install a chart from an admin repository, an OCI registry, a public repository URL or Artifact Hub, and can uninstall a release. Admins manage chart repositories under Settings: HTTP(S) or OCI, optionally with credentials. These repositories also take precedence when a release is matched to its source.

**Architecture:** Install and uninstall reuse Phase 3's write path: an impersonating SDK configuration (`newSDKOps`), the 45 s pre-accept budget, a storage permission check, two write slots, a 202 response with the Helm call in a `recoverutil` goroutine, and a recorded `LastWrite` that the page polls. Charts are fetched through one resolver for every source kind. HTTP repositories go through the existing SSRF-safe client, sending credentials only to the repository's own host. OCI registries are read with `oras-go` directly, not with Helm's registry client: Helm's client reads credential files from the home directory, takes no context, and buffers layers with no size limit. Repository credentials are encrypted at rest with the existing `store.Encrypt` (AES-256-GCM) and never leave the backend.

**Tech Stack:** Go 1.27, chi, Helm v4 SDK (`helm.sh/helm/v4@v4.3.3`: `action.Install`, `action.Uninstall`), `oras.land/oras-go/v2` v2.6.2 (already in `go.sum` through Helm and published 2026-07-10, outside the cooldown; promoted from indirect to direct), PostgreSQL (migration `000044`). React 19 islands, the existing `YamlEditor`, `ConfirmDialog` with `typeToConfirm`, `useHelmProgress`, and the step-up flow in `lib/api.ts`.

**Spec:** `docs/superpowers/specs/2026-12-20-helm-releases-design.md` (sections Chart sources and version tracking, Install, Uninstall, GitOps-managed releases, Permissions and audit, Multi-cluster, Proposed, Settled after builder check)

## Global Constraints

- Every Kubernetes call a user triggers runs as that user (impersonation) through the cluster the request names (`X-Cluster-ID`), local or remote. Never the service account.
- Install preview, install and uninstall require step-up (`s.requireStepUp`). Repository add, update and delete are admin-only (`middleware.RequireAdmin`) and require step-up. Listing repositories for the install and link pickers needs only a signed-in user.
- Audit actions (snake_case, in `internal/audit/logger.go`): `helm_install`, `helm_uninstall`, audited at start and again with the outcome, and `helm_repository_add`, `helm_repository_update` and `helm_repository_delete`. No audit detail ever contains a password.
- Repository URLs are `https://`, `http://` or `oci://host[:port]/path`. Each is validated with `k8s.ValidateRemoteURLContext` (public addresses only, and fails closed on DNS errors) when it is saved. Every connection dials through `safeClient`, which checks the address again at connect time.
- Credentials (username and password) are encrypted with `store.Encrypt(…, cfg.DataEncryptionKey())`. The API is write-only for the password: `hasPassword` is returned, a missing or `null` `password` keeps the stored one, and `""` clears it. Credentials are sent only to the repository's own scheme, host and port, never to a chart URL or redirect on another host.
- Size bounds stay as in Phase 3: the chart archive (an OCI layer counts as one) is at most 20 MiB compressed and 32 MiB unpacked, values YAML is at most 1 MiB, and diffs are at most 1 MiB. An OCI manifest is at most 64 KiB. A layer whose declared size is over the limit is refused before download, and one whose bytes exceed the declared size or fail its digest is refused.
- Install uses `ServerSideApply: true` (the design: new installs use SSA), `CreateNamespace: false`, `Replace: false` and `TakeOwnership: false`. It waits with `kube.StatusWatcherStrategy` for at most `sdkWaitTimeout` (5 min). Uninstall uses `KeepHistory: false` and the same wait. A release name is a DNS-1123 label of at most 53 characters (Helm's limit).
- Read-only releases (Flux, Argo CD, or k8sCenter's own release on the local cluster) cannot be uninstalled: 409 `release_read_only`.
- Secret objects in any rendered manifest sent to a client are masked with `maskSecrets` (Phase 3).
- Errors from the SDK, a registry or the cluster are logged in full and answered with fixed user-facing text, never raw.
- No default-off flag. Goroutines outside chi wrap their work in `recoverutil`. No new dependency beyond promoting `oras-go`.
- Repo-wide checks before done: `cd backend && go vet ./... && go test ./...` (with `KUBECENTER_TEST_DATABASE_URL`), `cd frontend && bun run check && bun test`.

## Review Focus

1. **A credentialed repository whose index points chart `urls` at another host, or a download that redirects to another host:** the request to the other host carries no `Authorization` header. Test in Task 2.
2. **A repository password:** it is never in a response, a log line or an audit detail. Saving without `password` keeps it. Test in Task 3.
3. **Installing a release name that already exists in the namespace:** 409 `release_exists`, and nothing is installed. Test in Task 4.
4. **Installing into a namespace where the user cannot create Secrets:** 403 `forbidden_storage` before the 202, and nothing runs. Test in Task 4.
5. **Uninstalling a GitOps-managed release, or one that changed since the page loaded:** 409 `release_read_only` or `release_changed`, and nothing is removed. Test in Task 5.

---

### Task 1: Repository storage, new source kinds and the `installed` link method

**Files:**
- Create: `backend/internal/store/migrations/000044_helm_repositories.up.sql`, `000044_helm_repositories.down.sql`
- Create: `backend/internal/helm/repositories.go`
- Modify: `backend/internal/helm/store.go` (new constants; `Candidate.Kind`), `backend/internal/store/helm_migration_test.go`
- Modify: `backend/go.mod` (promote `oras.land/oras-go/v2 v2.6.2` to direct; it is used in Task 2, so add the require line there if `go mod tidy` drops it here)
- Test: `backend/internal/helm/repositories_db_test.go`

**Interfaces:**
- Migration `000044`:
  - Table `helm_repositories (id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE, kind TEXT NOT NULL CHECK (kind IN ('http','oci')), url TEXT NOT NULL, username TEXT NOT NULL DEFAULT '', password_enc BYTEA, created_by TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now())`.
  - Widen the `helm_source_links` CHECK constraints: kind `IN ('artifacthub','repo','oci','repository')`, method `IN ('matched','manual','installed')`.
  - Re-runnable. Down restores the old constraints after deleting the rows that use the new values.
- Produces in `store.go`: `SourceOCI SourceKind = "oci"` (Ref is `oci://host/path/chart`, without a tag), `SourceRepository SourceKind = "repository"` (Ref is the admin repository's id in decimal), `LinkInstalled LinkMethod = "installed"`, and `Candidate.Kind SourceKind` (`json:"kind,omitempty"`, where empty means Artifact Hub).
- Produces in `repositories.go`:
  - `type RepoKind string` with `RepoHTTP = "http"` and `RepoOCI = "oci"`.
  - `type Repository struct { ID int64; Name, URL, Username string; Kind RepoKind; HasPassword bool; CreatedBy string; CreatedAt, UpdatedAt time.Time }`, with camelCase JSON tags.
  - `type RepoCredentials struct{ Username, Password string }`.
  - `type RepoStore struct{ pool *pgxpool.Pool; key string }` and `func NewRepoStore(pool *pgxpool.Pool, encryptionKey string) *RepoStore`.
  - `List(ctx) ([]Repository, error)`, sorted by name.
  - `Get(ctx, id int64) (*Repository, *RepoCredentials, error)`. The password is decrypted here only. A missing id returns `ErrRepoNotFound`.
  - `Create(ctx, r Repository, password string, by string) (int64, error)`. A duplicate name returns `ErrRepoNameTaken`.
  - `Update(ctx, id int64, r Repository, password *string) error`. A nil password keeps the stored one, and `""` clears it.
  - `Delete(ctx, id int64) error`, which in one transaction also deletes `helm_source_links` rows with `kind='repository' AND ref=<id>` and returns their release keys, so those releases are matched again.

- [ ] **Step 1: Write the failing tests** (DB, gated on `KUBECENTER_TEST_DATABASE_URL` like `store_db_test.go`):
  - `TestRepoStore_PasswordEncryptedAtRest`: Create with password `"s3cret"`. A raw `SELECT password_enc` does not contain `s3cret`, and `Get` returns it.
  - `TestRepoStore_UpdateKeepsOrClearsPassword`: `Update(…, nil)` keeps it. `Update(…, ptr(""))` gives `HasPassword == false`.
  - `TestRepoStore_DuplicateNameRefused`: `ErrRepoNameTaken`.
  - `TestRepoStore_DeleteDropsItsLinks`: a link with `{Kind: SourceRepository, Ref: "<id>"}` is gone after `Delete`, and a link to another id stays.
  - `TestMigration000044_AcceptsNewKindsAndMethod` (in `helm_migration_test.go`): `ReplaceLink` with `SourceOCI` and `LinkInstalled` succeeds after the up migration, and down then up runs cleanly.
- [ ] **Step 2: Run them and see them fail:** `cd backend && go test ./internal/helm/ -run RepoStore && go test ./internal/store/ -run Migration000044`. Expected: build failure (undefined) and a migration not found.
- [ ] **Step 3: Implement** the migration, constants and `RepoStore`. Wire `helm.NewRepoStore(dbPool, dbEncKey)` in `cmd/kubecenter/main.go` next to `helm.NewStore`. It is nil without a database.
- [ ] **Step 4: Run them and see them pass.**
- [ ] **Step 5: Commit** `feat(helm): admin repository storage and new source kinds`

### Task 2: One chart resolver for every source, with OCI and credentials

**Files:**
- Create: `backend/internal/helm/oci.go`, `backend/internal/helm/source.go`
- Modify: `backend/internal/helm/chartfetch.go` (`FetchChart` takes credentials and dispatches `oci://`; remove `ErrOCIUnsupported` and its upgrade mapping), `backend/internal/helm/repoindex.go` (`RepoVersions` and `RepoChartURL` take credentials), `backend/internal/helm/checker.go` (`versions` uses the resolver), `backend/internal/helm/upgrade.go` (`chartFor` callers)
- Test: `backend/internal/helm/oci_test.go`, `backend/internal/helm/source_test.go`

**Interfaces:**
- Consumes: Task 1's `RepoStore`, `Repository`, `RepoCredentials`, `SourceOCI` and `SourceRepository`.
- Produces in `oci.go`:
  - `func OCIVersions(ctx context.Context, ref string, creds *RepoCredentials) ([]string, error)`. It lists tags through `oras-go/v2/registry/remote` and keeps strict-semver tags, with `_` turned back into `+`, newest first.
  - `func FetchOCIChart(ctx context.Context, ref, wantName, wantVersion string, creds *RepoCredentials) (chart.Charter, string, error)`. It resolves `ref:version`, then fetches the manifest (at most 64 KiB) and finds the one layer of media type `application/vnd.cncf.helm.chart.content.v1.tar+gzip`. It refuses a declared size over `maxChartBytes` with `errChartTooLarge`, reads at most the declared size, and verifies the digest. It then loads the archive as `FetchChart` does (same budget, same name and version check). The second return is the sha256 of the layer bytes, as `FetchChart` returns for an archive.
  - Both use `auth.Client{Client: safeClient(maxChartRedirs, chartTimeout), Credential: auth.StaticCredential(host, …)}`, and use no credential when `creds` is nil. `PlainHTTP` is never set.
- Produces in `source.go`: `type resolvedSource struct{ kind SourceKind; url string; creds *RepoCredentials }` and `func (h *Handler) resolve(ctx context.Context, kind SourceKind, ref string) (*resolvedSource, error)`.
  - A `SourceRepository` link loads the admin repository, so its URL and credentials apply. A missing repository returns `errRepoGone` ("the linked repository was removed").
  - `SourceRepo` and `SourceOCI` links never get credentials.
  - Methods: `versions(ctx, chart string) ([]string, error)` and `chart(ctx, chart, version string) (chart.Charter, string, error)`. Artifact Hub keeps using `h.ah`. An Artifact Hub `ContentURL` that starts with `oci://` is fetched as OCI.
  - `chartFor` and the checker's `versions` both call these.
- Credentials rule: in `RepoChartURL`/`FetchChart`, the `Authorization` header is set only when the chart URL's scheme, host and port equal the repository URL's. Go drops it on redirects to another host. Keep that true by setting credentials per request, never on a transport.

- [ ] **Step 1: Write the failing tests** (use `httptest` servers; `allowLoopback`-style seam as the existing fetch tests use):
  - `TestFetchChart_CredentialsOnlyToRepoHost`: repo server A requires basic auth and its index points the chart URL at server B. Assert A saw `Authorization` and B saw none.
  - `TestFetchChart_RedirectToOtherHostDropsCredentials`: A answers the chart URL with 302 to B. B sees no `Authorization`.
  - `TestOCIVersions_ListsSemverTags`: a fake registry serving `/v2/<name>/tags/list` with `["1.0.0","1.2.0_build.1","latest"]` returns `["1.2.0+build.1","1.0.0"]`.
  - `TestFetchOCIChart_RefusesOversizedLayerBeforeDownload`: the manifest declares a layer of `maxChartBytes+1` bytes, the result is `errChartTooLarge`, and the blob endpoint is never hit.
  - `TestFetchOCIChart_DigestMismatchRefused`: the blob bytes differ from the manifest digest, and the result is `errChartUnreadable`.
  - `TestFetchOCIChart_LoadsAndPinsDigest`: a real packaged test chart pushed to the fake registry loads, and the digest equals the sha256 of the layer.
  - `TestResolve_RepositoryGone`: kind `repository` with an unknown id returns `errRepoGone`.
  - `TestResolve_ArtifactHubOCIContentURL`: a stub Artifact Hub `ContentURL` of `oci://…` is fetched through the OCI path.
- [ ] **Step 2: Run them and see them fail:** `cd backend && go test ./internal/helm/ -run 'FetchChart_|OCI|Resolve_'`.
- [ ] **Step 3: Implement.** Map `errRepoGone` to 422 with that message in `writeSDKError`'s source-error branch. Update `chartFor`'s and the checker's switch to `resolve`. Delete `ErrOCIUnsupported` and its test, and update its one handler mapping.
- [ ] **Step 4: Run them and see them pass,** then run `go test ./internal/helm/` in full (the Phase 2/3 fetch and checker tests must still pass).
- [ ] **Step 5: Commit** `feat(helm): fetch charts from OCI registries and credentialed repositories`

### Task 3: Repositories API, linking to them, and matching them first

**Files:**
- Create: `backend/internal/helm/repositories_handler.go`
- Modify: `backend/internal/server/routes.go`, `backend/internal/audit/logger.go`, `backend/internal/helm/handler.go` (`HandleLinkSource` accepts the new kinds), `backend/internal/helm/match.go`, `backend/internal/helm/checker.go` (admin repositories before Artifact Hub)
- Test: `backend/internal/helm/repositories_handler_test.go`, `backend/internal/helm/match_test.go`, `backend/internal/helm/checker_test.go`

**Interfaces:**
- Consumes: Tasks 1–2.
- Routes:
  - `GET /api/v1/helm/repositories` (any signed-in user): `[]{id, name, kind, url}`. No username, no `hasPassword`.
  - Under the admin `/settings` router:
    - `GET /settings/helm-repositories`: `[]Repository`, with username and `hasPassword`.
    - `POST /settings/helm-repositories`, with step-up.
    - `PUT /settings/helm-repositories/{id}`, with step-up.
    - `DELETE /settings/helm-repositories/{id}`, with step-up.
  - Body: `{name, kind, url, username?, password?}`. `name` matches `^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`. `kind` must agree with the URL scheme (`oci://` ↔ `oci`).
  - Answers:
    - 400 for a shape error, with a fixed message naming the field.
    - 400 `"Repository URL must be a public address"` when `ValidateRemoteURLContext` refuses it.
    - 409 `repository_name_taken`.
    - 404 for an unknown id.
    - 503 without a database.
  - Saving does not contact the repository.
- Audit: `helm_repository_add`, `_update` and `_delete`, with ResourceKind `HelmRepository`, Name `name`, and Detail `kind url` (never the username or the password). On delete, the detail also gives the number of links dropped, and `checker.TriggerOne` runs for each returned key.
- `HandleLinkSource`:
  - `SourceRepository`: ref must parse as an id that exists. Otherwise 400 "unknown repository".
  - `SourceOCI`: ref must be `oci://` and pass `ValidateRemoteURLContext` on `https://host`.
  - The error text for an unknown kind lists all four kinds.
- Matching: `func matchRepositories(ctx context.Context, h sourceResolver, repos []Repository, snap Snapshot) (*Link, []Candidate, error)`.
  - It returns the repositories whose `versions(snap.Chart)` contain `snap.ChartVersion` exactly.
  - One → `{Kind: SourceRepository, Ref: id, Method: LinkMatched}`.
  - Several → candidates with `Kind: SourceRepository`, `Ref: id` and `DisplayName: name`, giving status `ambiguous`.
  - None, or no repositories → fall through to the existing Artifact Hub `Match`. A repository that fails to answer is skipped; when all fail and Artifact Hub has no match, the status is `unreachable`.
  - The checker calls it first, reusing its per-pass cache.

- [ ] **Step 1: Write the failing tests:**
  - `TestRepositories_PasswordNeverReturnedOrAudited`: POST with password `"s3cret"`. Neither the GET body nor any recorded audit entry's Detail contains `s3cret`, and `hasPassword` is true. A PUT without `password` keeps `hasPassword` true.
  - `TestRepositories_PrivateAddressRefused`: `https://10.0.0.5/charts` gives 400 with the fixed text.
  - `TestRepositories_UserListHasNoCredentials`: the `GET /helm/repositories` body has no `username` or `hasPassword` key.
  - `TestRepositories_DeleteRetriggersLinkedReleases`: the fake checker records `TriggerOne` for the dropped key.
  - `TestLinkSource_RepositoryAndOCI`: a known id gives 200 and an unknown id gives 400. `oci://10.0.0.1/x` gives 400.
  - `TestMatchRepositories_OneCarrierWins` / `_TwoCarriersAmbiguous` / `_NoneFallsToArtifactHub`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement,** and register the routes (`hr.Get("/repositories", …)` inside `registerHelmRoutes`; the settings routes inside the existing admin `/settings` router).
- [ ] **Step 4: Run them and see them pass.**
- [ ] **Step 5: Commit** `feat(helm): repositories in Settings, linkable and matched first`

### Task 4: Install API

**Files:**
- Create: `backend/internal/helm/install.go`
- Modify: `backend/internal/helm/sdk.go` (`releaseOps` gains `dryRunInstall`, `install`), `backend/internal/helm/writegate.go` (`startWrite` serves install: no detail yet), `backend/internal/helm/handler.go` (`HandleGetRelease` 404 carries `lastWrite`), `backend/internal/server/routes.go`, `backend/internal/audit/logger.go`, `backend/internal/server/handle_capabilities.go` + test, `README.md`, `frontend/lib/capability-types.ts` + test
- Test: `backend/internal/helm/install_test.go`

**Interfaces:**
- Consumes: Task 2's `resolve`, plus Phase 3's `preAccept`, `canWriteStorage`, `parseValues`, `maskSecrets` and `startWrite`.
- `type ChartSource struct { Kind SourceKind json:"kind"; Ref string json:"ref"; Chart string json:"chart" }`, validated as `HandleLinkSource` validates a link (share one `func validateSource(ctx, s ChartSource) error`).
- Routes (all `hr.With(s.requireStepUp)` except the first two):
  - `POST /helm/charts/versions` `{source}` → `{versions: []string}` (newest first, at most 200).
  - `POST /helm/charts/defaults` `{source, version}` → `{values, chartDigest, description, home}`. `values` is the chart's `values.yaml` text, at most 1 MiB; the response is 422 if it is larger.
  - `POST /helm/install/preview` `{namespace, name, source, version, values}` → `{manifest, manifestTruncated, notes, chartDigest}`. Uses a server dry-run, and the manifest is masked.
  - `POST /helm/install` `{namespace, name, source, version, values, chartDigest}` → 202 `{revision: 0}`.
- `releaseOps` additions: `dryRunInstall(ctx, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error)` and `install(ctx, name string, ch chart.Charter, vals map[string]any) error`, with the Global Constraints settings.
- Order in `HandleInstall`:
  1. `preAccept`.
  2. Validate the name (DNS-1123 label, at most 53 characters) and the source. Bad values give 400.
  3. `canWriteStorage` (create and update secrets) → 403 `forbidden_storage`.
  4. Release name taken (`ops.current(name, 0)` succeeds) → 409 `release_exists`, "A release with this name already exists in this namespace".
  5. Fetch the chart through `chartSlots`. A digest mismatch gives 409 `chart_changed`.
  6. `startWrite`, with kind `install` and a `ReleaseDetail{Namespace, Name, Revision: 0}`. `startWrite` picks its timeout text by kind: `install` and `upgrade` wait on a chart source (`source_timeout`), while `rollback` and `uninstall` wait on the cluster (`cluster_timeout`).
- On success, inside the goroutine: `UpsertSnapshots` for the new release, then `ReplaceLink` with `Method: LinkInstalled`, `LinkedBy: user` and the source. A store failure is logged and does not fail the install. Then `checker.TriggerOne`.
- `HandleGetRelease` 404: when the writes log has an entry for the key, answer `WriteErrorWithReason(404, "Release not found", "release_not_found", {"lastWrite": …})`, so the install page can see a failure that came before a revision.
- Capability row `helm.install` (remote supported), plus a README row in the same format as `helm.upgrade`.

- [ ] **Step 1: Write the failing tests** (fake `releaseOps` and fake access checker, as `upgrade_test.go` uses):
  - `TestInstall_NameTakenRefused`: `current` returns a release. The response is 409 `release_exists`, and `install` is never called.
  - `TestInstall_NeedsStoragePermission`: SSAR denies create. The response is 403 `forbidden_storage`, and the chart is never fetched.
  - `TestInstall_InvalidName`: `"Bad_Name"` and a 54-character name each give 400.
  - `TestInstall_RecordsInstalledLink`: after `install` succeeds, the store fake holds a link with `Method == LinkInstalled` and the given source.
  - `TestInstall_DigestPinned`: a changed digest gives 409 `chart_changed`.
  - `TestInstallPreview_MasksSecrets`: the dry-run release manifest contains a Secret with `data.password: c2VjcmV0`, and the response has no `c2VjcmV0`.
  - `TestGetRelease_404CarriesLastWrite`: after a failed install of `web`, GET `web` gives 404 with `error.extra.lastWrite.state == "failed"`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run them and see them pass,** together with the capability parity tests (`go test ./internal/server/ -run 'Capabilit|Readme'`, `cd frontend && bun test lib/capability-types_test.ts`).
- [ ] **Step 5: Commit** `feat(helm): install a chart as the signed-in user`

### Task 5: Uninstall API

**Files:**
- Create: `backend/internal/helm/uninstall.go`
- Modify: `backend/internal/helm/sdk.go` (`releaseOps.uninstall`), `backend/internal/helm/handler.go` (prune the snapshot after success), `backend/internal/server/routes.go`, `backend/internal/audit/logger.go`, capabilities + README + `capability-types.ts` (`helm.uninstall`)
- Test: `backend/internal/helm/uninstall_test.go`

**Interfaces:**
- Route: `rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/uninstall", h.HandleUninstall)`, body `{expectRevision: int}`. A POST rather than a DELETE because it has a body and runs asynchronously.
- `releaseOps.uninstall(ctx, name string) error`, with the Global Constraints settings. `Uninstall.Run` takes no context, so add the same comment as `rollback`.
- Order:
  1. `preAccept`.
  2. `readReleaseAsUser`.
  3. `writeGuard` (read-only → 409, changed → 409, busy → 409, unreadable → 422).
  4. `canWriteStorage` for `delete` on secrets (extend it with a verbs parameter; upgrade and rollback keep `create` and `update`).
  5. `startWrite`, with kind `uninstall`.
- On success, inside the goroutine: delete the release's snapshot row (cascading to its link and check) through a new `Store.DeleteSnapshot(ctx, k ReleaseKey) error`. Failure is logged.
- Audit detail: `"revision N"`.

- [ ] **Step 1: Write the failing tests:**
  - `TestUninstall_ReadOnlyRefused`: a Flux-managed detail gives 409 `release_read_only`, and `uninstall` is never called.
  - `TestUninstall_SelfRefused`: the local self release gives 409 `release_read_only`.
  - `TestUninstall_ChangedRefused`: `expectRevision` 2 against current 3 gives 409 `release_changed`.
  - `TestUninstall_NeedsDeleteOnSecrets`: SSAR denies `delete` and allows create and update. The response is 403.
  - `TestUninstall_RemovesSnapshot`: after success the store fake has no snapshot for the key.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run them and see them pass,** together with the capability parity tests.
- [ ] **Step 5: Commit** `feat(helm): uninstall a release as the signed-in user`

### Task 6: Frontend: repositories in Settings, and in the source picker

**Files:**
- Create: `frontend/src/islands/HelmRepositorySettings.tsx` + `_test.tsx`
- Modify: `frontend/src/islands/SettingsPage.tsx` (mount it after Rubrik, `id="helm-repositories"`), `frontend/src/islands/HelmSourcePicker.tsx` + test (a third tab: "Repository", listing `GET /v1/helm/repositories`, and an OCI reference field), `frontend/lib/helm-types.ts`

**Interfaces:**
- Consumes: Task 3's routes.
- The settings section is a table of name, kind, URL and "Credentials: set / none", with Add, Edit and Delete.
  - The edit form has name, URL, username and password. The kind is derived from the URL scheme and shown read-only.
  - The password field is empty with the placeholder "Unchanged" when `hasPassword`. Sending it empty omits `password`, and a "Clear password" checkbox sends `""`.
  - Delete uses `ConfirmDialog`, warning that "Releases linked to this repository will be matched again."
  - Step-up on 428 is handled by `lib/api.ts` as elsewhere.
- Source picker: link `{kind: "repository", ref: String(id)}` or `{kind: "oci", ref}`. The existing Artifact Hub and URL tabs are unchanged.

- [ ] **Step 1: Write the failing tests:**
  - `edit without touching the password omits it`: the PUT body has no `password` key.
  - `clear password sends an empty string`.
  - `the list never shows a password value`: the rendered text contains "set" and not the fixture's username in the password column.
  - `picker links a repository by id`: the PUT body is `{kind:"repository", ref:"7"}`.
- [ ] **Step 2: Run them and see them fail:** `cd frontend && bun test src/islands/HelmRepositorySettings_test.tsx src/islands/HelmSourcePicker_test.tsx`.
- [ ] **Step 3: Implement** (Tailwind theme tokens only, all calls through `lib/api.ts`, no browser check in render).
- [ ] **Step 4: Run them and see them pass.**
- [ ] **Step 5: Commit** `feat(helm): manage chart repositories in Settings`

### Task 7: Frontend: install page and uninstall

**Files:**
- Create: `frontend/src/pages/helm/install.astro`, `frontend/src/islands/HelmInstall.tsx` + `_test.tsx`, `frontend/src/islands/HelmUninstall.tsx` + `_test.tsx`
- Modify: `frontend/lib/constants.ts` (Helm nav: add `{ label: "Install chart", href: "/helm/install" }`), `frontend/src/islands/HelmReleases.tsx` (an "Install chart" link), `frontend/src/islands/HelmReleaseDetail.tsx` (an Uninstall button, hidden when read-only), `frontend/src/lib/use-helm-progress.ts` (`kind` gains `"install" | "uninstall"`; done conditions below), `frontend/lib/helm-types.ts`

**Interfaces:**
- Consumes: Tasks 4–5, `ConfirmDialog`, `YamlEditor` and `useHelmProgress`.
- The install page is one form:
  - Source: Artifact Hub search (the existing endpoint), a repository and chart name, or an OCI reference or public repository URL plus a chart name.
  - Version: from `/charts/versions`, newest first.
  - Namespace: the namespace picker, starting on `DEFAULT_NAMESPACE` and adopting the selected one through `useAdoptSelectedNamespace`.
  - Release name: defaults to the chart name.
  - Values: `YamlEditor`, prefilled from `/charts/defaults` when the version changes.
  - Preview shows the masked manifest and notes. "Install" is enabled only when the previewed inputs equal the current ones (the Phase 3 rule), and it sends `chartDigest`.
  - After the 202, the page goes to `/helm/<ns>/<name>?installing=1`, where the detail page polls.
- Progress done conditions:
  - Install: the GET returns the release with `revision >= 1` and a non-`pending-*` status. A 404 whose `lastWrite` for `install` is `failed` ends it with "Install failed: <message>".
  - Uninstall: the GET answers 404 → done, then go to `/helm`. A `lastWrite` of `uninstall` that is `failed` ends it with "Uninstall failed: <message>".
- Uninstall uses `ConfirmDialog` with `typeToConfirm={name}`, `danger`, and the message "CustomResourceDefinitions and PersistentVolumeClaims usually survive an uninstall; remove them separately if you no longer need them." It sends `expectRevision`.

- [ ] **Step 1: Write the failing tests:**
  - `install is disabled until a preview matches the inputs`: editing values after a preview disables Install.
  - `install posts the previewed digest`.
  - `a 409 release_exists shows its message and keeps the form`.
  - `uninstall needs the typed name and sends expectRevision`.
  - `uninstall progress ends on 404 and leaves for /helm`.
  - `install progress ends with the failure from a 404's lastWrite`.
  - Each test waits for the enabled button before clicking (see the Phase 3 CI flake: the button exists before its preview lands).
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run them and see them pass,** then run the repo-wide checks in Global Constraints.
- [ ] **Step 5: Commit** `feat(helm): install charts and uninstall releases from the UI`
