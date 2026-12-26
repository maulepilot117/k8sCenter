import { useEffect, useState } from "react";

export function timeLeft(deadline: number, now: number) {
  const total = Math.max(0, Math.ceil((deadline - now) / 1000));
  return `${Math.floor(total / 60)}:${String(total % 60).padStart(2, "0")}`;
}

// An expired scope doesn't prove why an older delivery was uncertain.
export function deadlineNotice(state: string, elapsed: boolean) {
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
}: {
  deadline: number;
  approval: boolean;
  followUp: boolean;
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
  if (now >= deadline) return null;
  const low = deadline - now <= 30000;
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
        {followUp ? "Follow-up window" : "Investigation"}
        <span
          role="timer"
          aria-label="Investigation time remaining"
          className="font-semibold tabular-nums"
        >
          {timeLeft(deadline, now)} left
        </span>
      </span>
      {low ? (
        <span role="status">The model may not have time to finish.</span>
      ) : approval ? (
        <span>Time keeps running during approval and model calls.</span>
      ) : null}
    </div>
  );
}
