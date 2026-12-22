/** Shared formatting utilities for display across the UI. */

/** Formats a timestamp as a human-readable relative age string (e.g. "5m", "3d"). */
export function age(timestamp: string): string {
  const diff = Date.now() - new Date(timestamp).getTime();
  const secs = Math.floor(diff / 1000);
  if (secs < 60) return `${secs}s`;
  const mins = Math.floor(secs / 60);
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h`;
  const days = Math.floor(hours / 24);
  return `${days}d`;
}

/** "5m ago" for a past time, "in 5m" for a future one. */
export function relativeTime(timestamp: string): string {
  const ms = Date.parse(timestamp) - Date.now();
  return ms > 0 ? `in ${durationShort(ms)}` : `${age(timestamp)} ago`;
}

/**
 * Formats an already-computed duration in milliseconds the way `age` formats
 * a timestamp.
 *
 * `age` reads the clock itself, which is right for a component rendering a
 * timestamp and wrong for a value whose clock was injected so the arithmetic
 * could be unit-tested (see `classifyPod` in lib/dashboard/pod-health.ts).
 * This is that half.
 *
 * Null and NaN render an em-dash rather than "0s". They mean the source
 * timestamp was missing or unparseable, and "0s" would read as brand new --
 * the opposite claim, on a card whose whole job is to rank by how long
 * something has been stuck. A negative duration is clock skew between the API
 * server and the browser and clamps to zero.
 */
export function durationShort(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return "—";
  const secs = Math.max(0, Math.floor(ms / 1000));
  if (secs < 60) return `${secs}s`;
  const mins = Math.floor(secs / 60);
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h`;
  return `${Math.floor(hours / 24)}d`;
}

/**
 * Linear-interpolated percentile (`p` in 0..100) over a numeric series.
 * Non-finite samples and null gaps are dropped first; returns NaN for an empty
 * or all-non-finite series, and the sole value for a single-element series.
 */
export function percentile(
  series: ReadonlyArray<number | null> | null | undefined,
  p: number,
): number {
  const clean = (series ?? []).filter(isFiniteNumber);
  if (clean.length === 0) return Number.NaN;
  if (clean.length === 1) return clean[0];
  const sorted = [...clean].sort((a, b) => a - b);
  const rank = (p / 100) * (sorted.length - 1);
  const lo = Math.floor(rank);
  const hi = Math.ceil(rank);
  if (lo === hi) return sorted[lo];
  return sorted[lo] + (sorted[hi] - sorted[lo]) * (rank - lo);
}

/**
 * Formats a Mbps throughput value: integers at/above 100 read cleanly without
 * noise decimals; below that, one decimal preserves resolution on quiet
 * clusters. A non-finite or absent value renders as an em-dash, not "NaN".
 */
export function formatMbps(v: number): string {
  if (!Number.isFinite(v)) return "—";
  if (v >= 100) return Math.round(v).toString();
  return (Math.round(v * 10) / 10).toString();
}

/**
 * Percent change between the last two samples of a series, rounded, or null
 * when the series cannot produce one.
 *
 * This is a **percent**, not a difference, because its only consumer is
 * MetricTile's delta prop, which renders the number it is given followed by a
 * literal "%". Returning a raw difference would make a pod count of 10 rising
 * to 13 display as "3%" instead of "30%".
 *
 * A previous sample of 0 yields null rather than Infinity: there is no
 * meaningful percent change from nothing, and the tile renders no delta at all
 * rather than a misleading one.
 */
export function lastDelta(
  series: ReadonlyArray<number | null> | null | undefined,
): number | null {
  if (!series || series.length < 2) return null;
  const last = series[series.length - 1];
  const prev = series[series.length - 2];
  // A gap in either of the last two steps means there is no change to report;
  // reaching back past the gap would compare samples a step further apart than
  // the tile implies.
  if (!isFiniteNumber(last) || !isFiniteNumber(prev) || prev === 0) {
    return null;
  }
  return Math.round(((last - prev) / prev) * 100);
}

/**
 * Milliseconds in a Go duration of the shape the trends endpoint sends
 * ("2m0s", "1h0m0s", "30s"), or null when it is absent, unparseable or zero.
 */
export function parseGoDuration(value: string | undefined): number | null {
  if (!value) return null;
  const match = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?$/.exec(value);
  if (!match || !(match[1] || match[2] || match[3])) return null;
  const ms =
    Number(match[1] ?? 0) * 3_600_000 +
    Number(match[2] ?? 0) * 60_000 +
    Number(match[3] ?? 0) * 1000;
  return ms > 0 ? ms : null;
}

/**
 * What a `lastDelta` compares against, in words: "vs 2m ago" for a 2m step.
 * Null when the step is unknown, so a tile says nothing rather than a guess.
 */
export function deltaBaseline(step: string | undefined): string | null {
  const ms = parseGoDuration(step);
  return ms === null ? null : `vs ${durationShort(ms)} ago`;
}

/** True for a finite number; false for null, undefined, NaN and ±Infinity. */
export function isFiniteNumber(v: number | null | undefined): v is number {
  return typeof v === "number" && Number.isFinite(v);
}
