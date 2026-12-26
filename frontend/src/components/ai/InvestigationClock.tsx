import { useEffect, useState } from "react";
import type { Investigation } from "@/lib/ai-api.ts";

export function timeLeft(deadline: number, now: number) {
  const total = Math.max(0, Math.ceil((deadline - now) / 1000));
  return `${Math.floor(total / 60)}:${String(total % 60).padStart(2, "0")}`;
}

// An expired scope doesn't prove why an older delivery was uncertain.
export function deadlineNotice(
  state: string,
  elapsed: boolean,
  timingV2 = false,
  reason?: Investigation["reason"],
) {
  if (reason === "active_timeout") {
    if (state === "uncertain")
      return "Active time limit reached. Delivery is uncertain. Check usage before sending another request.";
    if (state === "expired")
      return "Active time limit reached. Try a narrower question or choose an agent with a longer time limit.";
  }
  if (timingV2 && elapsed) {
    if (state === "expired" || state === "paused")
      return "Investigation authorization expired. Start a new thread to continue.";
    if (state === "uncertain")
      return "Investigation authorization expired. Delivery is uncertain. Check usage before sending another request.";
  }
  if (!elapsed)
    return state === "expired"
      ? "This investigation expired. Start a new thread to continue."
      : undefined;
  switch (state) {
    case "awaiting_consent":
      return "This approval window has ended. Check the latest thread and usage before sending again.";
    case "uncertain":
      return "Investigation time limit reached. Delivery is uncertain. Check usage before sending another request.";
    case "expired":
    case "paused":
      return "Investigation time limit reached. Try a narrower question or choose an agent with a longer time limit.";
    default:
      return undefined;
  }
}

// Keep ticking isolated from the transcript and its scroll/focus effects.
// Recompute from the server deadline after a suspended or background tab.
export function InvestigationClock({
  deadline,
  approval,
  followUp,
  timing,
  idleExpiry,
  resumedAt,
}: {
  deadline: number;
  approval: boolean;
  followUp: boolean;
  timing: Pick<Investigation, "timingV2" | "pausedSeconds" | "activeDeadline">;
  idleExpiry?: string;
  resumedAt?: number;
}) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const tick = () => setNow(Date.now());
    tick();
    const interval = setInterval(tick, 1000);
    document.addEventListener("visibilitychange", tick);
    return () => {
      clearInterval(interval);
      document.removeEventListener("visibilitychange", tick);
    };
  }, []);
  const idle = Date.parse(idleExpiry ?? "");
  const idleFirst = idle < deadline;
  const windowEnd = idleFirst ? idle : deadline;
  if (now >= windowEnd) return null;
  const { timingV2, pausedSeconds, activeDeadline } = timing;
  const estimated = resumedAt !== undefined && pausedSeconds !== undefined;
  const active = estimated
    ? resumedAt + pausedSeconds * 1000
    : Date.parse(activeDeadline ?? "");
  const running =
    timingV2 &&
    !approval &&
    !followUp &&
    !idleExpiry &&
    Number.isFinite(active);
  const remaining = running ? Math.min(active, windowEnd) : windowEnd;
  if (remaining <= now)
    return (
      <span role="status" className="text-xs text-warning">
        {estimated
          ? "Estimated active time elapsed."
          : "Active time limit reached."}{" "}
        Waiting for the final status.
      </span>
    );
  const low = remaining - now <= 30000;
  let label = followUp ? "Follow-up window" : "Investigation";
  let detail: string | undefined;
  if (timingV2) {
    label = approval ? "Approval window" : "Authorization";
    if (idleFirst) label = "15-minute idle window";
    if (running && active < deadline) {
      label = estimated ? "Estimated active time" : "Active time";
    } else if (pausedSeconds !== undefined && !estimated) {
      detail = `Active time paused · ${timeLeft(pausedSeconds * 1000, 0)} left`;
    } else if (!running && !activeDeadline) {
      detail = "No active time limit";
    }
  }
  return (
    <div
      className={`flex flex-wrap items-center gap-x-2 gap-y-1 text-xs ${low ? "text-warning" : "text-text-secondary"}`}
    >
      <span className="inline-flex items-center gap-1.5 font-medium">
        <svg
          aria-hidden="true"
          width="14"
          height="14"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
        >
          <circle cx="12" cy="12" r="9" />
          <path d="M12 7v5l3 2" />
        </svg>
        {label}
        <span
          role="timer"
          aria-label={
            timingV2 ? `${label} remaining` : "Investigation time remaining"
          }
          className="font-semibold tabular-nums"
        >
          {timeLeft(remaining, now)} left
        </span>
      </span>
      {detail && <span>{detail}</span>}
      {low && !(timingV2 && (approval || followUp || idleExpiry)) ? (
        <span role="status">The model may not have time to finish.</span>
      ) : approval && !timingV2 ? (
        <span>Time keeps running during approval and model calls.</span>
      ) : null}
    </div>
  );
}
