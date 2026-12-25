# Matched ARM64 launch trials

Run `go test scripts/ai-load/main.go scripts/ai-load/main_test.go` from the
repository root for a standalone check. The tests run the full schedule with
a virtual clock and an in-memory HTTP adapter. They produce no release evidence.

A release trial needs a **separately provisioned, trusted fixture adapter** on
the runner's loopback interface. The driver has no Kubernetes client, ambient
credentials or provider credentials. Only the adapter can perform the actions
below. Use an isolated disposable cluster, synthetic records and a recording
provider. Keep all production credentials and network paths out of the fixture.

## Approve a target

Review a local copy of the adapter's immutable target manifest against the
provisioning record. The following example uses placeholder digests. Replace
each with the corresponding digest from the reviewed fixture.

```json
{
  "context": "scratch-arm64",
  "revision": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "disposable": true,
  "synthetic": true,
  "profile": "homelab-arm64-3x8gb",
  "cluster": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "images": ["sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"],
  "requests": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
  "caps": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
  "dataset": "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
  "trace": "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
  "quota_bytes": 268435456,
  "workload": "v2-monitor-alert-15s"
}
```

The profile attests to three 8 GB ARM64 nodes with one server and two agents,
the approved Homelab placement and limits, and a single worker when enabled.
Bind `cluster` to the disposable cluster UID, `revision` to the full Git SHA,
and `images` to every deployed image digest. Hash the resource requests,
caps, synthetic data set and recording provider response trace individually.
The data set fixes the identity, namespace, ordinary resource kind, list scope
and get target. It also fixes the alert monitor ID, rule revision, target UID,
source and transition. Restore those identifiers between phases. Include the retained AI content ceiling, excluding audit, in
both the caps and `quota_bytes`. The adapter must validate the actual hardware,
deployment and cluster identity against the manifest throughout both phases.

With the exact approved bytes in `approved-target.json` outside the checkout,
run from the root in Bash. Compute the pin independently of the adapter's
live response.

```bash
export AI_TEST_CONTEXT=scratch-arm64
export AI_TEST_CONTEXT_ALLOWLIST=scratch-arm64
export AI_LOAD_FIXTURE=http://127.0.0.1:9081
export AI_LOAD_PIN="sha256:$(sha256sum ../approved-target.json | cut -d' ' -f1)"
bash scripts/test-ai-launch.sh --mode arm64
```

Context matching uses exact comma-separated entries. Keep the reviewed
manifest private. Share the report and its digest references.

## Fixture HTTP contract v1

Each request supplies `X-Test-Context`, `X-Target-Pin` and a fresh
`X-Trial-ID` shared by both phases of a single driver invocation. The adapter must
check the context and pin on **every** request and isolate evidence by trial and phase, reject drift or missing telemetry, and
refuse any target outside the preapproved disposable environment. Bind only
to 127.0.0.1 on an isolated runner. Requests have no body. Respond with HTTP
200 within three seconds and at most 64 KiB. Redirects and proxies are
disabled. Use sanitized acknowledgments without resource content.

Before each trial `GET /v1/target` returns the exact manifest bytes, including
whitespace. The driver verifies the SHA-256 pin and approval fields before
any POST. For each phase, first `off` then `on`, serve these paths beneath
`/v1/{phase}/`.

| Request | Adapter obligation |
| --- | --- |
| `POST start` | Activate the prepared phase, verify the switch and worker state, restore the same initial data, reset counters and start monitoring. Acknowledge only when ready. |
| `POST inject/{name}/{count}` | Submit the named scenario to the synthetic workload. In the off phase replay the same stimuli and verify that AI actions stay disabled. |
| `GET list`, `GET get` | Perform the corresponding authenticated ordinary resource read through the backend. Fully consume and validate the result before acknowledging. Disable adapter caches and retries. |
| `GET sample/{sequence}` | Return the completed interval's telemetry, starting at sequence 1. |
| `GET monitor-alert-evidence` | Return the trial-specific delivery receipts and independent durable monitor-job observations described below. |
| `POST stop` | End the phase, clean up and return verified completion counts. Make cleanup idempotent even after a failed start. Expire abandoned trials automatically. |

Each 24-hour phase runs 5,760 intervals. Each interval injects any due
scenario, times list and get separately, then samples at the 15-second
boundary. Chat runs once per minute starting at second 15. At hours 1, 4,
7, 10, 13 and 16 respectively, run a large log selection, a single burst of
100 alerts with identical deduplication identity, a slow model response, an
aborted stream, worker replacement and storage pressure. Record completions
from observed effects, including the expected disabled behavior in the
baseline. Return this shape on successful stop.

