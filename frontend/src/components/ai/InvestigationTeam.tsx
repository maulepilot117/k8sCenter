import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { Timeline } from "./knowledge.ts";

export const field =
  "mt-1.5 block w-full rounded-lg border border-border-primary bg-elevated px-3 py-2 text-sm text-text-primary placeholder:text-text-muted focus:border-accent focus:outline-none focus:ring-1 focus:ring-accent";
export const caption = "text-xs font-medium text-text-secondary";

export function InvestigationTeam({
  timeline,
  busy,
  comment,
  report,
}: {
  timeline: Timeline;
  busy: boolean;
  comment: (content: string) => void;
  report: (download: boolean) => void;
}) {
  const [draft, setDraft] = useState("");
  const reportHeading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    if (timeline.report) reportHeading.current?.focus();
  }, [timeline.report]);
  const tooLong = new TextEncoder().encode(draft).length > 1024;
  return (
    <>
      <section
        aria-labelledby="ai-evidence"
        className="space-y-3 border-t border-border-subtle pt-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3
            className="m-0 text-base font-semibold text-text-primary"
            id="ai-evidence"
          >
            Evidence timeline
          </h3>
          <Button
            variant="secondary"
            size="sm"
            disabled={busy}
            onClick={() => report(false)}
          >
            Review report
          </Button>
        </div>
        <ol className="ml-1 space-y-4 border-l border-border-primary pl-5 text-sm">
          <li className="relative">
            <span className="absolute -left-[1.55rem] top-1.5 size-2 rounded-full bg-accent" />
            <time className={caption} dateTime={timeline.share.observedAt}>
              {new Date(timeline.share.observedAt).toLocaleString()}
            </time>
            <div className="mb-1 font-medium">
              Reviewed snapshot · {timeline.evidence.length} evidence{" "}
              {timeline.evidence.length === 1 ? "reference" : "references"}
            </div>
            {timeline.evidence.map((e, i) => (
              <div
                // biome-ignore lint/suspicious/noArrayIndexKey: immutable source references can repeat across grants
                key={i}
                className="wrap-anywhere py-0.5 text-xs text-text-secondary"
              >
                <span className="mr-2 text-accent">{e.kind}</span>
                <code>{e.target}</code>
              </div>
            ))}
          </li>
          {timeline.annotations.map((a, i) => (
            <li
              // biome-ignore lint/suspicious/noArrayIndexKey: append-only entries within this share revision
              key={i}
              className="relative"
            >
              <span className="absolute -left-[1.55rem] top-1.5 size-2 rounded-full border border-border-primary bg-elevated" />
              <span className="mr-2 wrap-anywhere font-medium">
                {a.authorId}
              </span>
              <time dateTime={a.createdAt} className={caption}>
                {new Date(a.createdAt).toLocaleString()}
              </time>
              <p className="m-0 mt-1 whitespace-pre-wrap wrap-anywhere">
                {a.content}
              </p>
            </li>
          ))}
        </ol>
        {timeline.annotations.length < 32 ? (
          <form
            onSubmit={(event) => {
              event.preventDefault();
              if (draft.trim() && !tooLong && !busy) comment(draft.trim());
            }}
          >
            <label className={caption}>
              Comment
              <textarea
                rows={2}
                value={draft}
                disabled={busy}
                onChange={(event) => setDraft(event.target.value)}
                className={field}
                placeholder="Add a note for everyone on this investigation"
              />
            </label>
            <div className="mt-2 flex items-center justify-between gap-3">
              <span className="text-xs text-text-muted">
                {tooLong
                  ? "Shorten your comment to 1 KiB."
                  : "Comments stay out of model requests."}
              </span>
              <Button
                type="submit"
                size="sm"
                disabled={busy || tooLong || !draft.trim()}
              >
                Post comment
              </Button>
            </div>
          </form>
        ) : (
          <p className={caption}>
            This investigation has reached its 32-comment limit.
          </p>
        )}
      </section>
      {timeline.report && (
        <section
          aria-labelledby="ai-report"
          className="grid gap-3 rounded-xl border border-border-subtle bg-surface p-4"
        >
          <h3
            ref={reportHeading}
            tabIndex={-1}
            className="m-0 scroll-mt-24 text-base font-semibold text-text-primary"
            id="ai-report"
          >
            Incident report
          </h3>
          <pre className="max-h-72 overflow-auto whitespace-pre-wrap wrap-anywhere text-sm">
            {timeline.report}
          </pre>
          <p className="text-xs text-text-muted">
            Check the report before downloading. Revocation cannot remove
            downloaded files.
          </p>
          <Button size="sm" disabled={busy} onClick={() => report(true)}>
            Export report
          </Button>
        </section>
      )}
    </>
  );
}
