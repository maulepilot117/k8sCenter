# AI export policy

The policy API checks eligibility. It never contacts a provider or grants user consent.
The routes are off by default. Enabling them requires `KUBECENTER_AI_ENABLED=true`,
PostgreSQL and a dedicated `KUBECENTER_AI_ENCRYPTIONKEY` of at least 32 bytes.
To disable AI, turn the flag off and keep the schema. See the
[migration notes](../store/migrations/NOTES.txt) for an offline downgrade.

Administrators read `GET /api/v1/ai/admin/policies` for the selected cluster and
send the complete replacement to `PUT /api/v1/ai/admin/policies`. Keep the returned
`clusterId`, `generation`, `bindingId` and `revision`. A conflict requires a fresh
read. Use a fresh UUID as `operationId` for each update and reuse it only for
identical retries. An empty `grants` array revokes all routes for that registration.

## Sharing a gateway

Use one grant per route revision. For a gateway such as LiteLLM or OpenRouter,
put the destination's mandatory rules on the grant and list the permitted
agent revisions and models under `assignments`. This example is one entry in
`grants`. Replace the sample target with the exact Kubernetes object and UID.

```json
{
  "id": "854350b1-3e87-4c3f-9ced-1b325e261dc0",
  "routeId": "team-gateway",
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

The server selects the model and agent from the grant. There is no default
assignment. For a single binding, existing grants with top-level `agentId`,
`agentRev` and `model` still take only `grantId`. Use one representation per
grant. Each shared grant supports up to 64 distinct assignments, with up to
32 rules per assignment and 32 on the grant. The complete request must fit
within 128 KiB.
