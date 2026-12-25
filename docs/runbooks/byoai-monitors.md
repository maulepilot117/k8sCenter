# AI monitor identities and events

Start with the [AI launch gates](byoai.md). Monitoring is opt-in. The backend
accepts typed transitions from an authenticated installation administrator
by default. Operators supply those transitions. There is no public webhook.
Separate opt-in rules enable periodic Deployment checks and Pod log samples.
Silence can mean missing input, denial, cooldown or a stopped worker.
Check the source and the run status before drawing conclusions about health.

## Delegate one target

1. Configure AI, PostgreSQL, encryption and the private worker channel. Start
   with the homelab profile, a small owner budget and human approval.
2. Choose a local owner with verifiable groups and unrestricted session scope.
   LDAP membership alone cannot establish current login eligibility or
   distinguish a reused DN. Sign-in-only identities such as OIDC cannot be
   revalidated here either. Use a local owner for this pilot.
3. Pin a shared connection revision and an imported streaming model. Publish
   a level 1 custom agent with the `metadata` v1 tool and fields `metadata`
   and `output`. Grant the owner that agent and route, exact namespace and
   target including UID. Keep a call, byte, token and cost budget for the owner.
4. The backend must be able to impersonate both the owner and the Kubernetes
   User `kubecenter-monitor:web-alert`. Bind that delegate to a namespaced
   Role allowing only `get` on `apps/deployments` with `resourceNames: [web]`
   in `prod`. Both subjects must pass access reviews and read the same UID.
   Reserve the `kubecenter-monitor:` prefix for these delegates.
5. Set Helm value `ai.monitorIdentitiesSecret` to the name of a dedicated
   existing Secret. Restrict writes to trusted operators. Only the backend
   mounts the read-only `identities.json` key. Outside Helm, set
   `KUBECENTER_AI_MONITOR_IDENTITIES_FILE` to the path of that file.
   Leaving the path unset disables monitor handling. A missing, invalid or
   expired delegation prevents authorization.

Use a strict JSON array of at most 1 MiB. Replace every example ID, UID,
generation, revision, expiry and budget with the reviewed values. Include
`assignmentId` on both sides if the grant needs one. The owner ID is the
local account ID and `ownerUsername` is its mapped Kubernetes username.
Never put login tokens or provider credentials in this file.

```json
[{
  "id": "web-alert", "ownerId": "a0d7f5e4-bd09-4e7b-9572-372677f5952a",
  "ownerUsername": "alice", "clusterId": "local", "generation": "local",
  "bindingId": "95bc4707-54eb-4697-8e75-0b8a82ecae8e",
  "grantId": "2445bfce-a793-43da-bcfa-e64a117f2572",
  "routeId": "046a5d45-6771-422f-bcab-f8f74b378245", "routeRev": 1,
  "source": "alert", "target": "apps/v1/deployments/prod/web/1340e215-81ca-4c97-b8bf-05678f9adeff",
  "unattended": false, "expiresAt": "2027-01-01T00:00:00Z",
  "budget": {
    "bytes": 4096, "bytesKnown": true, "inputTokens": 512, "inputKnown": true,
    "outputTokens": 128, "outputKnown": true, "costKnown": true, "costMicros": 1000, "currency": "USD"
  }
}]
```

## Preview and activate

Use the existing authenticated API and selected cluster. Paths below are
relative to `/api/v1/ai`. As owner, send the following body to
`POST /monitors`. The budget must equal the operator's per-call maximum.

```json
{
  "identityId": "web-alert", "grantId": "2445bfce-a793-43da-bcfa-e64a117f2572",
  "target": "apps/v1/deployments/prod/web/1340e215-81ca-4c97-b8bf-05678f9adeff",
  "source": "alert", "severity": "warning", "fields": ["metadata", "output"],
  "unattended": false, "audience": "owner", "destinations": ["inbox"],
  "budget": {
    "bytes": 4096, "bytesKnown": true, "inputTokens": 512, "inputKnown": true,
    "outputTokens": 128, "outputKnown": true, "costKnown": true, "costMicros": 1000, "currency": "USD"
  },
  "cooldownSeconds": 600, "queueSeconds": 300,
  "maintenance": [{"startMinute": 1380, "endMinute": 60}]
}
```

The example suppresses events from 23:00 through 00:59 UTC daily. Use
`[]` for no maintenance. Cooldown is 1–86400 seconds, queue lifetime
10–900 seconds from observation, bounded by authorization expiry.
Severity is `info`, `warning` or `critical`.

Review the draft, outbound prompt, route, agent revision, target and approval
mode. Only source and configured severity vary in the event prompt. It asks
for one read-only check. No raw event, object name, log, agent instructions
or mutation tool enters that prompt. Activate with `PATCH /monitors/{id}`
and `{"action":"activate","revision":1}`. Use the resulting revision for events.

## Submit and review a transition

The administrator verifies provenance, excludes monitor-generated events
and sends `POST /admin/monitors/{id}/events`. Use a stable event ID for
retries and the actual observation time in UTC.

```json
{
  "eventId": "incident-123", "observedAt": "2026-12-23T11:45:00Z",
  "targetUid": "1340e215-81ca-4c97-b8bf-05678f9adeff", "ruleRevision": 2,
  "source": "alert", "origin": "alertmanager", "transition": "firing"
}
```

