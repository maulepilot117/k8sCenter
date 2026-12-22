interface SegmentedProps {
  value: string;
  options: string[];
  onChange: (v: string) => void;
}

/** Inline segmented control for 2–3 short choices (e.g. Service type). */
export default function Segmented({
  value,
  options,
  onChange,
}: SegmentedProps) {
  return (
    <div
      style={{
        display: "flex",
        flexWrap: "wrap",
        gap: "4px",
        padding: "4px",
        borderRadius: "8px",
        background: "var(--bg-elevated)",
        border: "1px solid var(--border-subtle)",
      }}
    >
      {options.map((o) => {
        const sel = o === value;
        return (
          <button
            key={o}
            type="button"
            aria-pressed={sel}
            onClick={() => onChange(o)}
            style={{
              flex: 1,
              padding: "8px",
              borderRadius: "4px",
              border: "none",
              cursor: "pointer",
              fontSize: "13px",
              fontWeight: 500,
              fontFamily: "inherit",
              transition: "background 120ms ease, color 120ms ease",
              background: sel ? "var(--bg-hover)" : "transparent",
              boxShadow: sel ? "inset 0 0 0 1px var(--border-primary)" : "none",
              color: sel ? "var(--text-primary)" : "var(--text-secondary)",
            }}
          >
            {o}
          </button>
        );
      })}
    </div>
  );
}
