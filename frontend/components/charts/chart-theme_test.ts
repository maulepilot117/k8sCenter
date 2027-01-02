import { describe, expect, test } from "bun:test";
import {
  formatValue,
  maxTickCount,
  timeTickFormatter,
  timeTicks,
  valueDomain,
  valueTickFormatter,
} from "./chart-theme.ts";

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;

describe("valueTickFormatter", () => {
  test("distinguishes low-CPU ticks in millicores without changing tooltips", () => {
    const ticks = [0.008, 0.00825, 0.0085, 0.00875, 0.009];
    const format = valueTickFormatter("cores", ticks);
    expect(ticks.map(format)).toEqual(["8m", "8.25m", "8.5m", "8.75m", "9m"]);
    expect(formatValue(0.008, "cores")).toBe("0.008 cores");
  });
  test("preserves distinct tight ticks and handles constant and missing values", () => {
    for (const ticks of [
      [0.001, 0.0012, 0.0014, 0.0016, 0.0018],
      [1.002, 1.003, 1.004],
      [12.01, 12.02, 12.03],
    ]) {
      for (const unit of ["percent", "cores"] as const) {
        const format = valueTickFormatter(unit, [...ticks, Number.NaN]);
        expect(new Set(ticks.map(format)).size).toBe(ticks.length);
      }
    }
    expect(valueTickFormatter("cores", [0.0001])(0.0001)).toBe("0.1m");
    expect(valueTickFormatter("percent", [])(10)).toBe("10%");
    expect(valueTickFormatter("bytes", [1, 2])(1024)).toBe("1 KiB");
  });
});

describe("maxTickCount", () => {
  test("caps ticks by the width available", () => {
    expect(maxTickCount(375)).toBe(4);
    expect(maxTickCount(800)).toBe(10);
  });

  test("never drops below the two ends of the axis", () => {
    expect(maxTickCount(0)).toBe(2);
    expect(maxTickCount(90)).toBe(2);
  });
});

describe("timeTicks", () => {
  const end = new Date(2026, 10, 10, 14, 37, 12).getTime();

  test("a 1h range ticks on whole minutes inside the range, within the cap", () => {
    const ticks = timeTicks(end - HOUR, end, 4);
    expect(ticks.length).toBeGreaterThanOrEqual(2);
    expect(ticks.length).toBeLessThanOrEqual(4);
    for (const t of ticks) {
      expect(t).toBeGreaterThanOrEqual(end - HOUR);
      expect(t).toBeLessThanOrEqual(end);
      expect(new Date(t).getSeconds()).toBe(0);
      expect(new Date(t).getMinutes() % 5).toBe(0);
    }
  });

  test("a 24h range ticks on whole hours", () => {
    const ticks = timeTicks(end - 24 * HOUR, end, 4);
    expect(ticks.length).toBeLessThanOrEqual(4);
    for (const t of ticks) expect(new Date(t).getMinutes()).toBe(0);
  });

  test("ticks are evenly spaced and ascending", () => {
    const ticks = timeTicks(end - 6 * HOUR, end, 8);
    const gaps = ticks.slice(1).map((t, i) => t - ticks[i]);
    expect(new Set(gaps).size).toBe(1);
    expect(gaps[0]).toBeGreaterThan(0);
  });

  test("day ticks stay on local midnight across a daylight-saving change", () => {
    // bun test runs in UTC, which has no daylight saving; the range spans the
    // US fall-back on 1 Nov 2026.
    const zone = process.env.TZ;
    process.env.TZ = "America/New_York";
    try {
      const ticks = timeTicks(
        new Date(2026, 9, 25, 6).getTime(),
        new Date(2026, 10, 8, 6).getTime(),
        20,
      );
      expect(ticks.length).toBeGreaterThan(10);
      for (const t of ticks) expect(new Date(t).getHours()).toBe(0);
      const days = ticks.map((t) => new Date(t).getDate());
      expect(new Set(days).size).toBe(days.length);
    } finally {
      // Unset means bun test's default zone, UTC.
      process.env.TZ = zone ?? "UTC";
    }
  });

  test("an empty range has no ticks", () => {
    expect(timeTicks(end, end, 4)).toEqual([]);
  });

  // A day chart (the compliance trend) spans local midnights. With room for
  // few labels the only step under the cap could land once or not at all.
  test("a narrow day chart labels its two ends when no step fits twice", () => {
    const start = new Date(2026, 10, 4).getTime();
    const last = new Date(2026, 11, 3).getTime();
    expect(timeTicks(start, last, 2)).toEqual([start, last]);
  });

  test("a day chart of 7, 30 or 90 days always has two labels, within the cap", () => {
    for (const days of [7, 30, 90]) {
      for (let i = 0; i < 366; i++) {
        const last = new Date(2026, 0, 1 + i).getTime();
        const start = new Date(2026, 0, 1 + i - (days - 1)).getTime();
        for (const max of [2, 3, 4, 5, 8, 12]) {
          const ticks = timeTicks(start, last, max);
          const at = `${days} days to ${new Date(last).toDateString()}, ${max} labels`;
          expect(ticks.length, at).toBeGreaterThanOrEqual(2);
          expect(ticks.length, at).toBeLessThanOrEqual(max);
          for (const t of ticks) {
            expect(t, at).toBeGreaterThanOrEqual(start);
            expect(t, at).toBeLessThanOrEqual(last);
            expect(new Date(t).getHours(), at).toBe(0);
          }
        }
      }
    }
  });

  test("end labels of a range off midnight are its first and last midnights", () => {
    // 4 Nov 02:37 to 10 Nov 14:37: only the 7-day step fits two labels, and
    // it lands once.
    expect(timeTicks(end - 6.5 * 24 * HOUR, end, 2)).toEqual([
      new Date(2026, 10, 5).getTime(),
      new Date(2026, 10, 10).getTime(),
    ]);
  });

  test("a range holding one whole hour keeps that one label", () => {
    const start = new Date(2026, 10, 10, 14, 5).getTime();
    expect(timeTicks(start, start + 70 * MINUTE, 2)).toEqual([
      new Date(2026, 10, 10, 15).getTime(),
    ]);
  });
});

