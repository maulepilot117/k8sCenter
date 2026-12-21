import { Timestamp } from "@/components/ui/Field.tsx";
import type { Condition } from "@/lib/gateway-types.ts";
import { conditionVariant } from "@/lib/status-colors.ts";
import { withUniqueKeys } from "@/lib/unique-keys.ts";

const CLASS = {
  ready: "text-text-secondary",
  failed: "text-danger",
  unknown: "text-warning",
};

export default function ConditionsTable({
  conditions,
}: {
  conditions?: Condition[];
}) {
  if (!conditions || conditions.length === 0) {
    return null;
  }

  return (
    <div className="mt-4">
      <h3 className="text-sm font-medium text-text-secondary mb-2">
        Conditions
      </h3>
      <div className="rounded-lg border border-border-primary overflow-hidden">
        <table className="min-w-full divide-y divide-border-subtle">
          <thead className="bg-surface">
            <tr>
              <th className="px-4 py-2 text-left text-xs font-medium text-text-muted">
                Type
              </th>
              <th className="px-4 py-2 text-left text-xs font-medium text-text-muted">
                Status
              </th>
              <th className="px-4 py-2 text-left text-xs font-medium text-text-muted">
                Reason
              </th>
              <th className="px-4 py-2 text-left text-xs font-medium text-text-muted">
                Message
              </th>
              <th className="px-4 py-2 text-left text-xs font-medium text-text-muted">
                Last changed
              </th>
            </tr>
          </thead>
          <tbody className="divide-y divide-border-subtle">
            {withUniqueKeys(conditions, (x) => x.type).map(
              ({ item: c, key }) => (
                <tr key={key}>
                  <td className="px-4 py-2 text-sm text-text-primary font-medium">
                    {c.type}
                  </td>
                  <td className="px-4 py-2 text-sm">
                    <span className={CLASS[conditionVariant(c.type, c.status)]}>
                      {c.status}
                    </span>
                  </td>
                  <td className="px-4 py-2 text-sm text-text-secondary">
                    {c.reason || "-"}
                  </td>
                  <td className="px-4 py-2 text-sm text-text-muted break-words">
                    {c.message || "-"}
                  </td>
                  <td className="px-4 py-2 text-sm text-text-muted">
                    {c.lastTransitionTime ? (
                      <Timestamp iso={c.lastTransitionTime} />
                    ) : (
                      "-"
                    )}
                  </td>
                </tr>
              ),
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}
