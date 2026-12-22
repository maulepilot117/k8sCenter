import { EngineBadge, SeverityBadge } from "@/components/ui/PolicyBadges.tsx";
import type { PolicyTemplateInfo } from "@/lib/policy-templates.ts";
import {
  getTemplatesByCategory,
  POLICY_CATEGORIES,
} from "@/lib/policy-templates.ts";

interface PolicyTemplateStepProps {
  selectedId: string;
  onSelect: (id: string) => void;
}

export function PolicyTemplateStep({
  selectedId,
  onSelect,
}: PolicyTemplateStepProps) {
  const grouped = getTemplatesByCategory();

  return (
    <div className="space-y-4">
      <p className="text-sm text-text-muted">Choose a policy template.</p>

      {POLICY_CATEGORIES.map((cat) => {
        const templates = grouped.get(cat) ?? [];
        if (templates.length === 0) return null;

        return (
          <div key={cat}>
            <h3 className="text-sm font-medium text-text-primary mb-3">
              {cat}
            </h3>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              {templates.map((tmpl: PolicyTemplateInfo) => {
                const isSelected = tmpl.id === selectedId;
                return (
                  <button
                    key={tmpl.id}
                    type="button"
                    aria-pressed={isSelected}
                    className={`cursor-pointer rounded-md border p-3 text-left ${
                      isSelected
                        ? "border-brand bg-accent-dim ring-1 ring-brand"
                        : "border-border-subtle hover:border-border-primary"
                    }`}
                    onClick={() => onSelect(tmpl.id)}
                  >
                    <span className="mb-2 flex items-start justify-between gap-2">
                      <span className="text-sm font-medium text-text-primary">
                        {tmpl.name}
                      </span>
                      <SeverityBadge severity={tmpl.severity} />
                    </span>
                    <span className="mb-3 block text-xs text-text-muted">
                      {tmpl.description}
                    </span>
                    <span className="flex items-center gap-3">
                      {tmpl.engines.map((eng) => (
                        <EngineBadge key={eng} engine={eng} />
                      ))}
                      {isSelected && (
                        <span className="ml-auto text-xs font-medium text-brand">
                          Selected
                        </span>
                      )}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>
        );
      })}
    </div>
  );
}
