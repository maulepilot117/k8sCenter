# BYOAI launch qualification

Keep AI off until the candidate passes the applicable gates. A CI pass alone
does **not** authorize provider spend, production access or public release.
Use a clean checkout and collect all results against the same full commit.

## Prepare an installation

For the optional event-driven pilot, see [Monitor identities and events](byoai-monitors.md).

Start with the [Homelab example](../../helm/kubecenter/values-homelab.yaml.example).

```yaml
ai:
  enabled: false
  profile: homelab
  contentQuotaMiB: 256
```

With the switch off, check for absent AI navigation, a 404 from the AI API,
no worker deployment and no private worker listener. Ordinary sessions,
dashboards, diagnostics and YAML operations must still work. Expiry and
audit maintenance continue without provider credentials.

Before enabling a disposable pilot, follow the [backend guide](../../backend/internal/ai/README.md)
for PostgreSQL, the dedicated encryption key ring, route restrictions,
mutual TLS, network policies and service identities. Review the Helm diff
and apply upgrades manually. Keep the same profile and quota on every
backend. Homelab has one shared slot and a queue limit of 20.

- Back up the database and retain all key versions separately. Rehearse
  restoring both. Migration 000056 locks job, event, thread and plan tables
  while it counts existing ciphertext and installs accounting triggers.
  Schedule a maintenance window even when AI is disabled.
- The AI pool takes at most one third of the backend connection budget,
  capped at 16 and respecting the ordinary pool minimum. If fewer than two
  AI slots fit, AI stays unavailable. For example, a maximum of 10 with an
  ordinary minimum of 2 gives 7 ordinary and 3 AI connections. Budget for
  all backend replicas and other database clients.
- Set `ai.contentQuotaMiB` or `KUBECENTER_AI_CONTENTQUOTAMIB` in MiB.
  Zero selects 256 MiB on Homelab and unlimited on Standard and Enterprise.
  The installation shares a transactional limit for encrypted job inputs,
  events, threads and plans, including key rotation headroom. Audit,
  receipts, settings, agent definitions and credentials are outside it.
  Monitor physical disk, WAL, indexes and backups separately.
- Growth beyond the limit fails with SQLSTATE `KC056`. Audited requests
  surfacing this error return HTTP 507 with reason `ai_content_quota`.
  Preserve audit and use normal deletion or expiry. Lowering the limit
  preserves existing records and may immediately block growth. Maintenance
  expires overdue jobs even without workers. After 30 days from creation it
  removes terminal job content in batches of up to 100 jobs and 500 events
  per sweep, retaining replay and consent identities. Check usage again
  before resubmitting. An investigation that hits the cap while saving
  evidence or a reply stops. A provider call may already have been billed.
  Check usage before starting another investigation. Never truncate
  accounting tables.

## Read Operations

Administrators can refresh **AI Settings → Operations**. The audited
`GET /api/v1/ai/admin/operations` snapshot reports installation totals and
local backend measurements. A recent poll can come from any worker pool.
Check individual worker deployments and leases before diagnosing a missing
worker. A busy worker can renew without polling. Provider counts include
failures and uncertain outcomes among the last 100 dispatch outcomes within
15 minutes. If the snapshot fails, check the audit sink and database first.

The backend samples Linux procfs and installation node conditions every
15 seconds. CPU and memory percentages describe the backend host. Process
CPU is a share of host capacity and process I/O totals start at launch.
The DB p95 includes pool wait across up to 20 recent probes taken three
seconds apart. These probes and node checks share a two-second poll timeout.

Three successive readings above 85% CPU busy, below 15% memory available,
above 20% I/O wait or above 500 ms DB p95 pause background claims.
Kubernetes pressure, missing input or an observation older than one minute
pauses them immediately. Freshness measures successful API observation,
not node heartbeat age. Check node readiness, API access and procfs.
An incomplete list or more than 128 nodes also suspends background work.
After five healthy samples the scheduler allows one background claim per
fresh sample. After ten it restores normal limits. Check interactive work
independently. Tune defaults against the approved ARM64 evidence before
enabling a profile.

## Collect evidence

Run from the repository root. Use a private output directory outside the
checkout and retain the versioned JSON even on failure.

```bash
export AI_EVIDENCE_DIR="$(mktemp -d)"
AI_TEST_CONTEXT_ALLOWLIST=kind-byoai21-ci,kind-byoai21-peer \
  bash scripts/test-ai-launch.sh --mode ci
```

