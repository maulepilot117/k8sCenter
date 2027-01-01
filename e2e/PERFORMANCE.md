# Replaying performance fixtures

Use trusted local sources and installed dependencies. The runners use synthetic data.
For a normal checkout, run the browser commands at the repository root after
installing the e2e and frontend dependencies and Playwright Chromium.

| Profile | Command | What it verifies |
| --- | --- | --- |
| Routes | `node e2e/performance.cjs` | Build the production frontend first. Each route must load successfully and stay within its script budgets. Warm navigation and interaction checks also run. |
| Table v1 | `bun e2e/performance-table.mjs` | Search 10,000 rows, verify one match, restore the namespace, require the current ARIA row count and apply a watch update. |
| Table v1 before windowing | `bun e2e/performance-table.mjs pre-windowing` | Only for revisions that rendered every row. Checks all 10,001 DOM rows including the header. Uses the same search and watch checks. |
| Decoder v1 | `dart benchmark/run.dart` from the target mobile directory | Run after Flutter dependencies are installed. The launcher enables the VM service on the test process and loads the adjacent fixture. |

To replay copied scripts from an archive, set `KUBECENTER_PERF_E2E` to the
absolute directory containing the installed e2e package and
`KUBECENTER_PERF_FRONTEND` to the target frontend directory. Keep the Dart
launcher and test together and run the launcher by absolute path from the
target mobile package. No runner needs Git metadata.

Record the revision, profile, runtime and browser versions with the output.
The table reports lowercasing operations on fixture fields and the matched DOM
row count. The decoder measures 300 warmed decodes of 1,000 records per model.
Allocation deltas include measurement overhead, shown by the control.
The 16.67 ms counter is a host timing check. Measure frame delivery separately
on a release device.
