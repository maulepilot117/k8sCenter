# Publish and run a reviewed workflow

A workflow is a versioned sequence of up to 20 read-only calls. A single step
can serve as a custom adapter by fixing approved inputs to non-sensitive
values. Later steps can also take typed values from earlier results. The
backend never runs scripts, evaluates expressions, starts local processes,
nests workflows or performs writes. Models and monitors cannot start runs.

## Build a workflow

1. Apply migration 63 and follow the [MCP pilot](byoai-mcp.md) to approve
   each remote tool. Verify the operation, destination and account lists.
   The server must enforce read-only permissions. Recheck this out of band
   when the service changes.
2. Select the intended cluster. In **Operations → Governance → Show optional features → Workflows**, choose
   **New workflow**. Enter a stable ID such as `metrics-check`. Workflow and
   step IDs start with a lowercase letter and contain up to 48 lowercase
   letters, digits or hyphens. Start at version 1. List exact account IDs,
   one per line. Each account needs both server and tool approval for
   every step.
3. Assign the step a unique ID and choose a reviewed tool. Check its
   destination and digest. Supply one required integer or boolean for each
   input. For a later step, choose an earlier output of the same type as
   the input source. Only backward references are valid. Anyone allowed
   to use this revision may see its constants. Never include secrets.
4. Set a timeout of 1–15 seconds per step and a shared budget of up to
   300 seconds. The sum of all timeouts must fit. Reserve extra time if
   participants may need to interrupt and repeat a step.
5. Choose **Test workflow** to run the mappings locally with synthetic
   outputs of zero or false. This checks types and references. No network,
   credentials or real results are used. Confirm that values may be sent
   between the named destinations and that their units make sense.
6. Choose **Publish workflow**. Publication repeats validation, pins the
   registration and approved tool revisions, and supersedes the prior
   version. Use **Reuse revision** to prepare the next sequential version.
   Disable a workflow in version history to block further use. Existing
   runs never migrate to a different revision.

For example, a source tool could take `minutes` and return `unhealthyCount`.
A second tool could accept that integer as `observedCount`. With two
10-second timeouts and a 30-second budget, one interrupted attempt can be
repeated. Before sending the second call, check that the receiving service
may see the count. The first approval cannot authorize the second transfer.

## Run and stop

- In **AI workspace → Optional features → Remote tools**, set a dedicated personal credential
  for each tool. Open **Workflows** and select **Start run**. Starting
  alone sends nothing to the remote services.
- Choose **Preview step** to see the exact values and destination. **Send
  once** authorizes only this step. A preview expires after at most two
  minutes. An approval is consumed once, even if the transfer fails.
  Repeat for each step. No chat, transcript or other cluster data is
  automatically appended. Direct MCP calls and workflows share one
  remote call slot per backend. A busy response does not spend approval.
- Each accepted attempt reserves its full timeout. Pausing invalidates
  the preview and interrupts active work. Resume requires a fresh preview
  and sufficient remaining budget. If time runs out, cancel and start
  a new run. Cancellation cannot recall data already transferred.
- **Run history** is private to the initiating account, sign-in session
  and cluster registration. The backend rechecks the live workflow,
  source grants, policy revision and all credential versions for result
  access and dispatch. After a change, review access and start a new run.
  No retry or continuation happens automatically after a crash or timeout.
- Global AI pause blocks new work and cancels in-flight transfers. Pause
  and cancel controls remain available. A disabled or replaced workflow,
  quarantined tool or revoked credential blocks subsequent steps.

## Retention and recovery

Runs expire 30 minutes after starting. Outputs are encrypted, dropped on
failure or cancellation and unavailable after expiry. Bounded maintenance
clears expired content and removes run history after 30 days. History
includes step and tool identities without raw output. Workflow definitions
and review history stay with the cluster registration. Removing a cluster
removes its workflows and runs. Mandatory audit metadata has separate
retention. Group `workflow.invoke` events by operation ID to inspect the
caller, step, tool, reviewer, destination fingerprint and outcome.

Review the [guarded rollback procedure](byoai.md#pilot-and-rollback) before
upgrading. The migration refuses to discard workflow data or audit history.
