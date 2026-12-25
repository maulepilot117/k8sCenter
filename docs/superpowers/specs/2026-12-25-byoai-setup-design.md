# Guided AI setup in existing settings tabs

## Outcome

An administrator can take a saved shared connection from “Key saved” to a first read-only investigation without copying a user ID, Kubernetes UID, tool ID, or policy field. A user with shared access can tell what they can use without adding a personal key. Keep the AI switch, Homelab limits, grant and consent enforcement, provider coverage and existing advanced workflows intact. No changes to the running installation or live provider calls during development.

## Approaches

The user chose an interactive checklist above the existing AI Settings tabs. Each action opens and focuses an existing editor. This keeps one place to fix settings later and supports returning in any order. A separate wizard would offer a linear path but duplicate navigation and complicate partial setup. Changing labels alone would leave the manual lookups and model import unresolved.

## Experience

Illustrative administrator view with a saved Anthropic key on the local cluster.

```text
AI setup      local  /  Anthropic v1                 Hide details
✓ Connection     Key saved                         View connection
○ Model          Choose a model                    Find models
○ Budget         No active budget                  Set limits
○ Access         No one has access yet             Choose access
○ Verification   Needs a model and budget          Review checks
○ First use      Waiting for setup                 Check access

Connections   Agents   Tools   Workflows   Routing   Cluster grants   Budgets ...
```

- Show the next useful action, a short reason for every unavailable action, and links to fix prerequisites. Completed items stay clickable. Expand by default for incomplete setup. On narrow screens stack the rows and keep tabs reachable. Use the existing design system, keyboard controls, visible focus, status text and screen reader announcements. No modal wizard.
- Choose cluster via the existing selector. Show the connection and, when present, the specific model and agent assignment. Reuse a sole saved connection. Never require re-entering a stored key or allowing personal keys. Distinguish a saved key, observed model capabilities, an active budget, permission and actual user eligibility.
- Derive progress from server records for this cluster registration, connection revision and assignment. Refresh after saves, on return and on explicit recheck. Unsaved choices live in memory. Offer to discard unsaved edits on checklist navigation. Drop drafts and ignore late responses on session, privilege, registration or connection change. A reload restores saved work only. No keys, prompts, IDs or policy drafts in URLs or browser storage. Avoid polling or provider calls on page load.
- Keep all tabs usable independently. Links open Connections to add or reuse a connection, Routing for model selection and verification, Budgets to set limits, Cluster grants to choose access and Preferences to check personal eligibility. Keep emergency controls usable during partial failures.

## Choose access

In Cluster grants, use the same editor for the checklist and direct entry. Start with the intent and a plain-language review. Defaults below are proposed for new grants only.

| Preset | Access and evidence |
| --- | --- |
| Read-only investigation | SRE, level 1, Restricted, selected Deployments. Grant prompt, instructions, output, graph and status. Use dependency-graph and deployment-status. |
| Troubleshooting with logs | Level 1, Balanced, selected Pods with log access. Grant prompt, instructions, output and logs. Use logs. Require an eligible agent with that tool and an explicit log disclosure. |
| Change proposals | Deployment agent, level 2, Restricted, selected Deployments. Grant prompt, instructions, output and status. Use deployment-status for change review. No apply permission. |

Offer compatible published agents. For unavailable combinations show why and link to Agents, including when a custom agent is needed for logs. Do not extend built-in tool permissions. Keep manual selection, staging and rollback in Advanced. Mark customized presets and show changes before overwriting custom values. Set strict consent on and propose a visible 30-day local expiry. Never auto-save a grant.

- Audience defaults to “Only me”. Search local users by display name and username, persist exact account IDs. Offer the signed-in principal and known Kubernetes groups from authorized records plus exact manual entries for external identities. Explain that a user must satisfy both filters when both are present. Never equate a role with a group.
- List namespaces and resources using existing caller-authorized APIs for the selected cluster. Fetch on demand with bounded pagination, search, and retry. Show kind, namespace and name. Pin exact current UIDs behind the scenes. Exclude Secrets. Enforce the 32-target limit, clear incompatible selections with warning and recheck identity before save. Fail closed on lost access, deletion or UID change. Require deliberate reselection. Distinguish partial lists, no matches and forbidden reads.
- Review who can send what, destination and model, targets, expiry, approval frequency, excluded data and maximum actions. Explain when related Pods and ReplicaSets are outside scope. Preserve other grants, deny rules and assignments. For an existing route revision offer adding a compatible assignment under the same rules or explicitly editing shared rules with an impact summary. Never merge broader permissions implicitly. On a conflict reload current policy and require review.

## Model discovery and verification

