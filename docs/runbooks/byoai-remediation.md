# Replay a Deployment scale-up

**Installed execution is locked.** This simulator checks a hypothetical rule
against manually entered observations. It cannot approve, queue or send a
replica change. It makes no inference request and creates no background
collector. An eligible trial is evidence for review only.

## Before recording

1. Apply migration 64. With AI already configured, set the Helm value
   `ai.simulation` to `true` for the backend, or set
   `KUBECENTER_AI_SIMULATION=true`. The default is off. Keep the existing
   [monitor identity and delegation controls](byoai-monitors.md).
2. Sign in as an installation administrator who owns an active monitor
   pinned to one Deployment. Select its cluster. Under **AI Operations**,
   choose **Inspect monitor** and expand **Scale-up simulation**. A different
   administrator cannot replay the owner's monitor.
3. Verify the displayed namespace, name, UID and delegated identity. The
   backend rechecks the live monitor and its current access, including
   read-only Kubernetes checks. A failed authority check can suspend the
   monitor and cancel pending work under the existing monitor safeguards.
   Resolve a suspension before proceeding.

## Record and interpret a trial

Replace the sample values with a sanitized recording. Samples and manually
entered readings are unverified. Keep the source and timestamp of the
recording in the restricted review record. Never paste logs, secrets,
prompts, tokens or manifest text into the form.

- Enter the observed UID, decimal resource version, health, autoscaler
  ownership and replica count. CPU is the percentage of capacity from
  0 to 100. Leave CPU blank for missing data. Use **Unknown** when health
  or autoscaler ownership cannot be established.
- Enter observation and replay times in UTC. The observation must precede
  or equal the replay time by at most 60 seconds. The replay cannot be in
  the future. Use the actual prior attempt count, last attempt time and
  number of active operations. Eligibility requires no active operation.
- Set a range within 1–1,000 replicas, an increase of 1–5 and a CPU
  threshold of 1–100%. The proposal must fit without clipping. Choose a
  cooldown of 60–86,400 seconds, an attempt budget of 1–10 and a health
  deadline of 1–900 seconds. The deadline must fit within both the allowed
  window and the authorization period at the replay time.
- Select **Record simulation**. Save the trial ID, rule, observation and
  full check list in the review record before leaving. Changing inputs
  clears the displayed result. The interface has no historical trial viewer.

| Expected result | Recording to replay |
| --- | --- |
| Eligible, 4 replicas | Degraded, 3 replicas, 90% CPU, threshold 80%, add 1, maximum 5, confirmed unmanaged, all safeguards pass |
| No-op | Same evidence but healthy, or CPU below threshold |
| Blocked | Repeat separately with missing CPU, replaced UID, HPA ownership, expired authorization and an unelapsed cooldown |
| Blocked | Repeat with unknown health or ownership, stale evidence, an open operation, no attempts left or insufficient time to verify health |

Safety checks take precedence. The final two checks explain whether health
and CPU triggered the rule. A false trigger with passing safeguards is a
no-op. Other effects are rejected. No trial consumes a real attempt or
creates a reusable grant.

The trial ID is the operation ID for `remediation.simulate` audit events.
A successful request records the replay outcome in the tool field as
`simulation.blocked`, `simulation.no-op` or `simulation.eligible`.
An audit success means the simulation was recorded. The rule, readings and
checks are encrypted and count toward retained content. Cleanup starts 30
days after recording, independent of the simulated date. Bounded sweeps can
lag during outages. Audit metadata has separate retention. Follow the
[guarded rollback procedure](byoai.md#pilot-and-rollback) on downgrade.

## Independent safety review before any canary

**Status is pending.** Keep autonomous execution unavailable until an
independent reviewer records a decision. Code review and automated tests
alone cannot satisfy this gate. Attach the following to a restricted change
record and identify the reviewer, date, commit, operator and disposable
target. The rule author cannot approve their own evidence.

1. **Evidence.** Compare each replay above with its source recording.
   Verify the registration, monitor revision, identity, actual ownership,
   time bounds and trace. Reject unexplained discrepancies. Check the
   audit receipt for every trial. Confirm no workload writes occurred.
2. **Alerts.** Identify the on-call recipient. Demonstrate delivery of a
   redacted test alert and acknowledgement for lost telemetry, unexpected
   effects, failed verification and limit exhaustion. Record delivery times.
   This simulator emits no operational remediation alerts.
3. **Stop.** Exercise **Global pause** on a disposable installation.
   Verify submissions fail and no dispatch begins. Disable the simulation
   setting, verify it stays off after restart and check existing monitor
   status. A pause cannot recall a previously submitted workload change.
4. **Recovery.** Inspect the live Deployment UID, replicas, health, controller
   ownership and outstanding operations. Reconcile uncertain outcomes before
   any manually approved correction. Exercise **Resume AI** only with the
   operator's approval. Confirm that no trial is replayed automatically.
5. **Decision.** Record approval or rejection, unresolved risks, stop
   authority and the recovery owner. Missing evidence, an unreachable
   recipient or uncertain recovery blocks progression.

## Remediation canary

Independent operational review is pending. Leave `ai.remediationCanary`
at its default of `false`. With AI enabled, requesting the canary through
Helm or `KUBECENTER_AI_REMEDIATIONCANARY=true` on the backend lets an
administrator see **Locked** under **AI Operations**. The backend has no
installed source of approved permits or trusted triggers. Ordinary monitor
identities retain their read ceiling. No UI or API can arm the canary,
promote a simulation, or turn a monitor event into a write.

### Isolated qualification

The launch suite runs `TestAILaunchClusters/TestAICanaryScale` in a fresh
namespace on the first of two disposable kind clusters. Approval, level-4
authority, the event, degraded service metrics and the alert recipient are
test fixtures. The Deployment, delegated Kubernetes request, rollout,
PostgreSQL audit and change receipt are real. The fixture scales one
Deployment from one replica to two, checks the observed generation and
availability, and rejects a second trigger. The browser test uses a
simulated API. Neither test supplies operator approval or proves delivery
to a real on-call recipient.

The canary requires a separate expiring rule, independent reviewer,
effective level 4 on both checks, active pinned monitor and exclusive
control of one disposable target. It reads current ownership and rollout
state and tests the UID, resource version and replica count in the scale
patch. A separate HPA can still appear between the last ownership read
and the patch. Exclude other writers and controllers for the entire trial.
The only allowed action is a single bounded scale-up. Any uncertain
response, changed access, unexpected impact or missed health deadline
stops the trial. Success also exhausts the permit.

### Stop and reconcile

1. For a running or ready trial, an unrestricted administrator can use
   **Stop canary** even during global pause. The installation-wide
   `POST /api/v1/ai/admin/remediation/stop` takes an empty JSON object.
   Stop cancels pending work. A submitted change can still complete.
   **Resume AI** cannot rearm a stopped canary.
2. If confirmation or notification fails, keep AI paused and inspect the
   target directly. Correlate the operation ID with the change receipt,
   `plan.execute` audit entries for `remediation.canary` and any
   `operations.pause` entry for `remediation.stop`. A stop before dispatch
   can have an operation ID without a receipt. A successful patch receipt
   alone does not establish health.
3. Check UID, generation, replicas, ownership and readiness. Do not retry
   or automatically reverse a write. Record the outcome with the recovery
   owner. Disable the request before restart. Require a new independent
   review for every further trial.

Before a separate rollout, demonstrate durable single-use authorization
and revocation across restarts and replicas, trusted event and metric
sources, exclusive ownership, live alert delivery and operator recovery.
The isolated service's in-memory stop applies to that service instance.
The receipt protects against reuse of the same operation ID.
