import { type ReactNode, useEffect, useRef } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { LiveBadge } from "@/components/ui/LiveBadge.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import type { EventSourceRef } from "@/lib/notification-types.ts";
import { PAGE_SIZE } from "@/lib/notification-types.ts";
import { useLatest } from "@/src/lib/use-latest.ts";

// ---------------------------------------------------------------------------
// NotificationToolbar
// ---------------------------------------------------------------------------

interface ToolbarProps {
  kind: string;
  description: string;
  loading: boolean;
  notAvailable: boolean;
  refreshing: boolean;
  onRefresh: () => void;
  onCreate: () => void;
}

/** A tab's description and actions; the page title sits above the tabs. */
export function NotificationToolbar({
  kind,
  description,
  loading,
  notAvailable,
  refreshing,
  onRefresh,
  onCreate,
}: ToolbarProps) {
  return (
    <div className="mb-4 flex flex-wrap items-center justify-between gap-4">
      <div className="flex flex-wrap items-center gap-3">
        <p className="m-0 text-[13px] text-text-muted">{description}</p>
        <LiveBadge />
      </div>
      {!loading && (
        <div className="flex items-center gap-2">
          <Button variant="ghost" onClick={onRefresh} disabled={refreshing}>
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
          <Button
            variant={notAvailable ? "secondary" : "primary"}
            onClick={onCreate}
            disabled={notAvailable}
          >
            Create {kind.toLowerCase()}
          </Button>
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationUnavailableBanner
// ---------------------------------------------------------------------------

interface UnavailableBannerProps {
  visible: boolean;
  resourceLabel: string;
}

export function NotificationUnavailableBanner({
  visible,
  resourceLabel,
}: UnavailableBannerProps) {
  if (!visible) return null;
  return (
    <div className="mb-6 rounded-lg border border-border-primary bg-elevated px-4 py-3">
      <p className="text-sm text-text-secondary">
        Flux notification-controller not detected
      </p>
      <p className="mt-1 text-xs text-text-muted">
        Install the Flux notification-controller to manage notification{" "}
        {resourceLabel}.{" "}
        <a
          href="https://fluxcd.io/docs/components/notification/"
          target="_blank"
          rel="noopener noreferrer"
          className="text-brand hover:underline"
        >
          Read the Flux documentation
        </a>
      </p>
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationSearchBar
// ---------------------------------------------------------------------------

interface SearchBarProps {
  search: string;
  onSearchChange: (value: string) => void;
  onPageChange: (page: number) => void;
  filteredCount: number;
  totalCount: number;
  resourceLabel: string;
  placeholder: string;
}

export function NotificationSearchBar({
  search,
  onSearchChange,
  onPageChange,
  filteredCount,
  totalCount,
  resourceLabel,
  placeholder,
}: SearchBarProps) {
  return (
    <div className="mb-4 flex flex-wrap items-center gap-4">
      <div className="flex-1 max-w-xs">
        <SearchBar
          value={search}
          onInput={(v) => {
            onSearchChange(v);
            onPageChange(1);
          }}
          placeholder={placeholder}
        />
      </div>
      <span className="text-xs text-text-muted">
        {filteredCount} of {totalCount} {resourceLabel}
      </span>
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationLoadingSpinner
// ---------------------------------------------------------------------------

export function NotificationLoadingSpinner({ loading }: { loading: boolean }) {
  if (!loading) return null;
  return (
    <div className="flex justify-center py-12">
      <Spinner className="text-brand" />
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationPagination
// ---------------------------------------------------------------------------

interface PaginationProps {
  loading: boolean;
  error: string | null;
  filteredCount: number;
  page: number;
  onPageChange: (page: number) => void;
  totalPages: number;
  resourceLabel: string;
}

export function NotificationPagination({
  loading,
  error,
  filteredCount,
  page,
  onPageChange,
  totalPages,
  resourceLabel,
}: PaginationProps) {
  if (loading || error || filteredCount <= PAGE_SIZE) return null;
  return (
    <div className="mt-4 flex items-center justify-between">
      <p className="text-sm text-text-muted">
        {filteredCount} {resourceLabel} &middot; Page {page} of {totalPages}
      </p>
      <div className="flex gap-2">
        <Button
          variant="ghost"
          onClick={() => {
            onPageChange(page - 1);
          }}
          disabled={page <= 1}
        >
          Previous
        </Button>
        <Button
          variant="ghost"
          onClick={() => {
            onPageChange(page + 1);
          }}
          disabled={page >= totalPages}
        >
          Next
        </Button>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationEmptyState
// ---------------------------------------------------------------------------

interface EmptyStateProps {
  loading: boolean;
  error: string | null;
  filteredCount: number;
  totalCount: number;
  notAvailable: boolean;
  kind: string;
  onCreate: () => void;
}

export function NotificationEmptyState({
  loading,
  error,
  filteredCount,
  totalCount,
  notAvailable,
  kind,
  onCreate,
}: EmptyStateProps) {
  if (loading || error || filteredCount > 0 || notAvailable) return null;
  return (
    <div className="text-center py-12 rounded-lg border border-border-primary bg-elevated">
      <p className="text-text-muted">
        {totalCount === 0
          ? `No notification ${kind.toLowerCase()}s configured.`
          : `No ${kind.toLowerCase()}s match your filters.`}
      </p>
      {totalCount === 0 && (
        <>
          {/* The list is RBAC-filtered, so empty can also mean no access. */}
          <p className="mt-1 mb-4 text-xs text-text-muted">
            Only namespaces you have permission to list are included.
          </p>
          <Button variant="secondary" onClick={onCreate}>
            Create {kind.toLowerCase()}
          </Button>
        </>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// NotificationDeleteDialog
// ---------------------------------------------------------------------------

interface DeleteDialogProps {
  target: { name: string; namespace: string } | null;
  loading: boolean;
  kind: string;
  onConfirm: () => void;
  onCancel: () => void;
}

export function NotificationDeleteDialog({
  target,
  loading,
  kind,
  onConfirm,
  onCancel,
}: DeleteDialogProps) {
  if (!target) return null;
  return (
    <ConfirmDialog
      title={`Delete ${target.name}`}
      message={`This will permanently delete the notification ${kind.toLowerCase()} "${target.name}" in namespace "${target.namespace}".`}
      confirmLabel="Delete"
      danger
      loading={loading}
      onConfirm={onConfirm}
      onCancel={onCancel}
    />
  );
}

// ---------------------------------------------------------------------------
// NotificationFormShell
// ---------------------------------------------------------------------------

interface FormShellProps {
  id: string;
  title: string;
  submitting: boolean;
  error: string | null;
  onSubmit: () => void;
  onCancel: () => void;
  wide?: boolean;
  children: ReactNode;
}

export function NotificationFormShell({
  id,
  title,
  submitting,
  error,
  onSubmit,
  onCancel,
  wide,
  children,
}: FormShellProps) {
  const firstInputRef = useRef<HTMLDivElement>(null);
  // Callers pass a new onCancel on every render, so the listener reads it
  // through a ref and the focus runs once, when the shell opens.
  const onCancelRef = useLatest(onCancel);

  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCancelRef.current();
    };
    globalThis.addEventListener("keydown", handler);

    const input = firstInputRef.current?.querySelector<HTMLElement>(
      "input:not([disabled]), select:not([disabled])",
    );
    input?.focus();

    return () => globalThis.removeEventListener("keydown", handler);
  }, []);

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center glass-scrim"
      onClick={onCancel}
    >
      <div
        ref={firstInputRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={`${id}-title`}
        className={`w-full glass-elevated rounded-2xl p-6 ${
          wide ? "max-w-lg max-h-[90vh] overflow-y-auto" : "max-w-md"
        }`}
        onClick={(e) => e.stopPropagation()}
      >
        <h3
          id={`${id}-title`}
          className="text-lg font-medium text-text-primary mb-4"
        >
          {title}
        </h3>

        {error && <p className="text-sm text-danger mb-3">{error}</p>}

        <div className="space-y-3">{children}</div>

        <div className="mt-6 flex justify-end gap-3">
          <Button variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
          <Button disabled={submitting} onClick={onSubmit}>
            {submitting
              ? "Saving…"
              : title.startsWith("Edit")
                ? "Update"
                : "Create"}
          </Button>
        </div>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// ActionsDropdown
// ---------------------------------------------------------------------------

interface ActionsDropdownProps {
  itemKey: string;
  suspended: boolean;
  openDropdown: string | null;
  onOpenDropdownChange: (key: string | null) => void;
  onEdit: () => void;
  onSuspendToggle: () => void;
  onDelete: () => void;
}

export function ActionsDropdown({
  itemKey,
  suspended,
  openDropdown,
  onOpenDropdownChange,
  onEdit,
  onSuspendToggle,
  onDelete,
}: ActionsDropdownProps) {
  return (
    <div className="relative">
      <button
        type="button"
        className="rounded px-2 py-1 text-xs font-medium text-text-secondary hover:bg-hover"
        onClick={(e) => {
          e.stopPropagation();
          onOpenDropdownChange(openDropdown === itemKey ? null : itemKey);
        }}
      >
        &hellip;
      </button>
      {openDropdown === itemKey && (
        <div
          className="absolute right-0 z-40 mt-1 w-40 glass-elevated rounded-2xl"
          onClick={(e) => e.stopPropagation()}
        >
          <button
            type="button"
            className="w-full text-left px-3 py-2 text-sm text-text-primary hover:bg-hover"
            onClick={() => {
              onOpenDropdownChange(null);
              onEdit();
            }}
          >
            Edit
          </button>
          <button
            type="button"
            className="w-full text-left px-3 py-2 text-sm text-text-primary hover:bg-hover"
            onClick={() => {
              onOpenDropdownChange(null);
              onSuspendToggle();
            }}
          >
            {suspended ? "Resume" : "Suspend"}
          </button>
          <button
            type="button"
            className="w-full text-left px-3 py-2 text-sm hover:bg-hover"
            style={{ color: "var(--error)" }}
            onClick={() => {
              onOpenDropdownChange(null);
              onDelete();
            }}
          >
            Delete
          </button>
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// CountBadge (merged SourceCountBadge + ResourceCountBadge)
// ---------------------------------------------------------------------------

interface CountBadgeProps {
  items: EventSourceRef[];
  label: string;
}

export function CountBadge({ items, label }: CountBadgeProps) {
  const count = items.length;
  if (count === 0) return <span className="text-xs text-text-muted">—</span>;

  const tooltip = items.map((i) => `${i.kind}/${i.name}`).join("\n");

  return (
    <span
      className="cursor-default text-xs tabular-nums text-text-secondary"
      title={tooltip}
    >
      {count} {count === 1 ? label : `${label}s`}
    </span>
  );
}
