import { Field, SectionHeader } from "@/components/ui/Field.tsx";
import type { CronJob, K8sResource } from "@/lib/k8s-types.ts";
import { DetailAge } from "./DetailAge.tsx";

export function CronJobOverview({ resource }: { resource: K8sResource }) {
  const cj = resource as CronJob;
  const spec = cj.spec;
  const status = cj.status;

  const suspended = spec.suspend ?? false;
  const activeJobs = status?.active?.length ?? 0;

  return (
    <div className="space-y-4">
      {/* Configuration */}
      <div>
        <SectionHeader>Configuration</SectionHeader>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <Field label="Schedule" value={spec.schedule} mono />
          <Field label="Suspended" value={suspended ? "Yes" : "No"} />
          <Field
            label="Concurrency policy"
            value={spec.concurrencyPolicy ?? "Allow"}
          />
        </div>
      </div>

      {/* Status */}
      <div>
        <SectionHeader>Status</SectionHeader>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <Field
            label="Last schedule"
            value={
              status?.lastScheduleTime ? (
                <>
                  <DetailAge iso={status.lastScheduleTime} /> ago
                </>
              ) : (
                "-"
              )
            }
          />
          <Field label="Active jobs" value={String(activeJobs)} />
        </div>
      </div>

      {/* Active Job Names */}
      {status?.active && status.active.length > 0 && (
        <div>
          <SectionHeader>Active job references</SectionHeader>
          <div className="flex flex-wrap gap-1.5">
            {status.active.map((ref) => (
              <span
                key={ref.name}
                className="inline-flex items-center rounded-full px-2 py-0.5 text-xs font-mono font-medium ring-1 ring-inset bg-accent-dim text-accent ring-accent"
              >
                {ref.name}
              </span>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}
