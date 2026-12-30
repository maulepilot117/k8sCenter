# Review a remote MCP tool

Use this pilot for a named user making a single read in **AI workspace → Optional features → Remote tools**.
Nothing runs on a schedule. Agents, chat and monitors cannot call these tools.
With migration 63, [reviewed workflows](byoai-workflows.md) can pass mapped
results between tools, including across destinations. Review each destination
and its arguments before approving that step.
No local process, stdio transport, prompt or resource retrieval is available.

## Before approval

1. Follow the [BYOAI installation checklist](byoai.md). Apply migration 62. The
   backend needs PostgreSQL, its AI encryption key and working session checks.
   No workers or provider connections are required for these reads.
2. Confirm the exact HTTPS URL, server name and version, the complete
   `tools/list` entry and the server's authorization policy with its operator.
   The installation's destination policy applies. Private-only installations
   require the configured internal service. Gateway-only installations also
   require an exact entry in the gateway allowlist. Never put a secret in a URL.
3. Verify that the service and this capability cannot write, even with
   adversarial arguments. Check upstream permissions and restrict the dedicated
   account to this audience and read scope. A hint or digest cannot prove how
   a remote service behaves. Require the server to validate audience and issuer
   and reject forwarded credentials. Follow the [MCP security guidance](https://modelcontextprotocol.io/specification/2026-07-28/basic/security_best_practices).
4. In **Operations → Governance → Show optional features → Tools → Review new tool**, verify the selected
   registration. Enter exact account IDs, one per line, for the server and
   the tool. Only accounts on both lists can use this approval. Record
   separate evidence for each decision, such as ticket numbers. Do not
   include sensitive data. Paste the exact definition and attest to both
   read-only checks. One administrator records both decisions. Approval
   performs no remote discovery. The approval is specific to this cluster
   registration, destination and tool and is independent of model grants.

An example accepted definition follows.

```json
{
  "name": "status",
  "annotations": { "readOnlyHint": true },
  "inputSchema": {
    "type": "object",
    "properties": { "minutes": { "type": "integer" } },
    "required": ["minutes"],
    "additionalProperties": false
  },
  "outputSchema": {
    "type": "object",
    "properties": { "healthy": { "type": "boolean" } },
    "required": ["healthy"],
    "additionalProperties": false
  }
}
```

## Run a read

1. Open **Remote tools**. Verify the URL and definition. Save a personal,
   destination-specific opaque bearer issued by the remote operator. The
   token is encrypted at rest. k8sCenter cannot infer the actual scope of
   an arbitrary opaque value. Never reuse a platform, Kubernetes, provider
   or gateway credential. Interactive OAuth and JWT credentials are unsupported.
   For LDAP users, MCP tokens are bound to the sign-in that saved them because directory
   names can be reassigned. After signing in again, enroll a new token. Saving
   it replaces the previous sign-in's credential and invalidates old previews.
   Revoke the old token at the remote service when retiring an account.
   If an approval or credential changes while the editor is open, refresh
   the tool and review its current state before submitting again.
   API clients must send the observed `credentialRevision` as the POST
   field `credentialVersion`, using zero before first enrollment. A revision
   can outlive revocation. Only a positive `credentialVersion` in the tool
   response indicates a usable credential for this sign-in.
2. Supply non-sensitive values. **Preview request** shows the destination,
   tool and arguments without contacting the service. **Send once** spends
   the approval, even on a failed dispatch. Previews expire after two
   minutes. Changed inputs, sessions, credentials, cluster bindings or
   policy revisions require a fresh preview.
3. The backend checks the server identity and tool list before each call.
   Requests include protocol metadata, the dedicated credential and, on the
   call, the tool name and explicit arguments. They exclude chats, logs,
   Kubernetes objects and application credentials. The user sees only
   validated structured output. Results are neither saved to chat nor sent
   to a model. Confirm these boundaries using a synthetic server first.

## Supported profile

The client implements a restricted subset of the [2026-07-28 schema](https://modelcontextprotocol.io/specification/2026-07-28/schema)
over [Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http).
It sends three stateless requests, `server/discover`, `tools/list` and
`tools/call`. Require complete responses, discovery server identity, cache
metadata for discovery and listing, one unpaginated list of at most 128 tools
and JSON or a single final SSE message. No redirects, retries, session
negotiation or fallback to older protocols. The backend allows one remote
invocation per replica at a time with a 15-second client deadline and a
128 KiB limit per response.

Use only the four definition keys in the example. Both schemas must be
closed objects with up to 16 required booleans or safe integers. Output
must have at least one property. Descriptions, strings, optional fields,
extra properties and nested structures are unsupported. Return matching
`structuredContent` and empty `content` or one equivalent JSON text block.

## Stop and recover

- In the audit log, group `mcp.invoke` events by operation ID. The initial
  attempt records the request. A separate attempt with an allow decision
  must be durable before dispatch. It identifies the caller, reviewer,
  tool, approval ID and destination. The route contains the HTTPS origin
  and a SHA-256 fingerprint of the full normalized URL so the path stays
  private. This evidence survives cluster removal until audit expiry.
  An allow decision alone does not establish that a call completed.
- Use **Revoke credential** to remove your local credential and previews.
  Revoke the bearer with the remote issuer separately. A global AI pause
  blocks new work and cancels in-flight work. It cannot recall bytes sent.
- In **Operations → Governance → Show optional features → Tools**, inspect approval history. **Disable tool**
  ends access and removes all credentials and previews for that approval.
  Revocation and disable remain available during a pause.
- Identity or definition drift and unsafe successful results trigger
  quarantine. Check tool state and audit outcomes after any failure.
  Ordinary per-user access errors and tools hidden from that credential
  fail the request without disabling access for other users.
- Investigate out of band. Reconfirm both reviews and create a new approval.
  Each participant must supply a new credential. Never bypass the
  [downgrade guard](byoai.md#pilot-and-rollback) to clear history.
