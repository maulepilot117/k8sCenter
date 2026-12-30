# BYOAI launch qualification

Keep AI off until the candidate passes the applicable gates. A CI pass alone
does **not** authorize provider spend, production access or public release.
Use a clean checkout and collect all results against the same full commit.

## Prepare an installation

For the optional pilot, see [Monitor identities, events and collection](byoai-monitors.md).
For opt-in memory, see [Knowledge and sharing](byoai-knowledge.md).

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
Use a single backend with no overlap on replacement. The AI-enabled chart
uses `Recreate` so one process can cancel all active requests. Schedule
upgrades for a window when the backend can be briefly unavailable.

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
  events, threads, plans and saved knowledge, including key rotation headroom. Audit,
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

## Find AI in the navigation

Select **AI** below **Overview** in the left rail to open **Workspace**.
On a phone, open the navigation drawer first. Use the **AI assistant**
button in the top bar to chat without leaving the current page.
Disabling AI hides both the AI section and the assistant button.

- **Workspace** starts a conversation. **Investigations** reopens saved threads.
  On governed clusters, expand **Optional features** to access memory, remote
  tools and workflows. Existing bookmarks to `/ai/workflows` still work.
- **Operations** shows your account-wide usage. Activity covers only the
  selected cluster.
  Open **Monitors** when monitoring is available. Existing monitor bookmarks
  use `/ai/monitors`. Creating a monitor requires separate activation and
  scoped authority. Use **Approvals** for pending requests.
- **My Preferences** shows personal connections and shared access. Open
  **Usage and preferences** or the **Usage** tab to inspect personal usage.
- Administrators manage connections and model sharing in **AI Settings**.
  Open **Operations → Governance** (`/ai/operations#governance`) for routing,
  grants and consent, budgets, retention, diagnostics and audit. **Show optional
  features** reveals Agents, Tools and Workflows. Opening the editors grants
  no additional access.

## Connect and choose a model

1. Select the cluster. If someone has shared a model with you, use
   **My Preferences** to select it. Otherwise an administrator can use
   **AI Settings → Add connection** or reuse a saved provider.
