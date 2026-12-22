export type StatusValue = "success" | "warning" | "error" | "info" | "neutral";

export interface StatusDotProps {
  status: StatusValue;
  size?: number;
}

const STATUS_COLORS: Record<StatusDotProps["status"], string> = {
  success: "var(--success)",
  warning: "var(--warning)",
  error: "var(--error)",
  info: "var(--accent)",
  neutral: "var(--text-muted)",
};

export function StatusDot({ status, size = 8 }: StatusDotProps) {
  return (
    <span
      className="inline-block shrink-0 rounded-full"
      style={{
        width: `${size}px`,
        height: `${size}px`,
        background: STATUS_COLORS[status],
      }}
    />
  );
}
