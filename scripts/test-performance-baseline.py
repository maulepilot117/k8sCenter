import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("baseline", Path(__file__).with_name("performance-baseline.py"))
baseline = importlib.util.module_from_spec(spec)
spec.loader.exec_module(baseline)


class TestPerformanceBaseline(unittest.TestCase):
    def test_scoped_and_bounded(self):
        windows = baseline.new_windows()
        rows = [{"time": "2026-12-31T12:00:00Z", "msg": "http request", "path": path,
                 "duration": 1000000, "bytes": 4, "status": 200, "user": "private"}
                for path in ("/healthz", "/api/v1/ws/logs", "/api/v1/internal/peers",
                             "/api/v1/resources/pods/private", "/api/v1/private")]
        rows.append({**rows[-1], "time": "2026-12-28T12:00:00Z", "status": 500})
        end = baseline.dt.datetime.fromisoformat("2026-12-31T12:01:00+00:00").timestamp()
        baseline.aggregate([b"malformed", *map(json.dumps, rows)], end, windows)
        day = windows[24]["traffic"].summary()
        week = windows[168]["traffic"].summary()
        self.assertEqual(day["mix"], {"resources": 1, "other": 1})
        self.assertEqual(day["p95_ms_bucket"], 1)
        self.assertEqual(week["5xx"], 1)
        self.assertNotIn("private", json.dumps(week))

    def test_only_valid_request_hours_count(self):
        windows = baseline.new_windows()
        row = {"time": "2026-12-31T11:00:00Z", "msg": "http request", "path": "/api/v1/ai",
               "duration": 1000000, "bytes": 5, "status": 200}
        rows = [row, {**row, "status": "bad"}, {**row, "bytes": None},
                {**row, "time": "2026-12-30T12:00:00Z"},
                {**row, "time": "2026-12-31T10:00:00Z", "path": "/healthz"},
                {**row, "time": "2026-12-31T09:00:00Z", "msg": "startup"}]
        end = baseline.dt.datetime.fromisoformat("2026-12-31T12:00:00+00:00").timestamp()
        baseline.aggregate(map(json.dumps, rows), end, windows)
        day = windows[24]["traffic"].summary()
        self.assertEqual(day["mix"], {"ai": 1})
        self.assertEqual(day["bytes_per_request"], 5)
        self.assertEqual(windows[24]["hours"], {1})
        self.assertEqual(windows[168]["hours"], {1, 24})

    def test_pool_counter_reset(self):
        windows = baseline.new_windows()
        base = {"msg": "database pool pressure", "waits_total": 0, "wait_seconds_total": 0,
                "canceled_total": 0, "timeouts_total": 0}
        rows = [{**base, "time": f"2026-12-31T12:0{i}:00Z", "acquires_total": n}
                for i, n in enumerate((30, 40, 1, 3))]
        end = baseline.dt.datetime.fromisoformat("2026-12-31T12:04:00+00:00").timestamp()
        baseline.aggregate(map(json.dumps, rows), end, windows)
        self.assertEqual(windows[24]["pool"]["acquires"], 12)

    @patch.object(baseline.subprocess, "check_output")
    def test_series_are_finite_and_allowlisted(self, call):
        call.return_value = json.dumps({"status": "success", "data": {"result": [
            {"metric": {"container": c}, "value": [0, x]}
            for c, x in (("private", "1"), ("backend", "2"), ("frontend", "NaN"))
        ]}})
        self.assertEqual(baseline.metrics([], "proxy", "metric", 0), {"backend": 2})

    @patch.object(baseline, "metrics", return_value={})
    def test_absent_archive(self, _):
        self.assertNotIn("p95_ms", baseline.historical([], "proxy", "ns", 24, 0))


if __name__ == "__main__":
    unittest.main()
