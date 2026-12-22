import WidgetShell from "@/components/ui/WidgetShell.tsx";
// The classification and the ranking live in lib/, under test, and are shared
// with pod-restarts so the two cards cannot disagree about the same pod
// (D-10, KTD8). Do not inline them.
import { pendingPodsView } from "@/lib/dashboard/pod-health.ts";
import { registerWidget } from "@/lib/dashboard/registry.ts";
import { useSourceState } from "@/lib/dashboard/use-source-state.ts";
import type { ResourceListPage } from "@/lib/dashboard/wire-types.ts";
import { durationShort } from "@/lib/format.ts";

/** How many rows the card lists. The counts in the header cover the whole
 * page regardless, so the cap shortens the list without shrinking the
 * finding. */
const ROW_LIMIT = 6;

/**
 * Pods that are not up yet, longest-waiting first, with the unschedulable
 * ones leading.
 *
 * The two states are separated because they need different people. An
 * unschedulable pod is waiting on capacity, a taint or a node selector and
 * will wait forever until somebody changes something; a merely pending one is
 * usually a container that is still starting and will come up on its own. A
 * card that lumped them together would put a deploy in progress next to a
 * cluster that has run out of room and give them the same weight.
 *
 * An empty list here is a real finding rather than an absence of data: the
 * pods list is this widget's only source and it is required, so a refusal
 * renders the permission state and a failure renders the error state. By the
 * time the body runs, "no pods are waiting" is something we actually know.
 */
function PendingPods() {
  const page = useSourceState<ResourceListPage>("pods-list").data;
  const view = pendingPodsView(page, ROW_LIMIT);
  const waiting = view.unschedulable + view.pending;

  return (
    <WidgetShell
      title="Pending pods"
      action={
        waiting > 0 ? (
          <span
            data-testid="pending-pods-summary"
            className="text-xs"
            style={{
              color:
                view.unschedulable > 0 ? "var(--error)" : "var(--text-muted)",
            }}
          >
            {view.unschedulable > 0
              ? `${view.unschedulable} unschedulable`
              : `${view.pending} pending`}
          </span>
        ) : undefined
      }
    >
      {!view.readable ? (
        // The list route answered with something this build cannot read. The
        // empty state below counts zero because there was nothing to count,
        // not because the cluster is clean, and saying the latter over an
        // unanswered read is the failure this release exists to prevent.
        <p
          data-testid="pending-pods-unreadable-page"
          className="py-4 text-center text-xs text-text-muted"
        >
          The pod roll-up returned a result this card cannot read.
        </p>
      ) : waiting === 0 ? (
        <p
          data-testid="pending-pods-empty"
          className="py-4 text-center text-xs text-text-muted"
        >
          {view.truncated
            ? `No unschedulable or starting pods among the first ${view.counted}.`
            : "No unschedulable or starting pods."}
        </p>
      ) : (
        <ul className="flex flex-col gap-1.5" data-testid="pending-pods-list">
          {view.pods.map((p) => (
            <li
              key={`${p.namespace}/${p.name}`}
              className="flex items-center justify-between gap-2 text-xs"
            >
              <span className="flex min-w-0 items-center gap-2">
                <a
                  href={`/workloads/pods/${encodeURIComponent(p.namespace)}/${encodeURIComponent(p.name)}`}
                  title={`${p.namespace}/${p.name}`}
                  className="truncate text-text-secondary no-underline hover:text-accent"
                >
                  {p.name}
                </a>
              </span>
              <span className="flex shrink-0 items-center gap-2">
                {(p.reason !== "" || p.state === "unschedulable") && (
                  <span
                    className="max-w-[9rem] truncate text-[11px]"
                    style={{
                      color:
                        p.state === "unschedulable"
                          ? "var(--error)"
                          : "var(--text-muted)",
                    }}
                    title={p.reason || "Unschedulable"}
                  >
                    {p.reason || "Unschedulable"}
                  </span>
                )}
                <span
                  className="font-mono tabular-nums text-text-muted"
                  title="Time since the pod was created"
                >
                  {durationShort(p.ageMs)}
                </span>
              </span>
            </li>
          ))}
        </ul>
      )}

      {view.truncated && (
        <p
          data-testid="pending-pods-truncated"
          className="mt-2 text-[11px] leading-snug text-text-muted"
        >
          Counted across the first {view.counted} of {view.total} pods.
        </p>
      )}

      <a
        href="/workloads/pods"
        className="mt-3 block text-xs text-accent no-underline"
      >
        View all pods
      </a>
    </WidgetShell>
  );
}

registerWidget({
  id: "pending-pods",
  title: "Pending pods",
  family: "workloads",
  scopes: ["overview"],
  sources: ["pods-list"],
  // No `familyStatus`: pods are core, present on every cluster, and a
  // refusal to list them is a permission fact the source state already
  // carries.
  //
  // Pinned on five sides -- here, two literals in registry_test.ts, the Go
  // catalog and two literals in parity_test.go (KTD7). Chosen once.
  minW: 3,
  minH: 3,
  defaultW: 4,
  defaultH: 5,
  modes: ["normal"],
  render: () => <PendingPods />,
});
