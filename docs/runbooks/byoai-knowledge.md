# Knowledge and sharing

AI is off by default. Saving an item is an explicit action. No background
process learns from conversation history. Use the signed-in web session,
the selected cluster and the normal API mutation headers. Paths below are
relative to `/api/v1/ai`.

## Save and inspect

Send a `POST /memory` request with a reviewed item. For example, a personal
preference only needs these fields.

```json
{"kind":"preference","content":"Use compact tables for comparisons."}
```

- A `preference` is private. It cannot include sources or an audience.
- A `runbook` contains user-authored guidance. A `fact` must reference at
  least one investigation. Include all contributing investigation IDs in
  `sourceIds` when saving derived text. The server expands every referenced
  thread into its contributing grants and evidence checks. Free text alone
  cannot establish provenance. Never paste restricted evidence into guidance.
- Use `audience.users` for account IDs and `audience.groups` for current
  Kubernetes groups. An empty audience keeps the item private. A reader
  must be the owner or match a user or group and pass every source check.
  The audience is limited to 32 entries. Up to eight investigations and
  64 grant snapshots can contribute. Text is screened and limited to 8 KiB.

| Operation | Request |
| --- | --- |
| List accessible items | `GET /memory` |
| Browse the next unfiltered page | `POST /memory/search` with `{"query":"","page":1}` |
| Search | `POST /memory/search` with `{"query":"rollout","page":0}` |
| Inspect or export | `GET /memory/{item}` or `GET /memory/{item}/export` |
| Correct | `PATCH /memory/{item}` with the full input and current `revision` |
| Forget | `DELETE /memory/{item}` with `{"revision":1}` |
| Find records you own | `GET /memory/owned`, then `GET /memory/owned?after={lastId}` |

Use **Previous** and **Next** with or without a search term. The API uses
zero-based pages ordered by latest expiry and ID. Use `GET /memory` for the
first unfiltered page. Later unfiltered pages require an explicit empty
query and a positive page number. Missing and whitespace-only queries are
invalid. Each page covers up to 50 candidates, or 8 for LDAP sign-ins
to limit repeated directory lookups. Advance the page even if access checks
or keyword filtering removed all matches. There is no total count.
Concurrent changes can shift pages. The separate owner inventory uses ID
order and returns only the identifiers and revisions needed to delete or
revoke items, even after losing access to source content. Use a fresh
inventory after a conflict. Corrections replace the prior text, keep the
original sources and observation time, and increment the revision. An
expiry may be shortened with an RFC 3339 `expiresAt` value.

When you edit sourced text, the server checks the current grants, scopes
and evidence against the saved snapshot. If a follow-up added evidence
such as pod logs, the edit returns 409. Review the updated investigation
and save a new item. After natural thread expiry, you can still read,
export and restrict the original snapshot while its saved grants remain
valid, but you cannot change the text.

## Retry a create safely

Send an `Idempotency-Key` header on every `POST /investigations/{id}/shares`
and on `POST /memory` whenever the audience is nonempty. The header is
optional for private creates. Generate the key once per new item, using
Unix time in milliseconds, a dot and a lowercase UUIDv4. In a browser use
`Date.now() + "." + crypto.randomUUID()`. Keep the key with the pending
request. The server accepts keys up to one hour old and allows one
minute of forward clock skew.

If the response is lost, repeat the same request with the original key,
account and cluster. A successful retry returns the same item after fresh
authorization. A different payload, a correction or a revoked item can
produce a conflict. On conflict, loss of access or key expiry, check
`GET /memory/owned` before creating a new item. A new key creates a
separate item with independent access. Publication and its successful
audit outcome commit together. The audit record prevents an old retry
from restoring a revoked item even after cleanup.

## Share a reviewed summary

Use `POST /investigations/{id}/shares` with a nonempty audience and your
reviewed summary. The path identifies the owner’s saved investigation.

```json
{"audience":{"groups":["oncall"]},"content":"Review availability before the next rollout."}
```

Use `PATCH /investigations/{id}/shares/{item}` with the full new summary,
audience and current revision to change an invitation. Revoke with
`DELETE` on the same path and the current revision. A recipient can read
the summary through the memory API. A share confers no access to private
messages, credentials, instructions, approvals or the owner's session.

For updates, request `GET /investigations/{id}/shares/{item}/events?after=0`.
Save the returned revision and use it as the next `after`. Each request
reauthorizes the entire summary. A newer revision returns one NDJSON
snapshot. An unchanged revision returns 204. On 404, clear displayed and
cached content and offer to regenerate using accessible evidence. A
stale edit or a future revision returns 409. A changed registration, grant,
route revision, resource UID or subresource permission can hide all of a
mixed summary. Recreate a summary using newly authorized evidence.

## Work with an investigation team

Open **AI workspace** and select an existing, saved investigation.
In the workspace, expand **Optional features**. Choose **Share investigation**,
write the summary you want colleagues to
see and enter account IDs or Kubernetes groups. The recipients open
**Memory** and select the summary. An invitation conveys no approval rights.
Only people who can still read every source can see the discussion.

The evidence timeline shows authorized source references and comments.
Use **Review report** to inspect the incident report before exporting it.
Check the incident audience separately before attaching any download.
Revocation cannot remove files that someone already downloaded.

| Operation under `/investigations/{id}` | Request |
| --- | --- |
| Inspect evidence and comments | `GET /timeline?share={item}` |
| Add a comment | `POST /annotations` with `{"shareId":"…","revision":1,"content":"Rollout confirmed"}` |
| Generate the reviewed report | `POST /exports` with `{"shareId":"…","revision":2}` |

A share holds up to 32 comments of 1,024 bytes each. A new comment
advances the share revision. Reopen the timeline after a conflict.
Correcting the summary or changing its audience clears the discussion.
Comments stay out of regular memory exports and model requests. To
withdraw the invitation, open it and choose **Revoke access**.

## Use an item in an investigation

Include `"temporary":true` and a single `memoryId` in a new investigation.
The effective grant must allow the `memory` field. For sourced items, the
agent, assignment, route, model and profile must match and the new scope
must cover every source. Review the exact transfer preview before giving
consent. Memory is untrusted input. It grants no tools or privileges.
Changing the item or handing off requires a new investigation. No
temporary investigation is eligible as a saved source. There is no
automatic retrieval, vector index or embedding transfer.

## Retention, recovery and backups

Migration 60 adds encrypted scope and content records. PostgreSQL keeps
the identifiers, cluster binding, audience selectors, source references,
expiry and key versions needed for discovery and cleanup. Restrict access
accordingly. Saved items expire after 90 days by default. A private thread's
normal 30-day expiry leaves its explicitly saved snapshot in place. Explicit
deletion of a live source hides dependent items. Removing a remote cluster
deletes its saved items and encrypted content in the same transaction,
releasing their quota. Forgetting hides the item immediately.
Cleanup removes up to 100 expired or deleted items, including
their content and index entries, each pass. Maintenance normally runs
every minute with AI enabled and hourly when disabled and caught up.

An authorized transfer already sent cannot be recalled. Deletion leaves
mandatory audit metadata in place under its separate retention policy.
Write outcomes record the item ID and revision for corrections without
keeping replaced text. Review provider retention separately.

Database backups, replicas and archived WAL have their own expiry
schedules. Record the latest date on which a deleted item may be present
in a recoverable copy. Keep recovery keys separate through that date.
Before exposing a restored database, keep AI disabled, reconcile deletions
and revoked shares since the restore point, run expiry cleanup and verify
access with a separate account. See the [launch runbook](byoai.md) for
rollback guards and the [key retirement checklist](../../backend/internal/ai/README.md).
