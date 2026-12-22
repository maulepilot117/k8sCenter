import { SectionHeader } from "@/components/ui/Field.tsx";

interface KeyValueTableProps {
  title: string;
  data: Record<string, string>;
}

export function KeyValueTable({ title, data }: KeyValueTableProps) {
  const entries = Object.entries(data).sort(([a], [b]) => a.localeCompare(b));
  if (entries.length === 0) return null;

  return (
    <div>
      <SectionHeader>{title}</SectionHeader>
      <div className="overflow-x-auto rounded-md border border-border-primary">
        <table className="w-full text-sm max-sm:table-fixed">
          <thead>
            <tr className="border-b border-border-primary">
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Key
              </th>
              <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                Value
              </th>
            </tr>
          </thead>
          <tbody className="divide-y divide-border-subtle">
            {entries.map(([key, value]) => (
              <tr key={key}>
                <td className="px-3 py-1.5 font-mono text-xs text-accent max-sm:break-all sm:whitespace-nowrap">
                  {key}
                </td>
                <td className="px-3 py-1.5 text-text-secondary break-all">
                  {value}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}