```json
{"chat":1440,"large-log":1,"duplicate-alert":100,"slow-model":1,"abort-stream":1,"replace-worker":1,"storage-pressure":1}
```

Every sample requires all the fields below as nonnegative integers. Track
new OOM kills, repeated writes and recorded provider calls cumulatively since
start. Report interval peaks for gauges so transient queue or storage
overshoot is visible. Use zero for an absent worker in the disabled phase.
Age measures the oldest input in seconds. Fail the sample for unavailable
inputs, including gaps in monitoring during replacement.

```json
{
  "sequence": 1, "age_seconds": 2, "queue": 0, "retained_bytes": 0,
  "oom_kills": 0, "duplicate_writes": 0, "provider_calls": 0,
  "db_connections": 2, "disk_bytes_per_second": 4096,
  "backend_millicpu": 25, "backend_memory_bytes": 104857600,
  "db_millicpu": 10, "db_memory_bytes": 67108864,
  "worker_millicpu": 0, "worker_memory_bytes": 0
}
```

## Verify the real monitor alert burst

The new workload requires an upgraded adapter and a newly approved manifest
pin. Older adapters and count-only evidence cannot pass. The fixture and all
alert payloads remain synthetic. The HTTP handler, authentication, monitor
admission, deduplication, and persistence come from the deployed backend.

At hour four, send 100 authenticated requests through
`POST /api/v1/ai/admin/monitors/{id}/events`. Use a scoped disposable admin
identity, the prepared event monitor and one shared eventId derived from the
trial ID. Send source `alert`, origin `alertmanager`, transition `firing`,
the pinned target UID and the same rule revision on every delivery. Use a
current observedAt in each phase. Give each HTTP exchange its own opaque
correlation identifier. Record actual backend responses for every exchange.
Queue the bounded burst at injection time and acknowledge the driver
within three seconds. Pace this dedicated fixture below the event endpoint's
four requests per second after the initial burst of 16. Use a 300-second
queue lifetime and keep all deliveries inside it. A direct service call,
written database row, simulated
HTTP response or successful injection acknowledgment cannot serve as evidence.

In the enabled phase, verify each response confirms admission and supplies a
nonempty jobId. All 100 responses must resolve to the same job. Independently
observe all durable monitor runs linked through the monitor event and job
records for this cohort during the trial. Include a job that completed or
expired before the final evidence read. In the disabled phase, verify each
exchange reaches the backend and receives the expected AI-disabled response,
and verify the absence of durable runs. Discard evidence from earlier trials
before start. An authentication error, timeout, missing observation or adapter
retry cannot substitute for the expected disabled behavior.

Return the following shape from `GET /v1/{phase}/monitor-alert-evidence`
immediately before cleanup. The abbreviated example shows one of the 100
receipts. Replace placeholders with actual measurements.

```json
{
  "trial": "<X-Trial-ID>",
  "phase": "on",
  "cohort": "<cohort digest>",
  "deliveries": [{"delivery":"<HTTP correlation digest>","cohort":"<cohort digest>","outcome":"admitted","job":"<returned job digest>"}],
  "jobs": [{"cohort":"<durable event cohort digest>","job":"<persisted job digest>"}]
}
```

Use lowercase `sha256:<64 hex>` digests throughout. Compute the cohort from
the trial ID, monitor ID, rule revision, source, origin, transition, target
UID and eventId using a consistent unambiguous encoding. Derive each receipt
from its observed exchange. Resolve the durable event identity and job through
the store independently. Match the 100 distinct exchange identifiers and one
durable job to that same cohort. For the baseline, return outcome `disabled`, an empty job string
per exchange and an explicit empty jobs array. Keep payloads, labels, tokens,
raw identifiers and findings out of responses. The driver retains only
`monitor_alerts.verified_deliveries` and `monitor_alerts.distinct_jobs` in
each phase's report. The cohort must match across both phases.

## Read the evidence

The version 1 report includes per-phase counts, error rates, peak metrics,
completed scenarios and nearest-rank p95 times in nanoseconds. Each operation
must have a full schedule of successful reads (at least 1,000), a positive
baseline and an on/off ratio at most 1.10. Any ordinary read failure, new
OOM kill, duplicate write, queue above 20, quota excess or observed AI
activity during the baseline fails the gate. Missing measurements, stale
inputs over 60 seconds, incomplete scenarios or absent AI-on traffic leave
the result inconclusive. Both outcomes exit nonzero. Only a complete pair
with `passed: true` qualifies. The adapter's trusted measurements and the
reviewed provisioning record are required for interpreting the result.
