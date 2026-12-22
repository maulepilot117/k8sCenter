import type { ReactNode } from "react";

export interface InfoGridItem {
  label: string;
  value: ReactNode;
}

export interface InfoGridProps {
  items: InfoGridItem[];
}

export function InfoGrid({ items }: InfoGridProps) {
  return (
    <div
      style={{
        display: "grid",
        gridTemplateColumns: "repeat(auto-fill, minmax(240px, 1fr))",
        background: "var(--bg-surface)",
        border: "1px solid var(--border-primary)",
        borderRadius: "var(--radius)",
        overflow: "hidden",
        marginBottom: "20px",
      }}
    >
      {items.map((item) => (
        <div
          key={item.label}
          style={{
            boxShadow: "1px 1px 0 var(--border-subtle)",
            padding: "12px 16px",
          }}
        >
          <div
            style={{
              fontSize: "12px",
              color: "var(--text-muted)",
              marginBottom: "4px",
            }}
          >
            {item.label}
          </div>
          <div
            style={{
              fontSize: "13px",
              fontFamily: "var(--font-mono)",
              color: "var(--text-primary)",
              overflowWrap: "anywhere",
            }}
          >
            {item.value}
          </div>
        </div>
      ))}
    </div>
  );
}
