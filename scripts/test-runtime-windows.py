import datetime as dt
import json
from pathlib import Path
import runpy
import unittest

windows = runpy.run_path(str(Path(__file__).with_name("runtime-windows.py")))["release_windows"]


def replay(change=None):
    start = dt.datetime(2027, 1, 1, tzinfo=dt.timezone.utc)
    for i in range(67):
        stamp = start + dt.timedelta(minutes=i)
        row = dict(msg="runtime sample", time=stamp.isoformat(), phase="http_start" if i == 0 else "sample",
                   revision="abcdef0", gc_total=i, heap_bytes=10000+i, last_live_bytes=i, heap_objects=i)
        if i == 25 and change:
            row.update(change)
        yield json.dumps(row)
        for path in ("resources/private", "private", "ws/private"):
            yield json.dumps(dict(msg="http request", path="/api/v1/" + path, duration=1000,
                                  time=(stamp + dt.timedelta(seconds=5)).isoformat()))


class TestWindows(unittest.TestCase):
    def test_busy(self):
        out = list(windows(replay()))
        self.assertEqual([r["phase"] for r in out], ["http_start"] + ["warmup"]*5 + ["steady"])
        self.assertEqual(out[-1]["live_delta_bytes"], 60)
        self.assertEqual(out[-1]["traffic"]["mix"], {"resources": 60, "other": 60})
        self.assertNotIn("private", json.dumps(out))

    def test_no_inference_across_gaps(self):
        for change in (dict(gc_total=1), dict(revision="abcdef1"), dict(phase="startup"),
                       dict(heap_bytes=True), dict(time="invalid"), dict(revision="private")):
            out = list(windows(replay(change)))
            self.assertFalse(any(r["phase"] == "steady" for r in out))
            self.assertNotIn("private", json.dumps(out))


if __name__ == "__main__":
    unittest.main()
