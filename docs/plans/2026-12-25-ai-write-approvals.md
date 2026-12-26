# Optional approvals for AI-assisted changes

**Design proposal only.** The current release keeps human approval for
Kubernetes writes. Model export permission never authorizes a mutation.

## Decision to make

Allow an administrator to preapprove an exact class of low-risk actions
for a limited time. A user would still request each action. Autonomous
remediation would need its own policy and release review.

| Mode | User experience | Default |
| --- | --- | --- |
| Review each change | Inspect the diff, validation and impact before approving that plan. | All writes |
| Preapproved operation | See the matching rule, diff and rollback before choosing Run. No second confirmation for an exact match. | Disabled |
| Blocked | Explain the denial without offering execution. | Missing authority or unsupported action |

Start with one operation, changing replica count by one on a named,
non-production Deployment with no autoscaler. Require explicit lower and
upper bounds, at least one ready replica, spare capacity and a healthy
rollout. Exclude creates, deletes, image changes, new privileges, RBAC,
Secrets, storage, traffic changes, arbitrary manifests and multi-object
plans. Keep production changes under human review.

## Policy and enforcement

- In Cluster grants, separate **Model data** and **Change approvals**.
  Require administrator step-up to create a disabled-by-default rule.
  Pin the cluster registration, namespace, Deployment UID, exact assignment
  and agent revision, principal, allowed operation, replica range, expiry,
  hourly limit and cooldown. Show the audience and the resulting authority.
- Permit only grants that already authorize the operation. Respect denials
  and the most restrictive matching rule. Never let a model, workflow,
  instruction, read permission or default-agent change opt itself in.
- On the server, construct the exact patch, read the current object, run
  admission dry-run, check policy and impersonated RBAC, and display impact.
  Recheck at execution. Bind a single-use receipt to the policy revision,
  actor, session, object version and exact plan digest. Reject drift,
  revocation, expired receipts, duplicate attempts and unavailable checks.
  Require a fresh preview after drift. Never retry an uncertain mutation.
- Record who requested the action, which administrator authorized the rule,
  the before and after values, matching decision, receipt, result and health.
  Show the rule in Operations and offer immediate revocation and global pause.
  Stop further runs on failed health checks. Offer the prior replica count as
  a separate, freshly authorized rollback plan.

## Rollout and acceptance

Run in report-only mode first, comparing suggested decisions with actual
human reviews. Test mismatched targets, permission loss, stale versions,
parallel requests, budget exhaustion, provider injection, replay, restart,
audit failure, partial outages and emergency stop. Enable only on an opted-in
test namespace after independent review. Removing the feature flag must
restore per-change approval and invalidate outstanding automatic receipts.