describe("timeTickFormatter", () => {
  const at = new Date(2026, 10, 10, 14, 35).getTime();

  test("a 1h range shows hours and minutes", () => {
    expect(timeTickFormatter(HOUR)(at)).toBe("14:35");
  });

  test("a 24h range shows the hour", () => {
    expect(
      timeTickFormatter(24 * HOUR)(new Date(2026, 10, 10, 9).getTime()),
    ).toBe("09:00");
  });

  test("a range longer than a day shows the date", () => {
    expect(timeTickFormatter(7 * 24 * HOUR)(at)).toBe("Nov 10");
  });
});

describe("formatValue", () => {
  test("renders cores, binary bytes and percent", () => {
    expect(formatValue(0.5, "cores")).toBe("0.5 cores");
    expect(formatValue(1.5 * 1024 ** 3, "bytes")).toBe("1.5 GiB");
    expect(formatValue(42, "percent")).toBe("42%");
  });

  test("small byte counts and fractional percents stay readable", () => {
    expect(formatValue(512, "bytes")).toBe("512 B");
    expect(formatValue(2048, "bytes")).toBe("2 KiB");
    expect(formatValue(42.25, "percent")).toBe("42.3%");
    expect(formatValue(1, "cores")).toBe("1 core");
  });
});

describe("valueDomain", () => {
  test("a constant series gets a padded domain instead of a zero-height one", () => {
    const [lo, hi] = valueDomain([5, 5, 5]) as [number, number];
    expect(lo).toBeLessThan(5);
    expect(hi).toBeGreaterThan(5);
  });

  test("a constant zero series stays non-negative", () => {
    expect(valueDomain([0, 0])).toEqual([0, 1]);
  });

  test("a varying series is left to the chart's own scale", () => {
    expect(valueDomain([1, 3, 2])).toEqual(["auto", "auto"]);
  });

  test("non-finite samples are ignored", () => {
    const [lo, hi] = valueDomain([4, Number.NaN, 4]) as [number, number];
    expect(lo).toBeLessThan(4);
    expect(hi).toBeGreaterThan(4);
  });
});