| Source | Origin | Transition |
| --- | --- | --- |
| alert | alertmanager | firing |
| rollout | controller | failed (Deployment only) |
| diagnostic | diagnostics | degraded |

A suppressed event has no job ID. A repeated accepted event returns the
existing ID for the same revision. The owner can use `GET /monitors`,
`GET /monitors/{id}` and `GET /monitors/{id}/runs/{job}` to inspect the
latest 20 runs of an active revision and read individual results.
The inbox is private to the owner. External notifications default off.

The backend rejects an unattended configuration unless the operator also
allows it. Strict policy or a monitor configured with `unattended` set to
false holds the job locally.
Review the prompt and deadline, then send `POST /monitors/{id}/runs/{job}/approve`
with `{"revision":2}` as owner. Expired approvals cannot release work.
Interactive approvals cannot authorize monitor transfers. Approval and
dispatch audits share the job ID. An unattended dispatch has no human approver.
Treat failed or uncertain runs as missing analysis.

## Opt into timed collection

Use a separate identity and definition for each target. Set the same
`source`, UID-pinned `target`, `collection` and per-call `budget` in the
operator file and definition. Keep the owner budget and positive byte,
token and cost limits. Grant the exact tool and fields in both the
published agent and export rule. Set `fields` only in the definition.
Do not submit events for timed sources.

For `scheduled`, use a Deployment target as above, the `deployment-status`
v1 tool and `["output","status"]`. This example checks every five minutes.
The provider receives observed replica and ready counts in a fixed prompt.

```json
{"mode":"scheduled","intervalSeconds":300,"maxSeconds":10}
```

For `continuous`, pin one single-container Pod using
`core/v1/pods/prod/web/REPLACE-WITH-UID`. Both subjects need named
`get` access to `pods` and `pods/log`. Use the `logs` v1 tool,
`["logs","output"]` and a balanced or extended profile. This example
samples a closed minute and fits the 4096-byte example budget.

```json
{
  "mode":"continuous","intervalSeconds":60,"windowSeconds":60,
  "sampleEvery":2,"maxLines":100,"maxBytes":4096,"maxSeconds":10
}
```

- Use UTC intervals of at least 60 seconds that divide 86400 evenly.
  Log intervals can be at most 3600 seconds. Set `maxSeconds` to 1–30.
  Each log window covers 1 second up to the interval. Set `maxLines`
  to 1–200, `sampleEvery` to 1–100 and `maxBytes` to 1024–16384 for
  balanced or up to 65536 for extended, within the approved budget.
- The collector samples the first and every Nth distinct timestamp and
  message pair within the window. It counts whole-word error, fatal and
  panic matches ignoring case. Only sampled line and match counts and a
  truncation flag reach the provider. Raw lines stay out of storage.
  Caps, sampling and collection lag can hide errors. Empty samples are
  unavailable. A replacement Pod requires a new UID and approval.
- One backend collector checks for one due window every five seconds.
  It skips pre-activation data, maintenance overlaps and expired work.
  Queue lifetime starts at the UTC boundary. Pressure can interrupt a
  read. A restart can miss a window and catches up only the newest one.
  Stagger workloads or increase intervals and queue lifetime if overloaded.
- Check `collectionStatus` on `GET /monitors/{id}` for the next boundary,
  last claimed window and result. A stale `collecting` after a crash
  can persist until the next claim. Inspect the run for approval and
  provider outcome. Even a window with no error matches can incur a call.

The Networking and Storage specialists are available for separately
authorized interactive investigations. They summarize a pinned Service,
EndpointSlice, NetworkPolicy or PersistentVolumeClaim. They do not probe
the network or follow references to additional objects.

## Opt into incident delivery

For local targets, add `"delivery":{"incident":true}` in both the
delegation and definition. Keep `audience` set to `owner` and
`destinations` set to `["inbox"]`. A successful run can open one empty,
private incident for a trusted event, fewer ready than observed replicas,
or a sampled error match. The provider response never selects delivery.
Remote capture is unsupported.

For a minimal push, also set `channelId` to one registered mobile device
UUID and `recipientId` to the local owner's immutable account ID inside
both delivery objects. Enable FCM and re-register older devices after
migration 000058. The account ID and Kubernetes username must both match.
The message contains only a generic status and protected incident path.
Delivery is at most once. A crash or failed push can leave an incident
without a notification. Check the incident list independently.

## Suspend, change or roll back

- Use `POST /monitors/{id}/disable` with the current revision. Disable before
  removing the file or turning off worker access. No action recalls data
  already transmitted.
- Changes use PATCH with `action`, current `revision` and a full `config`.
  Owner `edit` returns a draft. Loss of verifiable authority suspends an
  active monitor on recheck. An administrator must review and `reassign`
  with `ownerId` and matching delegation, then the owner reviews and activates
  the draft. Previous revisions' findings are inaccessible.
- One definition occupies each delegation per cluster. The cluster limit is
  256, including disabled records. Reuse them by editing or reassigning.
  Private run content expires after 30 days. Accepted event hashes and job
  metadata persist for replay protection. Account for this storage over time.
- Prefer disabling monitoring and retaining the schema. Migration 000058
  blocks downgrade once collection or delivery has been configured, or
  specialist history would be lost. Migration 000057
  refuses downgrade while definitions, monitor consents or monitor audit
  history remain. Preserve the encryption keys and backups.
