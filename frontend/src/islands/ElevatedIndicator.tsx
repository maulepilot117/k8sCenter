import { useCallback, useEffect, useState } from "react";
import { stepUpApi } from "@/lib/api.ts";
import { stepUpGrants } from "@/lib/step-up.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

/**
 * Shows that the sign-in session holds an open step-up window (passkey plan
 * U5, R28): sensitive actions run without asking until it runs out. Reads
 * GET /auth/stepup on mount and after every confirmation, counts down
 * locally, and offers to end the window early (DELETE /auth/stepup).
 *
 * Rendered inside TopBarV2. It renders nothing until a read says a window is
 * open, so the server and the first client render agree.
 */

/** "9:05" from seconds. */
export function formatRemaining(seconds: number): string {
  const s = Math.max(0, Math.ceil(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

export default function ElevatedIndicator() {
  const grants = useSignalValue(stepUpGrants);
  // When the window closes, by this client's clock: the server's remaining
  // seconds added to the time of the read, so clock skew does not matter.
  const [endsAt, setEndsAt] = useState<number | null>(null);
  const [now, setNow] = useState(0);
  const [ending, setEnding] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await stepUpApi.status();
      const status = res.data;
      if (status?.active && status.remainingSeconds > 0) {
        const at = Date.now();
        setNow(at);
        setEndsAt(at + status.remainingSeconds * 1000);
      } else {
        setEndsAt(null);
      }
    } catch {
      // Not signed in, or the read failed: show nothing.
      setEndsAt(null);
    }
  }, []);

  // Read on mount, and again after each confirmation opens a window.
  useEffect(() => {
    void grants;
    void load();
  }, [grants, load]);

  // Count down while a window is open; read again when it runs out, in case
  // another tab of this session opened a fresh one.
  useEffect(() => {
    if (endsAt === null) return;
    const timer = setInterval(() => {
      const t = Date.now();
      setNow(t);
      if (t >= endsAt) {
        clearInterval(timer);
        void load();
      }
    }, 1000);
    return () => clearInterval(timer);
  }, [endsAt, load]);

  const end = async () => {
    setEnding(true);
    try {
      await stepUpApi.end();
      setEndsAt(null);
    } catch {
      // Leave it showing; the next read corrects it.
    } finally {
      setEnding(false);
    }
  };

  if (endsAt === null || now >= endsAt) return null;
  const remaining = formatRemaining((endsAt - now) / 1000);

  return (
    <div
      role="status"
      aria-label={`Sensitive actions unlocked for ${remaining}`}
      title="You confirmed your identity recently, so sensitive actions run without asking until this runs out."
      style={{
        display: "flex",
        alignItems: "center",
        gap: "6px",
        padding: "2px 4px 2px 10px",
        borderRadius: "999px",
        border: "1px solid var(--warning)",
        background: "var(--warning-dim)",
        color: "var(--warning)",
        fontSize: "12px",
        fontVariantNumeric: "tabular-nums",
        whiteSpace: "nowrap",
      }}
    >
      <svg
        width="12"
        height="12"
        viewBox="0 0 16 16"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.6"
        aria-hidden="true"
      >
        <rect x="3" y="7" width="10" height="7" rx="1.5" />
        <path d="M5.5 7V5a2.5 2.5 0 0 1 4.9-.7" />
      </svg>
      <span>Elevated {remaining}</span>
      <button
        type="button"
        onClick={end}
        disabled={ending}
        aria-label="End elevated access now"
        style={{
          border: "none",
          borderRadius: "999px",
          padding: "1px 8px",
          background: "transparent",
          color: "inherit",
          fontSize: "12px",
          cursor: "pointer",
          textDecoration: "underline",
        }}
      >
        End
      </button>
    </div>
  );
}