Use an isolated runner with local Docker, kind v0.33.0, kubectl, Helm 3,
Python 3.10+ with PyYAML, Go from the backend module, Bun from
`.bun-version`, Node and Chromium. Follow the
[AI launch job](../../.github/workflows/e2e.yml) for dependencies.
Build chart dependencies, install frontend and E2E dependencies and leave
ports 8080, 8000 and 5173 free. The harness creates both named clusters
and a loopback PostgreSQL container. It refuses existing clusters. If
interrupted, verify which fixtures this run created before removing them.

CI runs named security, concurrency, pressure and admission tests, checks
recorded synthetic traffic, renders the chart, builds both Linux architectures
and runs every AI Chromium spec without retries. It exercises overlapping
resource names across two clusters and checks denial before collection.
Browser outage states and administrative writes use simulated AI endpoints.
Ordinary reads and the disabled backend are live in the disposable fixture.
A second backend starts with AI enabled on an empty database and workers
off. Check its real Operations endpoint, admin panel and viewer denial.
Database tests exercise duplicate suppression for 100 synthetic alerts.
Repeat with real monitors in the monitoring release.

### Credentialed integrations

Obtain explicit spend approval for dedicated test accounts. Follow the
[manifest and budget instructions](../../backend/internal/ai/README.md#credentialed-release-check).
Keep credentials and the manifest out of source control and logs. After
setting the secret variables, invoke the wrapper once for the whole matrix.

```bash
KUBECENTER_AI_SMOKE=dedicated-test-only \
  bash scripts/test-ai-launch.sh --mode providers
```

Require all 12 routes to stream successfully. Check OpenAI, Anthropic,
Gemini, Azure OpenAI, Bedrock, Vertex AI, Ollama, LM Studio, vLLM,
OpenRouter, LiteLLM and custom independently. Missing native coverage
blocks promotion even when a gateway works.

### Matched ARM64 trials

Provision an authorized disposable three-node ARM64 environment and a
separately reviewed local adapter as specified by the
[fixture contract](../../scripts/ai-load/README.md). Pin hardware profile,
images, requests, limits, dataset, workload and recording provider trace.
Set `AI_TEST_CONTEXT`, `AI_TEST_CONTEXT_ALLOWLIST`, `AI_LOAD_FIXTURE`
and the independently verified `AI_LOAD_PIN`. Run on native ARM64.

```bash
bash scripts/test-ai-launch.sh --mode arm64
```

Run 24 hours off and 24 hours on. Require complete telemetry and scenarios,
at least 1,000 successful reads per operation per trial, positive baselines
and list and get p95 ratios each ≤1.10. Reject any ordinary read error,
new OOM kill, duplicate write, queue depth above 20 or quota overrun.
Incomplete or stale measurements block release. Virtual-clock tests and
cross-compilation provide no hardware measurements.

## Pilot and rollback

1. Verify the disabled installation, then allow one synthetic route. Test
   revocation, replay, budget exhaustion and cross-cluster denial.
2. Obtain explicit pilot approval. Enable read-only access for participants,
   then advisory access. For level 3 require nominated namespaces, an
   approved dry-run and a verified disposable deployment. Keep level 4 off.
3. Rehearse incident rollback. Pause dispatch, revoke affected revisions,
   cancel unsubmitted jobs and inventory submitted changes by receipt.
   Stop workers and disable AI. Keep keys and database intact. Verify
   ordinary activity and zero new provider calls. Reconcile uncertain
   changes individually. Never automatically undo workloads.
4. Prefer a forward repair. Only on a restored, isolated copy at clean
   migration 56 with writers stopped, set `KUBECENTER_ROLLBACK_DATABASE_URL`
   and run `go run ./cmd/rollback-ai-policy -from 56` from `backend`.
   The downgrade refuses a changed ceiling, erased job payloads or a
   retained thread with a terminal quota marker.
   Preserve the guard and restore the tested backup if necessary.
5. Attach the clean revision, environment, profile, migration head, build
   results, provider coverage, measured ratios, gaps and pilot and rollback
   outcomes. Exclude credentials, identifiable infrastructure, raw tool logs
   and conversations. Each report covers one mode. Require all modes and
   separate pilot and rollback sign-off. Repeat failed gates before resuming.
