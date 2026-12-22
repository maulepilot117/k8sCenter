import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { useFieldControl } from "./Field.tsx";

interface TextFieldProps {
  value: string;
  onInput: (v: string) => void;
  placeholder?: string;
  /** monospace (image refs, ports, CPU/mem) */
  mono?: boolean;
  width?: string;
  /** input type; use "password" for secret fields (tokens, passwords) */
  type?: "text" | "password";
}

export default function TextField({
  value,
  onInput,
  placeholder,
  mono,
  width = "100%",
  type = "text",
}: TextFieldProps) {
  return (
    <input
      {...useFieldControl()}
      type={type}
      value={value}
      placeholder={placeholder}
      onChange={(e) => onInput(e.currentTarget.value)}
      className={`${FORM_CONTROL_CLASS} ${mono ? "font-mono" : ""}`}
      style={{ width }}
    />
  );
}