2. Check the endpoint, select a listed model where available or enter its
   exact ID. For a private host, first complete steps 1 and 2 under
   [Local model servers](#local-model-servers). Selecting a model checks
   metadata without sending an inference prompt. Only run paid tests
   explicitly. Gateway-only policy still applies to LiteLLM and OpenRouter.
3. In **Access**, leave the user list empty for yourself or enter user IDs.
   **Use this connection** bills the connection owner's account.
   **Require personal key** bills each user's credential on that gateway.
   Users add their key in **My Preferences**. Check the displayed destination,
   payer and scope before choosing **Use model**. This saves your default.
4. Open **Workspace** and send a question. Chat transfers your conversation
   and assistant instructions to the selected destination. With authorized
   summaries enabled, investigations can also send resource identity, status,
   dependency counts and event summaries within your Kubernetes permissions.
   Keep secrets out of messages. Raw logs and manifests are excluded. A
   separately authorized log excerpt requires explicit selection. Kubernetes
   changes still require review and approval.

### Troubleshoot selection

| Reason or status | Next step |
| --- | --- |
| `model_auth` | Check which credential pays and update that saved key. |
| `model_id` | Check the exact model or deployment ID and whether this account can use it. |
| `model_trust` | Have the operator verify the approved HTTPS destination, pinned address, TLS chain and provider binding. |
| `model_metadata` | Check reachability from the backend and model listing permissions. |
| HTTP 403 or 409 | Recheck the cluster, owner, audience, permissions and saved revision. Refresh before retrying. |
| `ai_unavailable` or a failed policy lookup | Restore service and policy access. Never assume a cluster has no rules because a lookup failed. |
| `ai_paused` or `ai_rate_limited` | Check Operations for a pause or capacity pressure before retrying. |
| `ai_thread_quota` or `ai_content_quota` | Check saved conversations or retained content and review retention before deleting anything. |

## Review a model after upgrading

Upgrading keeps existing access rules in force. On a new installation
without grants, connect a provider and select a model in **AI → AI Settings**.
An existing cluster with grants continues to require them.

1. In **AI → Operations → Governance**, select the existing model and agent on the
   intended cluster. Choose **Review simpler setup**. The comparison
   reuses the saved connection. It makes no model call and needs no key entry.
2. Compare the destination, audience, data, tools, resource UIDs, approval
   behavior, expiry and spending windows. Leave all options unchecked to
   keep the existing restrictions. A Deployment recreated under the same
   name has a different UID. Deny rules and Kubernetes RBAC still apply.
3. Where available, review each optional change separately. Workload
   summaries can go to the selected default without another prompt.
   A wider target list stays within the parent grant. Allowing a read-only
   investigation without an active window does not remove any active cap
   or reset prior spending. Higher-level limits cannot be waived here.
   An expired window otherwise requires renewal. Kubernetes changes still
   require approval.
4. Confirm every selected change, then choose **Apply simpler setup**.
   Reload if the comparison expires, settings change or the result is
   uncertain. Reopen the workload to use the current policy revision.
   Check the audit history for `model.simplify` or `model.restore`.
5. To undo, choose **Review previous setup** on that model, verify the
   comparison, confirm each item and choose **Restore previous setup**.
   This cannot reactivate a revoked key. Replacing the cluster policy in
   the advanced grants editor clears all reviews for that policy.

Keep migration 67 and its receipts when rolling back the application.
With writers stopped, the offline command `go run ./cmd/rollback-ai-policy
-from 67` in `backend` can remove the schema only if there are no reviews
or receipts. Do not delete history to permit a downgrade.

## Set up a shared model with advanced controls

Select the intended cluster and open **AI → Operations → Governance**.
The **AI setup** checklist appears for incomplete governed setups. Use
**Review readiness** to recheck an already configured setup. A saved shared
connection stays on the server. You can reuse it without entering the key
again or enabling personal credentials. These steps apply to governed models.

1. Choose **Find models → Fetch models** in Routing. This contacts the
   provider for a catalog with the saved credential. It sends no prompt.
   Select the exact approved model. Unsaved choices last only on this page.
2. Choose **Set limits**. Check existing windows before creating a budget.
   The example fills empty fields for five calls over 24 hours. Review the
   values before saving. All applicable windows must cover a reservation.
   Creating a second budget cannot relax a tighter limit.
3. Choose **Choose access**. For a first investigation, keep **Read-only
   investigation**, **Only me**, strict consent and the 30-day expiry.
   Browse namespaces and check one Deployment. A guided save checks the
   current UID and your read access directly with Kubernetes. Reselect the
   resource if its identity changes. Review who can send which
   fields and save the grant. Existing grants can have multiple assignments.
   Review the effect on other assignments before changing shared rules.
4. Choose **Verify model**. Reuse verified observations when available.
   **Review test** shows the fixed synthetic prompt, destination and limits.
   **Approve and run once** may incur a provider charge. Only an administrator
   covered by the grant can approve. Cancel or let the confirmation expire
   to skip the call. If the result is uncertain, check usage and audit
   records before retrying. Missing usage can retain the full reservation.
5. Choose **Check access**. This checks your current eligibility, model,
   interactive or shared worker and available budget without sending a prompt.
   The model picker checks up to 32 assignments and 128 target reads. Choose
   a listed assignment if yours falls outside those limits. When the budget
   fits the smallest request but falls below the agent's byte limit, check
   the actual transfer size in the preview before approving. Open the selected
   Deployment, choose **Investigate with SRE** and verify the agent and
   model match your selection. Review the proposed transfer before allowing
   it. **Review change with AI** uses live state and a description of the
   proposed change. It excludes draft YAML and grants no apply permission.

| Connection | Model selection and verification |
| --- | --- |
| Anthropic, Gemini | Fetch the catalog. The test needs usable limits for the selected model. Import a report if metadata is insufficient. |
| OpenAI | Fetch up to 400 model IDs and import a verified report. If the list is partial, enter the exact approved ID manually. |
| Ollama, LM Studio, vLLM | Choose a verified model for the current connection revision or enter the exact model ID and follow **Operator instructions** in Routing. |
| Azure OpenAI, Bedrock, Vertex AI, LiteLLM, OpenRouter, custom compatible endpoints | Enter the approved model or deployment ID manually and import a verified report. |

#### Local model servers

1. In **Connections**, select the provider. The backend needs a reachable
   HTTPS base. For [LM Studio](https://lmstudio.ai/docs/developer/openai-compat)
   and [vLLM](https://docs.vllm.ai/en/latest/serving/openai_compatible_server/)
   include the API version, typically `/v1`. For [Ollama](https://docs.ollama.com/api/chat)
   omit `/api/chat` and [disable cloud features](https://docs.ollama.com/faq).
   If the host only provides HTTP, put TLS in front of it. Restrict access to
   the proxy and check the return path from the host to the backend pod.
2. Before saving a private connection, have the installation operator
   configure [destination trust](../../backend/internal/ai/README.md#destination-policy)
   in `ai.destinationsSecret`. Keep the dedicated API token in a password
   manager. Save it in the connection once. Replacing the connection changes
   its revision and invalidates previous approvals.
3. For ordinary setup, return to [model selection](#connect-and-choose-a-model).
   The remaining instructions apply to advanced governed deployments.
   Under **Routing**, select a verified model or type its exact ID using
   forward slashes for provider paths. Ollama requires an approved private
   destination and a bare local name with an optional tag like `demo:latest`.
   The list comes from imported reports. Opening this page
   sends no request to the model host. Expand **Operator instructions**.
   The report and approval templates contain placeholders and do not grant
   access. Verify the endpoint and credentials independently. Use synthetic
   prompts with no cluster data. Check the loaded context size on the host.
4. Import the verified report and merge the exact route into
   [investigation approvals](../../backend/internal/ai/README.md#private-investigations)
   in `ai.investigationBindingsSecret`. Preserve other entries and use the
   credential digest only. Restart the backend and refresh Governance.
   Select **Check access** after configuring a budget and grant. If the
   operator changes the token, repeat verification for the new revision.

An installation operator can [import verified model observations](../../backend/internal/ai/README.md#import-verified-model-observations)
for the exact connection revision. A streaming test does not verify tool
support. For log troubleshooting, stage a compatible custom agent revision
in advanced grant editing, verify tool support and publish it in **Agents**.
Select an authorized single-container Pod and review log disclosure.

People using a shared model can open **AI → My Preferences → Connections** to
see shared access and open the AI workspace. Select the granted model there.
Personal keys are optional and require a connection that allows them.

## Read Operations

Administrators can refresh **Operations → Governance → Diagnostics**. The audited
`GET /api/v1/ai/admin/operations` snapshot reports installation totals and
local backend measurements. A recent poll in `lastWorkerAt` can come from any
worker pool. Setup requires a shared or interactive poll within the last
minute in `lastInteractiveWorkerAt`.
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
Database tests exercise duplicate suppression for 100 synthetic alerts,
real monitor admission during a pause, device revocation and gradual
recovery. The enabled browser pass checks global pause and resume, a
second account's denial and ordinary Kubernetes reads during a pause.
Check fresh setup, upgrade and restore, private provider selection and
shared gateway billing in the same run. The isolated recording fixture
selects a local model and exercises a real worker with synthetic content.
Verify the provider call count and the screened answer after reload.

### Operate monitors

1. Open **AI → Operations** at `/ai/operations` for the selected registration.
   Use **New monitor** with the identity, grant, target UID and budget
   approved by the operator. Events are the default. An alert link can
   prefill context. It cannot grant access or subscribe to an alert feed.
2. Confirm the fields and destinations, preview the draft, check the
   resolved agent, route, expiry and maintenance window, then activate.
   Open a held transfer to review its exact prompt before approval. Each
   run needs its own consent when review is required.
3. Refresh to check recent activity. The overview is personal to this
   account and cluster. Usage totals cover the account across clusters.
   Administrator pressure readings describe the installation. A missing
   provider observation means no recent result is available. The page
   never probes a provider. Treat stale or missing input as unknown.
4. Each refresh checks up to eight monitor revisions within three seconds.
   Run metadata stays hidden if current authority cannot be confirmed.
   Inspect an individual monitor to recheck it. The overview lists up to
   20 recent findings and audit outcomes, 256 active jobs and the most
   recent 100 canceled or expired jobs created within 24 hours, filtered
   to this registration. Counts can be partial. Open a finding to start
   a fresh investigation. Review the evidence and approve any changes
   separately under your own account.

### Emergency pause

An installation administrator selects **Global pause** and confirms.
The action covers every cluster and persists across restart. It interrupts
in-flight requests before the database transaction finishes. Even a failed
attempt can interrupt a request. Refresh to confirm durable state before
retrying. Pause leaves ordinary management and read access available.
It cannot recall a submitted write or provider transfer. The confirmation
lists up to 50 operation IDs across the installation, prioritizing running
and uncertain changes. Reconcile these with the initiating owners' receipts
and the audit log. Treat unavailable receipts as unknown.

Use **Resume AI** after remediation. Canceled jobs stay canceled.
Background dispatch waits for fresh pressure measurements and ramps up
gradually. The corresponding API uses `GET /api/v1/ai/operations`,
`GET /api/v1/ai/findings/{jobId}` and authenticated admin POST requests
with an empty JSON object to `/api/v1/ai/admin/pause` or
`/api/v1/ai/admin/resume`.

### Remote tools

Follow the [remote MCP tool pilot](byoai-mcp.md) for registration, personal
credentials, single-use approval, quarantine and recovery.
Use the [workflow guide](byoai-workflows.md) to publish a typed adapter,
chain reviewed reads and control each step under a shared time budget.
The optional [Deployment simulator](byoai-remediation.md) replays recorded
observations. The [remediation canary](byoai-remediation.md#remediation-canary)
is locked on installed systems pending independent approval. Turning on the
canary request alone grants no write access.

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

Use the [v2 monitor alert workload](../../scripts/ai-load/README.md)
with a newly reviewed manifest pin. Verify the 100 HTTP deliveries against
the deployed event endpoint and the matching durable monitor job.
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

To restore the previous navigation, pause admissions and drain or cancel
in-flight work. Preserve uncertain dispatches and receipts. Restore the
previous schema-compatible application and UI together. This navigation
change requires no database downgrade. Retain keys, rules, budgets and
history. Verify admin and viewer access plus ordinary Kubernetes reads before
resuming. If a compatible release is unavailable, keep AI disabled.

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
   migration 65 with writers stopped, set `KUBECENTER_ROLLBACK_DATABASE_URL`
   and run `go run ./cmd/rollback-ai-policy -from 65` from `backend`.
   The downgrade to 64 refuses any waiting interactive job or automatic
   consent record. Preserve those records. Verify a clean version 64
   before continuing with `-from 64`.
   The downgrade to 63 refuses simulation records or simulation audit
   history. Verify a clean version 63 before continuing with `-from 63`.
   The downgrade to 62 refuses workflow revisions, runs and workflow
   audit records. Verify a clean version 62 before continuing with `-from 62`.
   The downgrade to 61 refuses any MCP review, credential, preview or MCP
   audit record, even a registry read. Preserve these records. Only continue
   with `-from 61` after verifying a clean version 61 on the isolated copy.
   The downgrade to 60 refuses retained annotations and specialists with
   changes or dependencies. Keep the current backend to read or rotate
   annotated shares. A further downgrade to 59 refuses retained knowledge, tombstones and knowledge
   audit records. Unset the variable after the drill.
   Preserve the guard and restore the tested backup if necessary.
5. Attach the clean revision, environment, profile, migration head, build
   results, provider coverage, measured ratios, gaps and pilot and rollback
   outcomes. Exclude credentials, identifiable infrastructure, raw tool logs
   and conversations. Each report covers one mode. Require all modes and
   separate pilot and rollback sign-off. Repeat failed gates before resuming.

## Investigation model timeouts

Set these environment variables on the backend using positive Go durations
such as `15s` or `5m`. Restart the backend after changing them.

| Backend variable | Default | What it limits |
| --- | --- | --- |
| `KUBECENTER_AI_MODELCONNECTTIMEOUT` | `15s` | Initial DNS checks, then a separate window of the same length shared by DNS revalidation, TCP connection and TLS handshake. |
| `KUBECENTER_AI_MODELFIRSTRESPONSETIMEOUT` | `300s` | Time from final authorization on the verified connection to the first response body byte. Headers alone do not reset this deadline. |
| `KUBECENTER_AI_MODELIDLETIMEOUT` | `120s` | Maximum gap between reads that return body bytes. Each such read restarts the timer. |

For a local model with a slow cold start, adjust the first-response timeout.
A stream that keeps making progress can run until the earliest applicable
run, session, scope or consent deadline. Cancellation still interrupts it.
These settings leave setup probes, discovery, identity exchanges and MCP
calls on their existing limits.

### Investigation output and progress

In **Operations → Governance → Show optional features → Agents**, edit a custom agent’s **Output token limit**.
Set it to `0` for automatic sizing or choose 1–16,384 tokens per response.
Automatic sizing requests 4,096 tokens for LM Studio and 1,024 for other
providers. Existing agents without a saved value use automatic sizing.
The effective limit never exceeds half the verified model context. The
remaining context is reserved for input, including evidence. A larger
output limit leaves less room for input and can increase generation time.
Save a draft. In Cluster grants, stage access for the next revision and verify the model before publishing.

The assistant shows progress as the worker collects evidence, requests a
model response and prepares an answer. Progress events contain no model
text. Only complete, screened output is released. If the provider reports
an output limit, the thread shows the effective request limit and closes.
Start a new investigation with a narrower question or raise the limit.
Increasing the active-time limit alone cannot resolve output truncation.

Each successful tool read is reused for the same tool and target within
one question. An incomplete dependency graph stays marked incomplete.
When all eligible targets have been read, that tool is omitted from the
request. A follow-up can request fresh evidence within the same grant
and remaining run budget.

### Agent execution time and workload defaults

In **Operations → Governance → Show optional features → Agents**, set the optional active-time limit to `0` for
no agent cap or choose 1–900 seconds. Built-in agents and new drafts default
to zero. Published custom revisions keep their saved limits. The clock runs
during queueing, evidence collection and model calls. It pauses during
approval review and while waiting for a follow-up. Switching agents can
narrow the remaining allowance but cannot reset it.

A preview and its consent last at most 15 minutes from preview creation.
Complete and paused runs release their slot after 15 minutes of inactivity.
Each job is bounded by the session, grant, applicable memory expiry and
24-hour queue limit. Budgets, tool limits, worker concurrency and Stop still
apply. After an uncertain outcome, inspect usage before trying again.

1. Open **Operations → Governance → Cluster grants → Default agents**. Choose a published
   assignment for each investigation type. For a Pod or Deployment, choose
   **Workload investigations** and an agent with the dependency graph tool.
2. To let that assignment send read-only workload evidence without a prompt,
   select **Allow read-only workload investigations without approval**.
   This is optional. Review the destination, audience and exact targets first.
   The permission covers the question, instructions, conversation, dependency
   counts and allowed Deployment status, including follow-ups. Keep it off
   when users need to inspect each export.
3. Choose **Save defaults**. Start a new investigation from an allowed
   workload and check the selected agent and model. Reopen the picker after
   a policy change. Changing policy revision can invalidate existing threads.
4. To restore approval prompts, clear the checkbox and save. Select **No
   default** to reset a shortcut. Existing approval rules continue to cover
   ordinary chat and all other assignments. Logs, attached memory, monitor
   runs and writes do not receive automatic approval from this option.

A missing or incompatible grant cannot be fixed by selecting a default.
Check model eligibility, the published agent revision, read access, the
resource UID and the cluster registration. A default grants no new Kubernetes
permissions. All requests still pass the same dispatch and accounting checks.
