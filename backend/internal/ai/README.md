# AI export policy

The policy API checks eligibility. It never contacts a provider or grants user consent.
The routes are off by default. Enabling them requires `KUBECENTER_AI_ENABLED=true`,
PostgreSQL and exactly one dedicated key source. Use `KUBECENTER_AI_KEYFILE`
for rotation or `KUBECENTER_AI_ENCRYPTIONKEY` for a single version 1 key.
To disable AI, turn the flag off and keep the schema. See the
[migration notes](../store/migrations/NOTES.txt) for an offline downgrade.

Migration 62 adds [reviewed remote MCP reads](../../../docs/runbooks/byoai-mcp.md).
The separate registry keeps remote calls out of native tool collection.
Use `/api/v1/ai/admin/tools/mcp` for history and approval. The review must
include the current policy's `bindingId` and `generation`. Disable with
`POST /api/v1/ai/admin/tools/mcp/{id}/disable`. Authorized users list
`/api/v1/ai/tools/mcp`, set or delete `/{id}/credential`, then POST to
`/{id}/preview` and `/{id}/invoke` with explicit single-use consent.
Audit entries use the `mcp.` prefix and exclude credentials and payloads.

Migration 63 adds [declarative workflows](../../../docs/runbooks/byoai-workflows.md).
The `workflow` package compiles a versioned list of approved reads and
validates the typed input and output of each step. No native collector
or agent may invoke a workflow. Under `/api/v1/ai`, administrators POST
`{bindingId, generation, definition}` to `/admin/workflows/test` for a
synthetic run or `/admin/workflows` for publication. Users start an active
revision via `POST /workflows/{id}/{version}/start`. Run history and detail
are available under `/workflow-runs`. Each control or preview POST to
`/workflow-runs/{run}/{action}` requires the current epoch. Invocation
also requires explicit consent, nonce and digest. The server derives the
arguments from the pinned definition and encrypted prior outputs.

Migration 64 adds [simulation-only scale-up trials](../../../docs/runbooks/byoai-remediation.md).
When enabled, an administrator who owns an active Deployment monitor can
POST `{generation, revision, limits, observation, asOf}` to
`/api/v1/ai/admin/monitors/{id}/simulate`. The backend binds the monitor
identity and target, evaluates the operator recording and returns
`{id, trial}` with a predicate trace. This route has no execution mode.

Administrators read `GET /api/v1/ai/admin/policies` for the selected cluster and
send the complete replacement to `PUT /api/v1/ai/admin/policies`. Keep the returned
`clusterId`, `generation`, `bindingId` and `revision`. A conflict requires a fresh
read. Use a fresh UUID as `operationId` for each update and reuse it only for
identical retries. An empty `grants` array revokes all routes for that registration.

## Settings

