import type { ReactNode } from "react";

interface PageHeaderProps {
  title: string;
  description?: ReactNode;
  /** Sits beside the title, e.g. a LiveBadge. */
  badge?: ReactNode;
  /** Page actions, right-aligned. */
  children?: ReactNode;
}

/**
 * The one title block for a page. ChromeLayout already pads the page, so a
 * page renders this first and adds no padding of its own.
 */
export default function PageHeader({
  title,
  description,
  badge,
  children,
}: PageHeaderProps) {
  return (
    <div className="mb-6 flex flex-wrap items-start justify-between gap-4">
      <div className="min-w-0 max-w-full">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="m-0 wrap-anywhere text-2xl font-medium tracking-[-0.01em] text-text-primary">
            {title}
          </h1>
          {badge}
        </div>
        {description && (
          <p className="m-0 mt-1 text-[13px] text-text-muted">{description}</p>
        )}
      </div>
      {children && (
        <div className="flex flex-wrap items-center gap-2">{children}</div>
      )}
    </div>
  );
}