- Find models is an explicit administrator action. Discover available models automatically for a stored connection where the provider permits enumeration. Show the destination and explain that only a provider catalog request is sent. Use server-side credential resolution, route and tenant restrictions, approved endpoints and DNS controls, timeouts, request limits and audit. Keep model names private to authorized principals. Never follow provider pagination links to arbitrary hosts. No prompts, cluster data or credentials in the UI response.
- Cover every connection type with an explicit capability path. Implement end-to-end Anthropic first, then providers with a supported catalog, then approved model selection for restricted gateways, private or cloud identities and providers without listing. Existing adapters only check a pinned model. Add a distinct bounded catalog operation scoped to the same installation policies. Never enumerate beyond a gateway allowlist, bypass a gateway, or imply an empty list means an invalid key. Manual IDs and current trusted reports remain supported. The browser cannot attest capabilities.
- Selecting a model stages the choice for the grant. Saving a built-in agent grant needs no model report. Verification for that assignment follows the saved grant and budget. To avoid a dependency cycle for custom agents, use a compatible built-in assignment with explicit approval or an operator report before publication. Do not create hidden grants.
- Show verified, unsupported and unknown separately for streaming, usage, context, tools and structured output. Obtain context and feature claims from trusted provider-specific metadata or a validated operator report. Check compatibility against the selected workflow. An unverified requirement remains a blocker with specific remediation. Never infer capabilities from a model name or successful streaming. Keep the audited operator import available as a fallback for unsupported evidence.
- Verify model opens a review of the exact destination, fixed synthetic prompt, limits and possible charge. A single-use confirmation permits one bounded probe. Reuse the backend approval, budget reservation, pause and audit protections. No customer evidence, arbitrary prompts, retries or automatic paid tests. Bind the job and result to the connection revision, approved model and authorized session. Revalidate before send and persistence. Rejection, revocation, cancellation, timeout and unknown billing have explicit outcomes. Preserve newer observations and discard stale results.
- In Budgets explain the window in local time, request count, token and byte reservations, and cost in normal currency units where pricing is known. Show limits and remaining capacity independently. Warn if the first request cannot fit or exact cost cannot be enforced. Suggest conservative values based on verified limits. Never commit a budget automatically. Show the cluster-wide scope and any other applicable caps.

## Readiness and personal access

Recheck against the current server policy, model evidence, active budget and capacity, worker availability, pause state, agent revision, audience and live target authorization. Prefer existing authenticated endpoints. Add narrowly scoped backend checks where the client lacks facts. No real provider or trial requests for readiness. Separate installation readiness from “Can I use this?” for the signed-in user. Never promise another user's access. Show unknown or partial results explicitly. Disable the final shortcut when blocked. A ready deployment investigation links to the pinned Deployment and its existing Investigate with SRE flow. Sending still requires the normal evidence preview and consent.

In AI Preferences, lead with eligible shared access and its use action, scoped to the effective model list. Keep personal credentials separate. Hide administrative connection details, other audiences and key status from ordinary users. When personal keys are unavailable replace the unexplained disabled button with guidance, including a link to Connections for administrators. When allowed, label the action “Add personal key”. Distinguish an unavailable service from no access. Preserve revoke and rotation controls. Replacing a shared connection must explain affected grants, capabilities and dependent keys before confirmation.

## Verification authority and first use

For a shared connection, only a signed-in administrator who independently qualifies for the chosen grant and its targets can initiate and approve the same test. Check the same identity, session, cluster, route, model, assignment, policy and budget again at dispatch. If the operator is outside the audience, show “Verification needs an eligible administrator” and offer existing trusted evidence or operator import. Never silently add the administrator or borrow another user's consent. An already verified model on this route revision can be reused after checking the required capabilities. No additional charge is needed.

For the direct Anthropic integration use [List Models](https://platform.claude.com/docs/en/api/models/list) with the saved credential. Validate the canonical ID against the catalog. A positive model input limit may provide a conservative ceiling for the combined reservation, respecting any smaller output limit. Null, out-of-range or contradictory metadata cannot establish support. A listed model still needs verified streaming. No generic tool support can be derived from a vendor-specific feature flag. Run the same matrix for OpenAI, Gemini, Azure OpenAI, Bedrock, Vertex AI, Ollama, LM Studio, vLLM, LiteLLM, OpenRouter and custom compatible endpoints, with an explicit supported discovery or manual path for each.

“Ready” describes the selected workflow for the current user at the time of the check. Verify intent, level, data profile, tool and field compatibility in addition to the common prerequisites. Show a target chooser if multiple pinned targets qualify. Recheck access and UID on opening. “First use” offers a next action and never requires sending data to complete setup.

- Read-only investigation opens the Deployment and **Investigate with SRE**.
- Log troubleshooting opens logs for an eligible single-container Pod. Let the user select timestamped lines within the last hour and choose **Explain selection**. Do not collect logs from Settings.
- Change proposals open the selected Deployment's **Review change with AI** entry. Explain that this reviews live state and does not send draft YAML.
- Other published agents link to **AI workspace** when the selected assignment can start a conversation. Do not label them ready for a specific action unless the backend accepts that intent. A configuration for another audience may be complete while personal access remains unavailable.

## Delivery and acceptance

Use the existing Astro/Preact and Go stack. Keep the existing advanced APIs compatible. The builder may choose component boundaries, endpoint names and visual details.

1. Checklist, plain-language shared versus personal access, and navigation to existing tabs. Show unresolved prerequisites honestly from day one.
2. Guided grants, audience and resource selection, presets, conflict review and budgets.
3. Catalog discovery, consented verification, readiness checks and first investigation entry. Test provider differences with synthetic fixtures. No live credentials in tests.

Exercise the full journey starting with one saved Anthropic connection, no model report, no grants, and no budget. A local administrator should reach the investigation preview entirely through the tabs when the provider supplies the required metadata. Verify a second visit, disabled AI, an ordinary shared user, personal-key access, multiple clusters, rotation, expired grants, missing permissions, provider failures and overlapping budgets. Confirm denied or cancelled actions make zero provider calls. Check a stale UID, stale response after switching clusters, and a policy edit by another administrator. Verify keyboard and mobile layouts and run end-to-end tests against a fake provider. Keep homelab deployment, external spending, scope expansion and changes to remediation policy outside this work.
