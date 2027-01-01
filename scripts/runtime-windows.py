"""Read one backend's ordered JSON log stream on stdin and emit aggregates only.

Use a separate invocation per process. Compare busy, matched request mixes
and similar live object counts. A window is 60 consecutive one-minute
intervals after five warmup minutes. The final partial window is discarded.
Last live bytes describe the last GC, not the current retained size.
"""

import datetime as dt
import json
from pathlib import Path
import re
import runpy
import sys

Traffic = runpy.run_path(str(Path(__file__).with_name("performance-baseline.py")))["Traffic"]
FIELDS = ("heap_bytes", "last_live_bytes", "heap_objects", "gc_total")
PHASES = ("startup", "informer_start", "informer_synced", "http_start", "sample")


def release_windows(lines):
    samples, traffic = [], Traffic()
    previous = revision = None
    request_time = None
    warmup = 5
    for line in lines:
        try:
            row = json.loads(line)
            if row.get("msg") not in ("runtime sample", "http request"):
                continue
            stamp = dt.datetime.fromisoformat(row["time"].replace("Z", "+00:00"))
            if stamp.tzinfo is None:
                raise ValueError
            if row["msg"] == "http request":
                if samples:
                    if stamp < samples[-1][0]:
                        raise ValueError
                    request_time = max(request_time or stamp, stamp)
                    traffic.observe(row)
                continue
            phase, sha = row["phase"], row["revision"]
            counters = {name: row[name] for name in FIELDS}
            if (phase not in PHASES or not isinstance(sha, str) or not re.fullmatch("[0-9a-f]{7,40}", sha)
                    or not all(type(v) is int and 0 <= v < 2**64 for v in counters.values())):
                raise ValueError
        except (ValueError, KeyError, TypeError, AttributeError, OverflowError):
            previous = None
            samples, traffic = [], Traffic()
            warmup = 5
            continue

        if ((request_time is not None and request_time > stamp) or phase != "sample" or sha != revision or previous is None
                or not 55 <= (stamp - previous[0]).total_seconds() <= 65
                or counters["gc_total"] < previous[1]):
            samples, traffic = [], Traffic()
            warmup = 5
        request_time = None
        previous, revision = (stamp, counters["gc_total"]), sha
        if phase != "sample" or warmup:
            if phase == "sample":
                warmup -= 1
            yield {"at": stamp.isoformat(), "phase": phase if phase != "sample" else "warmup",
                   "revision": sha, **counters}
            continue

        samples.append((stamp, counters))
        if len(samples) == 61:
            first, last = samples[0][1], samples[-1][1]
            cycles = last["gc_total"] - first["gc_total"]
            yield {"start": samples[0][0].isoformat(), "end": stamp.isoformat(),
                   "phase": "steady", "revision": sha,
                   "heap_peak_bytes": max(s["heap_bytes"] for _, s in samples),
                   "objects_start": first["heap_objects"], "objects_end": last["heap_objects"],
                   "gc_cycles": cycles,
                   "live_delta_bytes": last["last_live_bytes"] - first["last_live_bytes"]
                   if cycles and first["gc_total"] else None,
                   "traffic": traffic.summary()}
            samples, traffic = samples[-1:], Traffic()


if __name__ == "__main__":
    for window in release_windows(sys.stdin):
        print(json.dumps(window, allow_nan=False))