For the [operator walkthrough](../../../docs/runbooks/byoai.md#connect-and-choose-a-model),
start in AI Settings or My Preferences. `GET /api/v1/ai/me/models` supplies
the authenticated catalog and governed state for the selected cluster.
An unavailable catalog must never enable a simpler access path. Connection
owners manage the audience, payer and evidence scope. Personal defaults
do not confer access to another user's key or to Kubernetes resources.

Operations exposes personal usage. The Governance panel requires both an
administrator session and an administrator overview for the current cluster.
Admin routes enforce authorization independently of the UI. Optional editors
do not activate monitoring, publish tools, share memory or issue inference
requests when opened. Existing policy, expiry, budget and approval checks
continue to apply when the editors are hidden.

`GET /api/v1/ai/me/settings` lists eligible model and agent choices for
the current user and cluster. It checks current Kubernetes access, agent
publication and routing policy. It returns the effective fields, tools,
level, profile, strict mode and expiry for each choice. A request checks
up to 32 choices with a target read budget of 128. When `incomplete` is
true, additional choices may exist. To recheck a selection, send the
`grantId` and optional `assignmentId` to `POST /api/v1/ai/capabilities`.
The selection grants no consent. For a contextual picker, supply the exact
resource pin in `X-AI-Target` and its registration generation in
`X-AI-Generation`. The result includes only choices covering that pin.
Send the choice's `policyRev` when starting an investigation. A changed
revision requires a fresh selection.

`GET /api/v1/ai/admin/models` returns the installation's `gatewayOnly` flag
and a `capabilities` list of up to 256 recent capability snapshots
on current shared connections. Missing observations remain null. A snapshot
alone does not authorize an agent or make a model eligible.

## Evidence projection

The backend calls `Project` with a current policy decision and a trusted
collector's source descriptor. It requires the same scope, an observation
inside the permitted time window and an explicit field grant. For Kubernetes
data the target must match a pinned resource, namespace, name and UID.
Projection grants no additional read or export permissions.

| Profile | Eligible fields when granted |
| --- | --- |
| Restricted | `metadata` (identity only), `status` (health counters or Pod phase), `metrics`, `event`, `check`, `graph` |
| Balanced | Restricted fields plus `workload`, `diff` and up to 16 KiB of `logs` |
| Extended | Balanced fields plus up to 64 KiB of `logs` and up to 32 individually named ConfigMap fields such as `configMap.data.theme` |

Object inputs are Kubernetes JSON. Workload fields are limited to selected
counts, container names and CPU or memory quantities. A diff requires
both `before` and `after` objects for the same target and a grant for each
selected field. Graphs contain aggregate counts. Logs require Pod
`get` access on the `log` subresource. Secret contents, annotations, arbitrary
labels, environment variables, container arguments and binary data are excluded.

Text sources require explicit fields of their own. These are `prompt`,
`paste`, `instructions`, `tool`, `error`, `memory`, `output` and `attachment`.
Tool results also require an approved tool ID. Only plain-text attachments
are supported. Mandatory inspection blocks suspicious or undecodable text
in every profile. Detection is heuristic and can reject benign text or miss
unrecognized credentials. Treat even accepted output as untrusted data.

Pass the entire logical message to `ProjectStream` in at most 4,096 chunks.
Buffer at most 1 MiB at collection, including all fragments. Nothing is
released until inspection succeeds. Partial text and oversized payloads
are rejected in full. A partial graph aggregate retains its incomplete
state. A smaller scope byte budget caps the projected content.

Keep the full evidence record on the server. Send only approved content
and explicitly selected public fields to consumers. For derived results,
supply all contributing evidence records. The result carries up to 128
distinct ancestor IDs and inherits any incomplete or truncated state.
Recheck authorization for every source before reuse. These checks are
exercised in memory here. Provider, storage and UI integration follow later.

## Managing connections

The backend stores connection settings and encrypted credentials. Creating,
listing and checking eligibility perform no provider requests. Only the
[consent and dispatch path](#consent-and-dispatch) may send model input.

| Collection | Who can write | What to send on POST |
| --- | --- | --- |
| `/api/v1/ai/admin/connections` | Administrator | `kind`, `endpoint`, optional `credential`, `trustRef` and `allowPersonal` |
| `/api/v1/ai/me/connections` | Authenticated owner | `templateId`, `templateRev` and a new `credential` |

GET lists active records. The personal list also includes shared templates
that permit personal keys. Templates omit credential status. Users cannot
override the template's provider, URL or trust policy. Use POST to create,
PUT on `/{id}` with the current `revision` to replace, or DELETE on `/{id}`
with a JSON body such as `{"revision":1}` to revoke. For POST and PUT, supply
a fresh UUID as `operationId` and reuse it only for identical retries.
The backend accepts up to 128 active shared connections and 128 personal
connections per owner. Credentials are limited to 16 KiB. Enter them only
in the credential field. Endpoints and identifiers are visible metadata.

**Replacing a shared connection without a credential clears its key.**
Any replacement or revocation removes cached models and invalidates grants
on the old revision. Editing a template also revokes its personal connections
and deletes their keys. Users must attach new keys and administrators must
grant each new connection revision. Local account deletion revokes personal
connections. For externally managed accounts, revoke personal keys before
reassigning an identity. Revocation in k8sCenter does not rotate a provider key.

Use `POST /api/v1/ai/me/connections/{id}/test` with a fresh `operationId`
and current `revision` for a local check. This confirms ownership, template
and routing policy, and the presence of a credential. It never decrypts
the key or contacts the provider. A successful check cannot establish
provider availability or acceptance of the key.

Provider identifiers are `openai`, `anthropic`, `gemini`, `azure-openai`,
`bedrock`, `vertex-ai`, `ollama`, `lm-studio`, `vllm`, `openrouter`,
`litellm` and `custom`.

### Destination policy

Public destinations require HTTPS on port 443 and public addresses. Set
`KUBECENTER_AI_DESTINATIONSFILE` to a read-only JSON file to approve exact
private destinations or identify gateways. Use normalized URLs with a
lowercase host, no default port, no trailing slash and no query or fragment.
The example uses a synthetic private address. Replace it with the approved
service address. Restart the backend after editing the file.

```json
[
  {"endpoint":"https://gateway.example/v1","gateway":true,"addresses":["10.42.0.9"]}
]
```

* `KUBECENTER_AI_GATEWAYONLY=true` requires an exact entry with `gateway`
  set to true and kind `litellm` or `openrouter`. Omit `addresses` for a public gateway.
* `KUBECENTER_AI_PRIVATEONLY=true` requires private addresses on every entry.
  Both flags can be combined. Missing required settings or an invalid file
  disable AI at startup. The file supports up to 128 entries, 32 addresses
  per entry and 1 MiB total.
* For a private CA, include its PEM certificates in the entry's `caPem`
  to replace system roots for that endpoint. Without a CA, TLS uses system
  roots. The server marks private connections with `trustRef` set to
  `internal` so removing the entry disables the route.
* The transport checks every DNS answer, rechecks before dialing a pinned
  address, verifies the TLS identity and rejects redirects. It ignores
  environment proxies. If it cannot exclude the addresses of the local
  and registered Kubernetes API servers, it refuses the request. Keep
  network egress restricted to approved providers.

## Sharing a gateway

Use one grant per route revision. For a gateway such as LiteLLM or OpenRouter,
put the destination's mandatory rules on the grant and list the permitted
agent revisions and models under `assignments`. This example is one entry in
`grants`. Replace the sample target with the exact Kubernetes object and UID.
Use the returned connection UUID and current revision for `routeId` and
`routeRev`. Only live connections with a credential can receive new grants.
Replace older placeholder route names before saving the policy.

```json
{
  "id": "854350b1-3e87-4c3f-9ced-1b325e261dc0",
  "routeId": "6e4cd492-ed87-4ee9-a9e2-8ca5e3295552",
  "routeRev": 1,
  "rules": [{
    "effect": "allow",
    "groups": ["ops"],
    "profile": "balanced",
    "namespaces": ["dev"],
    "targets": ["core/v1/pods/dev/api/1b5cfeca-fdd0-4828-9840-680a60499212"],
    "fields": ["status"],
    "tools": ["read"],
    "maxLevel": 1,
    "expiresAt": "2030-01-01T00:00:00Z"
  }],
  "assignments": [
    {
      "id": "10a303a1-eb92-4266-afb2-ba66e5392941",
      "agentId": "triage", "agentRev": 2, "model": "small"
    },
    {
      "id": "fbfa1a8a-c597-4d83-8d3c-a1d5d754b8d5",
      "agentId": "investigation", "agentRev": 1, "model": "large",
      "rules": [{"effect": "deny", "groups": ["contractors"]}]
    }
  ]
}
```

Both assignments require membership in `ops`. An operator who also belongs to
`contractors` can use only the first assignment. The destination must include a
matching allow. All applicable allow rules must agree on the profile. Their
permissions intersect, the lowest level and earliest expiration win, and any
strict rule requires strict handling. A matching deny blocks the request until
its `expiresAt` timestamp. Omit the timestamp for a permanent deny.

Send both IDs to `POST /api/v1/ai/capabilities` for a shared route.

```json
{
  "grantId": "854350b1-3e87-4c3f-9ced-1b325e261dc0",
  "assignmentId": "10a303a1-eb92-4266-afb2-ba66e5392941"
}
```

The server selects the model and agent from the grant. Even with a default
the caller must send the assignment ID for a shared route. For a single
binding, existing grants with top-level `agentId`,
`agentRev` and `model` still take only `grantId`. Use one representation per
grant. Each shared grant supports up to 64 distinct assignments, with up to
32 rules per assignment and 32 on the grant. The complete request must fit
within 128 KiB.

In **Cluster grants → Default agents**, select a published assignment for
each applicable investigation type and choose **Save defaults**. The
assignment stores a `defaultFor` list. Each purpose can occur only once per
cluster policy. Choices include `general`, `workload`, `explain-selection`,
`review-change`, `metadata`, `connectivity`, `network-policy`, `volume` and
the specialist analysis tool names. The picker preselects an eligible
default and still lets the user select another eligible assignment.

A custom agent needs the explicit `workload` designation to use the
Deployment and Pod investigation shortcut. Selecting a default leaves
approval prompts enabled. Separately enabling `autoReadWorkload` on that
assignment permits the read-only shortcut and its follow-ups without
prompts. This requires a current `policyRev`, restricted level 1 rules
limited to dependency counts and optional Deployment status, and no
workload change constraints. Clearing the workload default or editing
shared grant rules in the UI also clears the approval exception.

## Rotating encryption keys

Mount a read-only file outside PostgreSQL. Set `KUBECENTER_AI_KEYFILE` to its
path. The file is a JSON object with an integer `active` and a `keys` object
mapping positive version numbers to independent secrets of at least 32 bytes
each. The maximum file size is 64 KiB. Use high-entropy keys and never reuse
a version number with a different secret.

1. To transition from the environment key, put its exact value in `keys["1"]`
   with `active` set to 1, unset the environment key and restart the backend.
   Verify that an administrator can still read the policy. A missing or invalid
   key source at startup disables AI until the configuration is fixed and the
   backend restarts.
2. Add the new key under a higher version and keep the old keys. Publish the
   complete file atomically. Verify that the backend sees the updated mount
   before activating the new version. Avoid a Secret `subPath` mount that
   would keep the old file.
3. Increase `active` and replace the file again. The backend reloads it per
   operation and re-encrypts up to 32 grants, 32 credentials, 32 agent revisions
   and 32 combined jobs, events, threads, plans, monitors, runs and saved
   knowledge items per rotation batch. Writes and
   rotation lock the same version row. A stale writer cannot move the version
   backwards. PostgreSQL stores the version number and ciphertext only.
4. Check the write version and ciphertext tables on the primary. Wait for
   cleanup of expired and deleted records that still use the retiring key.
   For example, when activating version 2, the first query must return 2 and
   the remaining queries must show no other versions. Confirm reads succeed before
   retiring the old key from the mount. Keep recovery keys for backups that
   still contain older ciphertext under the backup retention policy.

```sql
SELECT version FROM ai_key_state WHERE singleton;
SELECT key_version, count(*) FROM ai_export_grants GROUP BY key_version;
SELECT key_version, count(*) FROM ai_credentials GROUP BY key_version;
SELECT key_version, count(*) FROM ai_jobs GROUP BY key_version;
SELECT key_version, count(*) FROM ai_job_events GROUP BY key_version;
SELECT key_version, count(*) FROM ai_agent_revisions WHERE key_version IS NOT NULL GROUP BY key_version;
SELECT key_version, count(*) FROM ai_threads GROUP BY key_version;
SELECT key_version, count(*) FROM ai_plans WHERE key_version IS NOT NULL GROUP BY key_version;
SELECT key_version, count(*) FROM ai_monitors GROUP BY key_version;
SELECT key_version, count(*) FROM ai_monitor_runs WHERE key_version IS NOT NULL GROUP BY key_version;
SELECT key_version, count(*) FROM ai_knowledge GROUP BY key_version;
SELECT key_version, count(*) FROM ai_knowledge_content GROUP BY key_version;
```

New records bind the owner, row, purpose, revision and key version inside the
encrypted envelope. Older grants lack the encrypted owner. Their first rewrap
checks the original binding, route, row and revision, then binds the owner from
the policy row. After upgrading, keep the current schema when disabling AI. Backends
before schema 46 cannot read new envelopes, even with key version 1.

## Audit and retention

Installation administrators can use these endpoints across all clusters.

| Endpoint | Behavior |
| --- | --- |
| `GET /api/v1/ai/admin/audit` | Returns up to 100 newest events. Filter by `actorId`, `action`, `clusterId`, `operationId`, `since`, `before` or `limit` (1–100). Times are RFC 3339, including `since` and excluding `before`. |
| `GET /api/v1/ai/admin/retention` | Returns `days` and `revision`. Retention starts at 90 days. |
| `PUT /api/v1/ai/admin/retention` | Send the current `revision` and `days` from 1 through 3650. A stale revision returns 409. |

An admitted eligibility check, connection mutation, policy or retention update writes an attempt
before performing the action, then a separate outcome. Each retry gets its
own attempt ID. The same operation ID links policy retries. A missing outcome
means the result is unknown. If the caller receives 503 after a write, reread
the current revision before retrying. Never infer from a 503 that a committed
change was rolled back.

The audit API records metadata only. Successful eligibility checks use stable
SHA-256 fingerprints for model, agent and route labels. These enable correlation
and can be guessed for predictable labels. Never put credentials in identifiers.
The API accepts no prompt, response or log fields.

Each backend replica admits four eligibility checks per second (burst 60)
and one update per second per admin write endpoint (burst 30). Authentication,
admin authorization and admission checks precede the AI audit gate. Rate limits
return 429. Rejected requests at these earlier boundaries do not create AI events.

Expiry continues when AI is disabled or its keys are unavailable. The existing
maintenance loop checks once per minute while enabled and hourly while disabled,
with bounded catch-up batches when behind. Attempts and outcomes expire together
once both have aged out. Deleting a cluster or changing its policy does not erase
history. Database backups expire independently.

## Budgets and personal usage

`GET /api/v1/ai/me/usage` returns the signed-in user's totals across clusters.
It accepts no filters or body. Each attempt counts once, even when it uses
several budgets. The endpoint has a per-replica limit of four reads per
second with a burst of 60.

- `pending` counts reservations awaiting settlement. `uncertain` counts
  finalized attempts with at least one missing measurement. `settled` counts
  fully measured attempts. Together they sum to `attempts`.
- Bytes measure the serialized request body. For bytes and each token
  direction, `known` totals confirmed values and `reserved` totals ceilings
  for missing measurements. Both totals are decimal integer strings to
  preserve precision across windows. `unknownAttempts` counts missing values.
- `costs` groups integer millionths by currency. `unknownCostAttempts`
  includes pending and unpriced attempts. An empty currency list with
  unknown costs does not establish that the calls were free.

The ledger retains accounting metadata independently of audit expiry.
It stores no messages, credentials or responses. The totals cover all
retained attempts, including holds from past budget windows. The ledger
uses the authenticated actor ID. LDAP IDs include the provider and DN.
Reassigning the same DN under the same provider can give the new owner
access to the previous owner's totals. Avoid recycling these identities.

Administrators can create immutable windows for the selected cluster
registration at `POST /api/v1/ai/admin/budgets`. Supply a new UUID as
`id`, the current `bindingId`, inclusive `startsAt`, exclusive `endsAt`
and positive decimal strings for `calls`, `bytes` and `tokens`. For a cost
cap include `costMicros` as a decimal string and a three-letter `currency`.
GET lists up to 256 active and upcoming cluster-wide windows, earliest
start first. Installation-wide and more specific windows also apply during
admission. Admission requires at least one matching window and
capacity in every matching window. A currency cap requires a known
ceiling in the same currency, including when the cap is zero.

For queued calls use `Dispatcher.Send` so the reservation, consent claim,
lease marker and audit attempt commit together.
Never reuse an attempt ID or automatically retry a failed exchange.
Timeouts and failed settlements retain the reservation. The provider
contract limits each exchange to 1 MiB of serialized input and 4 MiB of
decoded response, subject to tighter scope, model and caller limits.
Investigation streams use [connection, first-response and idle timeouts](../../../docs/runbooks/byoai.md#investigation-model-timeouts)
within the authorized run. Other adapter calls retain their two-minute
ceiling. Provider protocols must honor cancellation and supply a
conservative input token bound before dispatch. No live provider is
connected in this phase.

## Direct cloud adapters

`provider.New` takes a resolved route, a current decision, a verified
model record, an attempt maximum, a positive timeout and the router as
its credential and transport binder. The cloud routes take the HTTPS
origin only. The adapter supplies the operation path. `Models` returns
only that configured model and makes no request. It cannot establish
model access. Unknown streaming or context capability prevents streaming.
Tool schemas and structured output require separate verified capabilities.

| Kind | Approved origin and operation | Stored credential |
| --- | --- | --- |
| `openai` | `api.openai.com` [Responses v1](https://developers.openai.com/api/docs/guides/streaming-responses) | Scoped API key |
| `anthropic` | `api.anthropic.com` [Messages v1](https://platform.claude.com/docs/en/build-with-claude/streaming), version `2023-06-01` | API key |
| `gemini` | `generativelanguage.googleapis.com` [streamGenerateContent v1beta](https://ai.google.dev/api/generate-content) | API key |
| `azure-openai` | `<resource>.openai.azure.com` [Responses v1](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/responses), model names the deployment | Prefix the API key with `api-key:` or the Entra client secret with `entra:` |
| `bedrock` | `bedrock-runtime.<region>.amazonaws.com` [ConverseStream](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html), regional foundation model | Single-line JSON with only `accessKeyId` and `secretAccessKey` for a principal restricted to assuming the designated role |
| `vertex-ai` | `<region>-aiplatform.googleapis.com` [streamGenerateContent v1](https://cloud.google.com/vertex-ai/generative-ai/docs/reference/rest/v1/projects.locations.publishers.models/streamGenerateContent), Google publisher model | Standard base64 of one service account RSA private key PEM |

Workload identities require an administrator-provisioned `ai.CloudIdentity`
on a shared connection. Pin the route ID, revision and model, plus the
Entra tenant and application IDs, the AWS region and role ARN, or the
Google project, region and service account email. Use a new revision when
changing these settings. Each attempt obtains its own temporary credentials
from a fixed issuer. No ambient credentials, external credential files,
custom token URLs, redirects or retries are supported.

The adapter streams text immediately. It holds tool proposals until the
terminal event, usage and stream bounds have been checked. Finish values
are `stop`, `length` and `tool_calls`. A proposal grants no authority to
execute. The caller must still enforce tool approval and argument schemas.
The adapter reports token counts when available and leaves prices unknown.

The recording-server matrix uses synthetic data. Live verification remains
a release gate for every provider. Use only approved test connections and
an explicit call and cost cap. Dispatch is private to the worker listener.

## Private models and gateways

For these six kinds, pass `provider.New` an `ai.ApprovedGateway` as
`GatewayBinder` and its approved `GatewayPolicy` as `Gateway`. The backend
must obtain that approval independently of the request. Bind the exact
route ID and revision, HTTPS base including any prefix, kind, model, auth
mode and SHA-256 of the provisioned credential. Replace the revision on
any change, including tenant, upstream or response aliases. A credential
digest detects substitution. It cannot establish who issued a key or
whether it has administrative privileges.

| Kind | Approved service and model | Auth mode |
| --- | --- | --- |
| [Ollama](https://docs.ollama.com/api/chat) | Internal base, local name with optional tag, `LocalOnly` required | `bearer` or `none` |
| [LM Studio](https://lmstudio.ai/docs/developer/openai-compat/chat-completions) | Compatible base including API version, loaded model | `bearer` or `none` |
| [vLLM](https://docs.vllm.ai/en/latest/serving/openai_compatible_server/) | Compatible base, exact served alias | `bearer` or `none` |
| [OpenRouter](https://openrouter.ai/docs/features/provider-routing) | `https://openrouter.ai/api/v1`, tenant, vendor/model and one upstream slug | `bearer` |
| [LiteLLM](https://docs.litellm.ai/docs/proxy/virtual_keys) | Gateway base, tenant and model alias restricted by the gateway administrator | `virtual` |
| Custom [Chat Completions](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create/) | Exact compatible base and model ID | `bearer`, `x-api-key` or `none` |

Use `none` only with an explicitly trusted internal service. Store the
sentinel `no-auth` as the connection credential. No auth header is sent.
For Ollama, [disable cloud features](https://docs.ollama.com/faq) on the
server before granting local-only approval. The adapter requests a
[local source](https://github.com/ollama/ollama/blob/main/internal/modelref/modelref.go)
and never pulls models. For LiteLLM, provision only a scoped virtual key
for the approved owner or team. Never provision a master key. Verify the
gateway's own routing and fallback rules before approval.

OpenRouter requests restrict routing to the approved upstream and
disable fallbacks. The first response chunk must identify the model and
provider. Pin `ResponseProvider` if the display name differs from the
slug. For compatible servers that report a canonical model name, pin
`ResponseModel` and require it on the first chunk. Any conflicting model
or OpenRouter provider aborts the stream.

Use a fresh adapter per operation. Discovery checks membership via
`GET /models` or Ollama's `GET /api/tags`. Only the approved model can
be returned. Set `Manual` to use the configured record without a request.
Custom overrides may narrow verified capabilities. A fixed-prompt
`provider.Probe` can confirm streaming and observed usage. It cannot infer
tool support or a context limit. Only this synthetic probe may stream
without evidence IDs. Dispatch must verify evidence provenance, consent,
authorization, audit and budget before a regular attempt.

## Credentialed release check

Run only in an isolated test environment with dedicated accounts and no
production data. Start with the offline `TestAISmokePreflight` fixture in
[`smoke_config_test.go`](provider/smoke_config_test.go). Keep the actual
manifest and credentials outside the repository.

1. Set `KUBECENTER_AI_SMOKE_FILE` to a JSON manifest with
   `environment` set to `dedicated-test-only`, `maxCalls` set to 12,
   a positive `maxCostMicrosUSD` up to 1,000,000 and a `routes` array
   with one route per kind from both tables.
2. Supply `kind`, a unique UUID `routeId`, `endpoint`, `model`,
   `credentialSHA256` (hex) and a positive `worstCaseMicrosUSD` per route.
   Include applicable cloud identity fields or gateway settings from the
   [manifest schema](provider/smoke_test.go), including `privateIPs` for
   internal services. Verify pins against the provisioned credentials.
3. Verify account spending caps and pricing, including framing and fees.
   The test reserves the sum of declared worst cases before any request.
   Each probe uses a 4 KiB request allowance, 1,024 input tokens and up to
   128 output tokens. These limits cannot determine the final invoice.
4. Supply credentials via `KUBECENTER_AI_SMOKE_KEY_<KIND>` using uppercase
   and underscores, for example `KUBECENTER_AI_SMOKE_KEY_LM_STUDIO`. Set
   `KUBECENTER_AI_SMOKE=dedicated-test-only` for this invocation only.
   From `backend`, run
   `go test ./internal/ai/provider -run '^TestAIProviderSmoke$' -count=1 -v`.

Require twelve successful probe records. A skip or missing credential
leaves this release check incomplete.

## Durable queue and overload controls

Migration 49 creates an idle queue. No worker, pressure collector, public
job endpoint or provider dispatch starts with this migration. The following
contracts apply when the backend schedules work.

| Limit | Behavior |
| --- | --- |
| Shared pool | One active lease across all workers. Prefer interactive jobs, then oldest first. |
| Dedicated pools | `ConfigurePools(ctx, 0, 2, 2)` reserves two slots each for interactive and background work. Drain live leases and reduce unfinished work to fit the new limit before switching profiles. |
| Admission | At most 20 queued jobs across pools. All unfinished work, including paused jobs, is bounded by 20 plus configured slots. Reject excess work with `ErrQueueFull`. |
| Job deadline | No later than scope expiry or 24 hours from admission. Check expiry on admission and claim. |
| Event log | At most 4,096 ordered events and 4 MiB of encrypted event data per job. Each filtered payload is at most 32 KiB. |

Use a fresh UUID per enqueue request. Retry with the identical scope,
deadline and input reference. Background triggers may share an incident
key within an identical scope. The first live job owns the work. Up to
256 request IDs per job, including the original, retain that mapping in
`ai_job_requests` so a retry after completion cannot start another run.
The mapping stores a fingerprint. The job scope, input reference and
event content are encrypted. Keep credentials and raw input out of job IDs.
If a competing update locks the incident, retry the same request with
bounded backoff. Never change the payload under an existing request ID.

Claims use database time and last at most 30 seconds. Heartbeats renew
every 10 seconds. All worker mutations require the current job, worker,
epoch and live lease. A read that loses its lease can be reassigned twice.
Waiting for human input releases capacity. Resume only after the backend
has reauthorized the request and checked the waiting epoch.

Use `BeginDispatch` and `EndDispatch` for provider attempts. They own
the transfer marker and accounting. Commit `MarkSubmitted` before sending a Kubernetes
write. A lost lease with either marker becomes uncertain. Reconcile writes
by operation ID. Never replay them automatically. A lease confers no RBAC,
consent, budget or export permission.

Use one shared scheduler per backend. The initial pressure policy samples
every 15 seconds. Three consecutive samples above 85% busy CPU, below 15%
available memory, above 20% I/O wait or above 500 ms database p95 pause
new background work. Kubernetes pressure, invalid or unavailable signals
and samples older than a minute pause it immediately. Interactive work
remains eligible. After five healthy samples, allow one background-capable
claim per fresh sample. Restore ordinary capacity after ten. These are
provisional thresholds pending the ARM64 acceptance run.

## Workload previews

`POST /api/v1/ai/plans` accepts a JSON body with a fresh UUID
`operationId`, a `grantId`, the `assignmentId` for a shared assignment,
the selected registration `generation` and a `yaml` string (1 MiB maximum).
The authenticated user and selected cluster determine the identity. The
endpoint makes no inference request. It cannot execute or approve a plan.

An administrator must set a `workload` object on the export grant through
the policy API. For example, this grant fragment allows one named workload
and an optional matching Service in the same namespace.

```json
{
  "workload": {
    "namespace": "team", "deployment": "web", "service": "entry",
    "serviceAccount": "runner", "images": ["example/web:1"],
    "maxReplicas": 2, "maxCpuMillis": 200, "maxMemoryBytes": 134217728,
    "ports": [80, 8080]
  }
}
```

Bind a published Deployment revision to the destination. The effective
policy must allow level 2 or 3 and exact targets. For a create, use
`apps/v1/deployments/team/web/absent` and optionally
`core/v1/services/team/entry/absent`. For updates replace `absent` with
each live UID. Absence grants no investigation read access. Grants with
the graph field and dependency-graph tool can include same-namespace
ReplicaSet and Pod pins for bounded controller counts during updates.
Unverified relationships remain unknown.

Submit one apps/v1 Deployment with a single container, explicit replicas,
CPU and memory requests and limits, the specified service account and
`automountServiceAccountToken: false`. Set the Deployment matchLabels
and template labels to exactly `app.kubernetes.io/name: web` for this
example. An optional v1 ClusterIP Service uses the same selector and TCP
ports targeting declared container ports. Owner references, external
management markers, Secret references, arbitrary environment settings,
mounts, privilege increases and additional resources are unsupported.

The server checks discovery and reads as the caller. Each item shows
the exact proposed create or version-pinned update, validated dry-run
state without bookkeeping or status, a JSON merge diff, ownership and
risks. Admission may reject or mutate the object. Without permission for
the requested verb, the result is advisory and cannot be approved.
Reusing the same operation ID revalidates the request and returns the
original preview only if the pins and material result still match.
Server-allocated ClusterIPs on create can vary and are never reserved.

Migration `000054_ai_plans` stores the encrypted snapshot and ordered
operation IDs. Previews expire after five minutes or sooner if the grant
expires. Maintenance clears expired payloads and retains replay receipts
and audit metadata. For operational rollback disable AI and retain the
database and keyring. Downgrade refuses to discard plan or agent history.

## Approving a workload

Choose **Review workload** in the AI workspace, YAML editor or Deployment
wizard. The review editor uses a separate copy. It never sends changes
back to the ordinary Apply action. Generation uses a local template with
the first allowed image and port. A matching wizard draft with the default
selector adopts the required labels and service account, disables token
mounting and fills missing resource values. Check those edits before
previewing. Neither action sends a prompt to a provider.

`GET /api/v1/ai/workloads` lists permitted Deployment targets for the
selected cluster, including authorized creates. Discovery checks at most
32 eligible assignments in ten seconds. An incomplete list is flagged.
An empty list grants no access. A Service is offered only when its own
target is authorized. Discovery does not confer write permission.

Open `/ai#plan-{id}` in the original session to review a pending preview.
`GET /api/v1/ai/plans/{id}` rechecks access, including Kubernetes reads.
**Edit draft** retires the old preview before opening the editor, using
the same `POST /api/v1/ai/plans/{id}/reject` request as **Reject** with
the displayed plan's digest. Rejection and approval lock the same plan.
Rejection skips pending items without creating an approval. Closing a
review leaves it pending until rejection, approval or expiry. If the
server cannot confirm retirement, check the operation before starting over.

Level 3 requires an explicit workload grant, a live sign-in, Kubernetes
permissions and PostgreSQL change receipts. AI stays off by default.
Use level 2 when the cluster cannot enforce required final-state controls.
An admission change can only be detected after a write has happened.

Only the initiating human in the same session and cluster may submit
`POST /api/v1/ai/plans/{id}/approve`. Send the exact lowercase preview
`digest` and a fresh UUIDv4 `operationId` in JSON. Save the ID first.
Do not send a replacement manifest. The response returns the operation
ID on success. A consumed approval cannot be used again. On
`execution_stopped`, a timeout or a lost response, check the operation
before making another decision.

The browser records `#operation-{operationId}.{planId}` in the address
before submitting. Reloading this URL opens a read-only result view.
The fragment holds only identifiers. It grants no access and includes
no draft, credentials or session information. If the request was
interrupted, the operation may still be unavailable. Check the selected
cluster and reload the result before considering another change.

`GET /api/v1/ai/operations/{operationId}` returns the owner's ordered
results for the same cluster registration. Match each item to the preview
by its own operation ID. A started item has a change receipt with that ID.
The audit actions are `plan.approve` for the approval and `plan.execute`
for each attempted item. An operation can be partially applied.

* `pending` and `running` indicate an unfinished operation.
* `succeeded` confirms the returned object matched the preview. It does
  not establish rollout health.
* `diverged` means Kubernetes accepted a material difference. Inspect
  the live object before preparing a new preview.
* `failed` indicates a rejection or preflight failure. Later objects
  are `skipped`.
* `uncertain` means the server cannot prove the outcome. Reconciliation
  is read-only and requires a matching receipt and live object identity.
  A matching name alone cannot establish a successful create.

No automatic retry, resume or rollback occurs. Once the encrypted preview
expires, status remains available but fresh admission comparisons stop.

### Checking a rollout

`GET /api/v1/ai/operations/{operationId}/verify` takes a read-only
snapshot with a five-second deadline. The review polls every four seconds
for up to two minutes, then marks unresolved health unknown and labels
terminal findings as last observed. A successful
write needs a matching receipt, object identity and admitted configuration.
Deployment health also requires access to status, the current observed
generation and all requested replicas updated and available. Service
verification checks configuration only. It cannot prove endpoint readiness.
Investigate partial writes, drift and unknown results before making another
change. Reverting requires a new preview and approval.

The three reads use the `eligibility.check` audit action with tools
`workload-preview`, `plan.read` and `operation.verify`. Rejection uses
`plan.preview` with tool `reject`. This flow adds no database migration.
Disable AI to withdraw the review controls and keep existing receipts.

For a live integration test, set `KUBECENTER_AI_TEST_KUBECONFIG` to an
isolated local kind cluster named `byoai19-*` or `byoai20-*` and run
`go test ./internal/ai/change -run '^TestAIRealAdmission$' -count=1 -v`
from `backend/`. The test creates and removes a temporary namespace.
To include PostgreSQL receipts, set `KUBECENTER_TEST_DATABASE_URL` to
a disposable `postgresql://` database named `pr19api` or `pr20api` on 127.0.0.1 with
an explicit port and `?sslmode=disable`. The test runs migrations there.

## Agent registry

General Assistant (`general`) and SRE (`sre`) start at revision 1, level 1.
Deployment (`deployment`) starts at revision 1, level 2. An explicit
level 3 grant can make a preview eligible for a separate approval.
Their fixed templates have no implicit routes, cluster permissions or model
sessions. Cloning creates a draft with a new UUID. A clone of a built-in
needs explicit selectors and a destination before publication.

Administrators can GET `/api/v1/ai/admin/agents` and `/api/v1/ai/admin/tools`.
Append `/{id}/revisions` for history or `/{id}/revisions/{revision}` for a
specific version. Lists take `limit` (1–100, default 25) and `offset`.
The latest draft can differ from `activeRev`. A zero active revision means
there is no enabled publication. The tool catalog lists reviewed schemas.
Until a native collector is registered its calls and model proposals fail closed.

Native read tools accept only a single `target` from the approved scope,
including namespace, resource name and UID. They use the authenticated
identity on the selected cluster. No native tool executes a model response
or sends data to a provider. Investigation orchestration is separate.

Each collection has a 1 MiB response budget across Kubernetes reads,
including related objects and identity rechecks. Oversized responses
are rejected before Kubernetes object decoding. Projected evidence and
log excerpts have separate, smaller limits. A graph or diagnostic cannot
use a related read that finished after the approved time window. A log
truncation marker is eligible only if receipt falls within that window.

| Tool | Observation and limits |
| --- | --- |
| `deployment-status`, `metadata` | Projected Deployment health counters or permitted object identity |
| `rollout` | Deployment rollout check for the current generation. Paused or unobserved progress is unknown. |
| `events` v2 | Latest matching event summary from up to 32 events filtered by involved UID. Requires list access to events in that namespace. |
| `dependency-graph`, `checks` | Verified Deployment, ReplicaSet and Pod relationships or a prioritized diagnostic result. Discovery uses at most eight related reads and cannot establish an absence of dependencies. |
| `metrics` | CPU and memory totals from the named PodMetrics resource for the current pod lifetime and time window |
| `logs` | One regular container, timestamped pod log subresource, last hour by default. At 200 lines, the profile byte ceiling (16 or 64 KiB) or an incomplete final line the excerpt is withheld. |

The original get-only `events` v1 stays unbound, including in the SRE seed.
For event listing, explicitly select v2 in a new agent revision.
These tools do not use Loki, accept query expressions or capture incidents.
Missing access never selects another cluster or a more privileged client.
Treat every projected observation as untrusted data. A truncated graph or
inconclusive check cannot establish that a change is safe. The catalog's
`sanitized-diff` entry remains unbound until change analysis.

POST to `/api/v1/ai/admin/agents/{id}/{action}` with a fresh UUID in
`operationId` and the last observed head in `expectedRev` (zero for creation).
Use the same operation ID only to retry an identical request. Retrying a
successful preview returns the earlier result without repeating any reads.
Use a new operation for a fresh test, including a switch to live mode.

| Action | Additional fields and effect |
| --- | --- |
| `clone` | Use a new target UUID, `sourceId` and a published `sourceRev`. |
| `draft` | Save a complete `config` without changing the active revision. |
| `test` | Check `config` with synthetic data. Explicit `live: true` checks the staged grant and the tester's read access to pinned objects. Neither mode sends content to a provider. |
| `publish` | Check `config` against the current registration, model and policy and activate the next revision. |
| `disable` | Invalidate every previous pin. |
| `rollback` | Supply a published `sourceRev` of this agent. Revalidate and publish a new revision. |

Use [AgentConfig](contract/agents.go) for the complete field set. For custom
agents stage a grant or assignment for the **next** revision on the selected
cluster and a shared connection. The agent audience, namespaces, fields,
tool versions and level must fit the grant. Both audience selectors apply
when users and groups are specified together. Verified model snapshots in
`ai_models` must match the connection revision and show streaming, a known
context limit and tool support if requested. Missing observations block
publication. The registry does not infer capabilities from a model name
or accept a capability claim from the editor. Memory sources stay empty
until their access checks ship.

### Import verified model observations

An installation operator can load a trusted probe report for a shared
connection. Verify the report against the actual provider, endpoint, model
and revision first. A streaming probe alone establishes neither tool support
nor context length. Leave unverified capabilities unknown. Never include a
key, authorization header, prompt or response in the report.

Set `KUBECENTER_AI_MODEL_DATABASE_URL` for this command only, targeting the
migrated installation. From `backend/`, pass one JSON object on standard input.

```sh
go run ./cmd/import-ai-model < verified-observation.json
```

Example format with illustrative values only

```json
{
  "connectionId": "21be7307-9d1b-404d-882e-eab12b466fb5",
  "connectionRevision": 3,
  "kind": "litellm",
  "model": "review",
  "observedAt": "2026-12-23T18:00:00Z",
  "streaming": true,
  "tools": true,
  "structuredOutput": null,
  "contextLimit": 8192,
  "usageSupport": true
}
```

The importer uses the database operator's authority. It does not contact a
model or run migrations. A newer observation replaces the previous snapshot.
Rotating or revoking the connection invalidates its capabilities.

### Run lifetime

An existing run remains pinned across edits. Disablement invalidates its
revision even after rollback. A user-directed switch discards approval,
private memory and evidence references. The new agent inherits spent
calls, bytes, the original deadline and the lower autonomy ceiling.
The backend checks access again before releasing evidence or sending bytes.
PostgreSQL records the active agent for each investigation. A second pin
cannot reset the budget, and switching back requires fresh consent. Treat
an interrupted run as closed to new pins. Start a new investigation to retry.

## Saved knowledge and shared investigations

See [Knowledge and sharing](../../../docs/runbooks/byoai-knowledge.md) for the
authenticated memory API, temporary model use, deletion and restore procedure.

Migration 61 adds Security, Compliance and Cost Optimization to the same
worker pool. Use a scoped grant with the `check` field, the exact target
including UID and one of these version 1 tools. Opening the panel sends
no model request. Verify the projection and consent before transfer.

| Tool | Evidence and limits |
| --- | --- |
| `findings` | Severity counts from a readable Trivy VulnerabilityReport. No scans start. |
| `helm-summary` | Flux HelmRelease status or counts from a Helm-managed Deployment. No Helm storage Secrets or values. |
| `backup` | Velero Backup status. Verify volume coverage and restore separately. |
| `change-history` | Apply and update counts and latest timestamp from managed fields. Use audit logs for historical attribution. |
| `resource-requests` | CPU and memory requests for app containers, with missing values identified. Pricing is unavailable. |

Private notes, raw reports and change receipts are excluded. Each tool
performs a fresh authorized read of the target. The optional metrics
tool requires a separate `metrics` grant. Correct or revoke annotated
shares and let cleanup finish before attempting an isolated downgrade.

## Private investigations

Enable AI and its private worker listener. Configure a shared connection,
import a verified streaming model report and grant an agent access to the
selected cluster. Include `prompt`, `instructions`, `output` and the fields
needed by the selected tools. Configure a budget that can reserve the
verified context window and the encoded request bytes. The provider must
report usage for exact settlement. No browser token enters a job.

The backend loads optional installation approvals once at startup from
`KUBECENTER_AI_INVESTIGATION_BINDINGS_FILE`. With Helm, set
`ai.investigationBindingsSecret` to the name of a separate existing Secret
containing `bindings.json`. Only the backend mounts this file, read-only.
Use a new Secret name or restart the backend when updating approvals.
Keep private address and TLS approvals in `ai.destinationsSecret`.

Supply a protected JSON file with a `routes` array of 1–256 entries
(256 KiB total). A configured file that is missing, unreadable or malformed
disables investigations and monitor workers. When the setting is empty,
only direct API-key adapters that need no separate identity approval can
send. For example, replace
the placeholders below with the approved LiteLLM route and a hex digest
of its virtual key. Keep the credential itself in the connection.

```json
{
  "routes": [{
    "routeId": "<connection UUID>",
    "revision": 1,
    "model": "review",
    "kind": "litellm",
    "endpoint": "https://gateway.example.com/v1",
    "credentialSHA256": "<64 hex characters>",
    "auth": "virtual",
    "tenant": "operations"
  }]
}
```

Use the auth modes and approved endpoints in **Private models and gateways**.
OpenRouter also requires `upstream`. Gateway approvals support `responseModel`,
`responseProvider` and `localOnly` as appropriate. For cloud identities
use the same route ID, revision, model, kind and endpoint, with `principal`
and the provider's `region`, `project` or `tenant` instead of gateway fields.
Rotate the connection revision whenever an approval changes.

### Authenticated API

All paths below are relative to `/api/v1/ai`. Supply the selected cluster
and a fresh operation UUID for each mutation with a JSON body. Treat
messages, excerpts and model output as untrusted text. Never render as HTML.

| Method and path | Behavior |
| --- | --- |
| POST `/investigations` | Send `operationId`, `grantId`, `message`, optional `assignmentId`, `temporary`, and optional `tool` with an exact `target` pin. Returns a new ID. |
| GET `/investigations/{id}` | Read state, messages and evidence. At `awaiting_consent`, inspect the projected preview, scope, strict mode, job ID and digest before approving. |
| GET `/investigations/{id}/evidence` | Read the authorized observations. |
| GET `/investigations/{id}/events?after=N` | Follow an answer as authenticated NDJSON. Resume from the last complete line with the matching `X-AI-Cursor` header. |
| POST `/investigations/{id}/messages` | Send `operationId`, the `jobId` from the reviewed detail, and a follow-up `message`, optionally with a tool and target. To resume a paused read after membership recovers, send `operationId`, `jobId` and `resume: true`. A missing or stale job ID returns 409 on a live thread. Review the new destination before retrying after a handoff. |
| POST `/investigations/{id}/handoffs` | Choose a new grant or assignment with a fresh question. Only newly requested evidence accompanies the new question. Approval must be renewed. |
| GET `/investigations` | List currently accessible private history for the owner and cluster. |
| POST `/investigations/search` | Submit `query` in the request body to search authorized messages. |
| DELETE `/investigations/{id}` | Reauthorize every source, stop any live run and remove the owner's history. |

Contextual starts add `intent`, the cluster registration `generation`, a
`tool` and an exact `target` such as `apps/v1/deployments/dev/web/<uid>`.
Each start creates a separate investigation. Fresh consent is required
unless the assignment explicitly enables automatic workload reads.
Send only a question and references. The backend re-reads the resource
with the caller's permissions on the selected cluster. A stale registration
or a replacement object invalidates the request.

| Intent | Required access and evidence |
| --- | --- |
| `investigate` | For a Deployment or Pod, use SRE or the designated custom workload agent with `dependency-graph` and the `graph` field. If the grant also permits `deployment-status` and the `status` field, the first Deployment request includes a separate health observation. Related reads are limited to authorized pins in the same namespace. A partial graph cannot prove a dependency is absent. Other supported resources require an agent with `metadata` or the applicable specialist tool. |
| `explain-selection` | Use a balanced or extended agent with the `logs` tool and field on a single-container Pod. Supply inclusive RFC 3339 timestamps `since` and `until` within the last hour, with up to nine fractional digits. The backend filters timestamped lines before projection, including all lines sharing either endpoint. It withholds malformed or truncated excerpts and any selection missing either endpoint. |
| `review-change` | For a Deployment or Service, use an agent with effective level 2 or 3 and `metadata`. A Deployment also supports `deployment-status` with the `status` field. This action reads the live object only. Keep draft YAML local. |

Authorized detail includes `intent` and the root `target` for the current
contextual job. For selected logs, `scope.since` and `scope.until` show
the exact observation interval. `scope.expiresAt` bounds the live run.
Follow-ups stay within the same selection. Handoffs clear the context.

If a verified Deployment has no projectable status counters, the preview
marks its status incomplete and preserves the authorized graph. A missing
counter does not establish that the rollout succeeded or failed.

Select at most 199 consecutive lines. The collector reads from the start
of the first selected second, so newer lines can bring even a small
selection to the 200-line or byte limit. Hitting either limit or losing
an endpoint pauses the job without releasing a log excerpt. A job with
`reason: "selection_unavailable"` and `canFollowUp: false` has no preview
to approve. Select fewer or newer lines and start a fresh investigation.

The worker advances a single agent from queued through collecting, consent
and running. A turn may request more approved reads or complete. The
backend checks its live lease, exact agent revision, remaining calls,
original deadline, membership, source access and model capabilities.
Default consent permits in-scope follow-ups while valid. Strict mode
requires another preview. Truncated answers are withheld. A lost send
outcome stays uncertain and cannot be retried automatically.

Private snapshots use authenticated encryption with a fixed 30-day expiry
and a background purge. Each owner can retain 100 threads. The backend
allows 32 live runs and 1 MiB per snapshot. All history reads, searches
and deletions require current access to every contributing source from
launch. Unavailable or replaced sources hide the thread, even from admins.
Hidden threads still count toward the owner's limit across all clusters
until expiry. For example, a model-based investigation that uses an Event
summary requires the same Event UID on replay. If Kubernetes removes the
Event, the thread becomes inaccessible. Use a temporary investigation
for short-lived evidence when saving history is unnecessary.

Temporary chats are excluded from history and search. Their conversation
payloads live only in process memory until stop, sign-out, expiry or
restart. Job references, approval and audit metadata remain subject to
their own retention rules. Restart never restores an agent's execution
authority. OIDC membership requires sign-in within the last access-token
lifetime. LDAP requires a fresh directory lookup under the configured
user base. The login filter must match exactly one entry when its
`{0}` placeholder receives the escaped Kubernetes username. If users log
in with an alias, make sure the filter also accepts the mapped username.
The returned DN and mapped username must still match the session.

Private history is bound to the original actor and Kubernetes username.
Changing the mapping hides prior conversations. Do not reassign both
the same LDAP DN and mapped username under the same provider to another
person. With equivalent source access, the application cannot distinguish
the new owner from the previous one.

### Following an investigation

Start at `after=0`. Each newline commits one JSON event with `jobId`,
`sequence`, `cursor` and `kind`. A `state`, `consent` or `terminal` frame carries
`payload.state`. A `citation` frame references collected sources by `evidenceIds`.
Read the authorized detail for current consent options and source contents.
A `delta` carries `payload.text` from a screened assistant message. The
provider response must finish, pass screening and settle before text is
released. Delivery uses UTF-8 chunks of at most 16 KiB each.

Interactive answers receive narrowly scoped checks after settlement. Exact
workload names, namespace/name pairs, resource/name forms and full target
pins may pass the long-string check within the current authorized scope.
A focused investigation uses only its selected target. Credential syntax
and other content checks still apply. A small set of complete final lines
such as “Check the Kubernetes Secret.” may refer to a credential without
giving its value. A standalone final password, API key, access token or
Bearer header line with an unambiguous, unrepeated value can be replaced with
`[Sensitive value removed]` when other screened text remains. Only the
screened answer enters history, replay and later turns. Prompts, evidence,
monitor findings and saved memory retain their own strict inspection.

For `denied` results, read the authorized detail for the reason.
`output_filtered` means a completed model response failed local projection
checks. Usage has settled and no text or tool proposals from that response
are released. `output_limit` means generation was truncated. Neither case
retries automatically. A temporary result remains session-bound for at most
15 minutes and can disappear earlier on logout, expiry or restart.

The server admits up to 16 concurrent readers per replica. Each segment
lasts up to 14 seconds. Disconnecting releases the reader and leaves the
job alone. Ignore incomplete final lines and repeated sequences. Reconnect
with the last contiguous sequence and its opaque cursor until HTTP 204
confirms that the reader has caught up at a pause or terminal state.
An approved turn or follow-up can continue the same job. Handoff starts a
new job and sequence. The initiating session owns the live stream.

Every frame requires current access to all contributing sources. A scope
change can close a response mid-stream. A hidden investigation returns 404.
On a gap or HTTP 409 `cursor_expired`, discard the partial display and
reload authorized detail. The browser helper `followAI` reports that fresh
snapshot in `AICursorExpired.detail`. Snapshots saved before event indexing
remain available through detail only. No inference is replayed.

## Consent and dispatch

AI is off by default. Only backend-owned investigation actions can send
after preview and approval. Synthetic probes still require their own
registered action. The lifecycle test uses a recording gateway transport.

The authenticated API accepts these POST requests under `/api/v1/ai`.
Use a new UUID for each operation and repeat it only for identical retries.

| Path | JSON fields | Result |
| --- | --- | --- |
| `/investigations/{id}/consents` | `operationId`, `jobId`, `digest` | Approve an owned investigation preview. |
| `/connections/{id}/probe` | `operationId`, `jobId`, `digest` | Approve one fixed synthetic request. Shared connections require an administrator. |
| `/investigations/{id}/stop` | `operationId` | Revoke outstanding consent and interrupt active dispatch. Use a fresh investigation ID to restart. |

The digest is the hex SHA-256 of the exact serialized provider body.
The backend reconstructs the action, resolves its destination and validates
the authenticated owner, session and cluster. Approval returns the job ID,
strict flag and expiry. It never takes messages, tool arguments, model
choices, credentials or a destination from the browser. A stale preview
requires a new approval. A denial cannot be overridden by consent.

Consent expires at the earliest of session expiry, scope expiry and 15
minutes from creation of the server-held preview. Delaying approval
cannot extend that window. A new approval wakes a waiting job once.
The first transfer must match the preview. Later
questions can reuse default consent only inside the same job, pinned
scope and cumulative byte limit. Strict mode and probes consume approval
once, even on failure. A retry requires a fresh preview and operation ID.
Interactive consent never authorizes background monitoring or a write.

The registry must resolve an immutable backend action with a stable
attempt ID, a verified model and route configuration, filtered evidence
and conservative usage ceilings. Its authorizer must refresh the session,
agent revision and every source permission before each transfer. A worker
supplies only its lease grant. The backend compares the outgoing bytes
to the recorded digest and repeats authorization after the TLS handshake
before sending HTTP headers or content. Each output sink must check the
lease and attempt ID in the transaction that records a visible event.
No provider I/O runs inside a database transaction.

Stop prevents new sends. Bytes already sent cannot be recalled. A lost
response or lease leaves the attempt uncertain and retains the usage hold.
If the backend stops before recording an outcome, the transaction that
marks the abandoned job uncertain also records the missing outcome.
Never automatically replay it. Audit records contain attempt and outcome
metadata. Raw prompts and model output stay out of audit records.

## Private worker deployment

Helm defaults to `ai.enabled: false`. With AI enabled the backend serves
`POST /worker/v1/{claim,renew,next,dispatch,event,finish}` on a separate
mTLS listener on TCP 9443. These routes are absent from the public API.
The worker keeps renewing its lease during dispatch. It receives no model
credentials, prompts or authority to perform Kubernetes actions. Jobs
without a registered action wait. Background claims stay paused without
fresh pressure samples.

Use an installation with PostgreSQL configured and an enforcing CNI.
For example, add these values to an existing installation after creating
the named Secrets in the release namespace.

```yaml
networkPolicy:
  enabled: true
ai:
  enabled: true
  profile: homelab
  keySecret: ai-keyring
  caSecret: ai-ca-v1
  serverTLSSecret: ai-backend-v1
  clientTLSSecrets:
    shared: ai-shared-v1
```

* Supply `keys.json` in the backend-only key Secret using the
  [key rotation format](#rotating-encryption-keys). Use distinct names
  and key material for every credential.
* To restrict providers, set `ai.gatewayOnly` or `ai.privateOnly` or both.
  Either restriction requires `ai.destinationsSecret` to name a separate
  existing Secret containing `destinations.json` in the
  [destination policy format](#destination-policy). Set the Secret alone
  to allow approved private endpoints alongside public providers.
  Only the backend mounts this file, read-only. A missing or invalid file
  disables AI at startup while management remains available. Restart backend
  pods after changing the contents of this Secret.
* Give each installation its own CA. Mount only its public trust bundle
  as `ca.crt`. Never include shared cluster or organization roots. Another
  installation could otherwise authenticate with the same pool name.
* Each TLS Secret contains `tls.crt` and `tls.key`. Issue a serverAuth
  certificate for `<fullname>-ai-internal.<namespace>.svc`. Issue each
  pool a clientAuth-only certificate with exactly one DNS SAN,
  `ai-worker-shared`, `ai-worker-interactive` or `ai-worker-background`.
  A worker mounts only its pool identity and the CA bundle. The pod UID
  is self-reported for correlation. The certificate authenticates the
  pool. Each short-lived grant binds that certificate to one lease.
* For TLS rotation use versioned Secret names. Both processes load
  [TLS credentials](https://pkg.go.dev/crypto/tls#Config) at startup.
  If names stay the same, explicitly restart both the backend and workers.
  For a planned issuer change, roll out a bundle trusting both dedicated
  issuers, replace both sets of leaf certificates, then remove the old
  issuer and roll out the reduced bundle. Verify each rollout finishes.
  A backend restart invalidates outstanding grants.

The chart disables worker service account token mounting and permits worker
egress only to the release backend on TCP 9443 and the configured DNS pods
on port 53. Check DNS labels and review all matching
[NetworkPolicies](https://kubernetes.io/docs/concepts/services-networking/network-policies/).
Allow rules are additive. Test enforcement before enabling AI.

Homelab uses one shared slot and one worker with a Recreate rollout.
It excludes nodes labeled control-plane or master. Standard uses separate
`interactive` and `background` client Secrets and defaults to two slots
per pool. Enterprise requires both `ai.slots.interactive` and
`ai.slots.background`. Set `ai.replicas` by pool to scale workers
independently of database ceilings. Drain active leases before changing
ceilings. The private listener retries unavailable configuration every
30 seconds while the public API remains available.

To roll back, disable AI in Helm. Retain PostgreSQL and the keyring so
existing records remain recoverable.
