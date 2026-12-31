import { type CSSProperties, Fragment, memo, type ReactNode } from "react";
import type { useRowWindow } from "@/lib/hooks/use-row-window.ts";

export interface Column {
  key: string;
  label: string;
  /** CSS track size, e.g. "1.6fr" | "120px". Default is an equal share. */
  width?: string;
  align?: "left" | "right";
  /** when true (and onSort is provided) the header toggles sort on this key */
  sortable?: boolean;
}

export interface Row {
  id: string;
  cells: Record<string, ReactNode>;
  onClick?: () => void;
}

interface ResourceTableProps {
  columns: Column[];
  rows: Row[];
  /** Opt in only if a changed row always gets a new object. */
  immutableRows?: boolean;
  windowing?: ReturnType<typeof useRowWindow>["windowing"];
  /** show the trailing chevron affordance (default true when rows are clickable) */
  chevron?: boolean;
  /** active sort column key (enables header sort affordance with onSort) */
  sortKey?: string;
  sortDir?: "asc" | "desc";
  /** called with a column key when a sortable header is clicked */
  onSort?: (key: string) => void;
  /**
   * The rows are placeholders while a load is in flight. Exposed as
   * aria-busy, so assistive tech (and a test) can tell a loading table from a
   * loaded one with the same row count.
   */
  busy?: boolean;
}

/**
 * Generic resource list table for all 37 resource kinds.
 *
 * Solid surface (var(--bg-surface)) — NOT glass — per the app's rule that
 * data-dense surfaces stay opaque for GPU cost + WCAG contrast. Sticky-ish
 * header row, hover highlight, row → detail navigation.
 *
 * Compose cells with status pills / dots from your existing components.
 */
export default function ResourceTable({
  columns,
  rows,
  immutableRows = false,
  windowing,
  chevron = true,
  sortKey,
  sortDir,
  onSort,
  busy,
}: ResourceTableProps) {
  const BodyRow = immutableRows ? MemoTableRow : TableRow;
  const grid =
    columns.map((c) => c.width ?? "minmax(0, 1fr)").join(" ") +
    (chevron ? " 16px" : "");

  // Fixed columns at their width, flexible ones at one that fits a namespace.
  const minWidth = columns.reduce(
    (sum, c) =>
      sum + (c.width?.endsWith("px") ? Number.parseInt(c.width, 10) : 136),
    // The gaps between columns, the row padding and the chevron.
    columns.length * 20 + 48,
  );

  return (
    <div
      role="table"
      ref={windowing?.table}
      aria-rowcount={windowing ? windowing.total + 1 : undefined}
      style={windowing ? { maxHeight: "70vh", overflowY: "auto" } : undefined}
      aria-busy={busy ? "true" : undefined}
      className="overflow-x-auto overflow-y-hidden rounded-2xl border border-border-primary bg-surface"
    >
      {/* Columns keep a readable width on narrow screens and the table scrolls */}
      <div
        role="presentation"
        className="max-xl:min-w-[var(--table-min)]"
        style={{ "--table-min": `${minWidth}px` } as CSSProperties}
      >
        {/* header */}
        <div
          role="row"
          aria-rowindex={windowing ? 1 : undefined}
          style={{
            display: "grid",
            gridTemplateColumns: grid,
            gap: "20px",
            padding: "12px 16px",
            borderBottom: "1px solid var(--border-subtle)",
            fontSize: "12px",
            fontWeight: 500,
            color: "var(--text-muted)",
          }}
        >
          {columns.map((c) => {
            const canSort = !!onSort && c.sortable;
            const active = canSort && sortKey === c.key;
            return (
              <span
                key={c.key}
                role="columnheader"
                aria-sort={
                  active
                    ? sortDir === "asc"
                      ? "ascending"
                      : "descending"
                    : undefined
                }
                onClick={canSort ? () => onSort(c.key) : undefined}
                style={{
                  textAlign: c.align ?? "left",
                  cursor: canSort ? "pointer" : "default",
                  userSelect: "none",
                  color: active ? "var(--text-secondary)" : undefined,
                  justifyContent:
                    c.align === "right" ? "flex-end" : "flex-start",
                  display: "inline-flex",
                  alignItems: "center",
                  gap: "4px",
                }}
              >
                {c.label}
                {active && (
                  <svg
                    aria-hidden="true"
                    width="12"
                    height="12"
                    viewBox="0 0 20 20"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.8"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                  >
                    <path
                      d={sortDir === "asc" ? "M5 12l5-5 5 5" : "M5 8l5 5 5-5"}
                    />
                  </svg>
                )}
              </span>
            );
          })}
          {chevron && <span role="columnheader" aria-hidden="true" />}
        </div>

        {/* rows */}
        {rows.map((r, i) => {
          const index = windowing?.indices[i];
          const gap =
            windowing && index !== undefined
              ? windowing.offsets[index] -
                windowing.offsets[(windowing.indices[i - 1] ?? -1) + 1]
              : 0;
          return (
            <Fragment key={r.id}>
              {gap > 0 && <div aria-hidden="true" style={{ height: gap }} />}
              <BodyRow
                r={r}
                index={index}
                columns={columns}
                grid={grid}
                chevron={chevron}
              />
            </Fragment>
          );
        })}
        {windowing && (
          <div
            aria-hidden="true"
            style={{
              height:
                windowing.offsets[windowing.total] -
                windowing.offsets[(windowing.indices.at(-1) ?? -1) + 1],
            }}
          />
        )}
      </div>
    </div>
  );
}

function TableRow({
  r,
  index,
  columns,
  grid,
  chevron,
}: {
  r: Row;
  index?: number;
  columns: Column[];
  grid: string;
  chevron: boolean;
}) {
  return (
    <div
      role="row"
      aria-rowindex={index === undefined ? undefined : index + 2}
      data-window-uid={index === undefined ? undefined : r.id}
      onClick={r.onClick}
      onMouseEnter={(e) =>
        ((e.currentTarget as HTMLElement).style.background = "var(--bg-hover)")
      }
      onMouseLeave={(e) =>
        ((e.currentTarget as HTMLElement).style.background = "transparent")
      }
      style={{
        display: "grid",
        gridTemplateColumns: grid,
        gap: "20px",
        padding: "12px 16px",
        fontSize: "13px",
        borderBottom: "1px solid var(--border-subtle)",
        alignItems: "center",
        cursor: r.onClick ? "pointer" : "default",
        transition: "background 120ms ease",
      }}
    >
      {columns.map((c) => (
        <div
          key={c.key}
          role="cell"
          style={{
            textAlign: c.align ?? "left",
            minWidth: 0,
            overflowWrap: "anywhere",
          }}
        >
          {r.cells[c.key]}
        </div>
      ))}
      {chevron && (
        <svg
          role="cell"
          aria-hidden="true"
          width="16"
          height="16"
          viewBox="0 0 20 20"
          fill="none"
          stroke="var(--text-muted)"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          <path d="M7 5l5 5-5 5" />
        </svg>
      )}
    </div>
  );
}

const MemoTableRow = memo(TableRow);
