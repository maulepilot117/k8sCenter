import type { ReactNode } from "react";
import { relativeTime } from "@/lib/format.ts";

/** Reusable label/value field pair for detail views. */
export function Field({
  label,
  value,
  mono,
}: {
  label: string;
  value: ReactNode;
  mono?: boolean;
}) {
  return (
    <div>
      <dt className="text-xs font-medium text-text-muted">{label}</dt>
      <dd
        className={`mt-0.5 text-sm text-text-primary break-all ${
          mono ? "font-mono text-xs" : ""
        }`}
      >
        {value}
      </dd>
    </div>
  );
}

/** Local date and time, with the exact value on hover. */
export function Timestamp({ iso }: { iso: string }) {
  return (
    <span title={iso}>
      {new Date(iso).toLocaleString(undefined, {
        dateStyle: "medium",
        timeStyle: "short",
      })}{" "}
      ({relativeTime(iso)})
    </span>
  );
}

/** Section header used across overview components. */
export function SectionHeader({ children }: { children: ReactNode }) {
  return (
    <h4 className="m-0 mb-2 text-[13px] font-medium text-text-primary">
      {children}
    </h4>
  );
}
