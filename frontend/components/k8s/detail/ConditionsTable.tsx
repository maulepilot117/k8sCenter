import { SectionHeader } from "@/components/ui/Field.tsx";
import { conditionVariant, statusColor } from "@/lib/status-colors.ts";
import { DetailAge } from "./DetailAge.tsx";

interface Condition {
  type: string;
  status: string;
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

interface ConditionsTableProps {
  conditions: Condition[];
}

export function ConditionsTable({ conditions }: ConditionsTableProps) {
  if (!conditions || conditions.length === 0) return null;

  return (
    <div>
      <SectionHeader>Conditions</SectionHeader>
      <div className="overflow-x-auto rounded-md border border-border-primary">
        <table className="w-full text-sm">
          <thead>
            <tr className="border-b border-border-primary">
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Type
              </th>
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Status
              </th>
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Reason
              </th>
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Message
              </th>
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Last transition
              </th>
            </tr>
          </thead>
          <tbody className="divide-y divide-border-subtle">
            {conditions.map((c) => (
              <tr key={c.type}>
                <td className="px-3 py-1.5 font-medium text-text-secondary">
                  {c.type}
                </td>
                <td className="px-3 py-1.5">
                  <span
                    className={`inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset ${statusColor(
                      conditionVariant(c.type, c.status),
                    )}`}
                  >
                    {c.status}
                  </span>
                </td>
                <td className="px-3 py-1.5 text-text-secondary">
                  {c.reason ?? "-"}
                </td>
                <td className="px-3 py-1.5 text-text-secondary max-w-sm truncate">
                  {c.message ?? "-"}
                </td>
                <td className="px-3 py-1.5 text-text-muted">
                  {c.lastTransitionTime ? (
                    <DetailAge iso={c.lastTransitionTime} />
                  ) : (
                    "-"
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}
