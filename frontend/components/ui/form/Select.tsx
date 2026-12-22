import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { useFieldControl } from "./Field.tsx";

type SelectOption = string | { value: string; label: string };

export default function Select({
  value,
  options,
  onChange,
}: {
  value: string;
  options: SelectOption[];
  onChange: (v: string) => void;
}) {
  return (
    <select
      {...useFieldControl()}
      value={value}
      onChange={(e) => onChange(e.currentTarget.value)}
      className={FORM_CONTROL_CLASS}
    >
      {options.map((o) =>
        typeof o === "string" ? (
          <option key={o} value={o}>
            {o}
          </option>
        ) : (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ),
      )}
    </select>
  );
}
