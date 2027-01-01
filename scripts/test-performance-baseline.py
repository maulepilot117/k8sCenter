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

    def test_hourly_pool_has_no_cross_hour_or_cross_pod_delta(self):
        end = baseline.dt.datetime.fromisoformat("2026-12-31T13:00:00+00:00").timestamp()
        pool = {end: baseline.collections.Counter()}
        windows = baseline.new_windows()
        for start in (10, 100):
            rows = [{"msg": "database pool pressure", "time": "2026-12-31T" + time + ":00Z",
                     "acquires_total": count, "waits_total": 0, "wait_seconds_total": 0,
                     "canceled_total": 0, "timeouts_total": 0}
                    for time, count in (("11:59", start), ("12:01", start + 4),
                                        ("12:02", start + 6), ("12:03", 0), ("12:04", 1))]
            baseline.aggregate(map(json.dumps, rows), end, windows, pool)
        self.assertEqual(pool[end]["acquires"], 6)
        self.assertEqual(windows[24]["pool"]["acquires"], 14)

    @patch.object(baseline.subprocess, "check_output")
    def test_range_is_bounded_and_rejects_incomplete_responses(self, call):
        answer = {"status": "success", "data": {"resultType": "matrix", "result": [
            {"metric": {}, "values": [[0, "99"], [3600, "NaN"], [7200, "4"]]}]}}
        def fetch():
            call.return_value = json.dumps(answer)
            return baseline.range_samples([], "proxy/query", "metric", [3600, 7200])
        self.assertEqual(fetch(), {7200: [({}, 4.0)]})
        self.assertIn("query_range?query=metric&start=3600&end=7200&step=3600", call.call_args.args[0][-1])
        answer["warnings"] = ["partial"]
        self.assertEqual(fetch(), {})
        del answer["warnings"]
        answer["data"]["result"].append({"metric": None, "values": []})
        self.assertEqual(fetch(), {})

    @patch.object(baseline, "range_samples")
    def test_hourly_requires_one_recognized_release_and_one_sample(self, sample):
        def values(kube, proxy, query, hours):
            image = ({"image": "private:5000/project:sha-abcdef0"}, 1)
            if "by(image)" in query:
                return {3600: [image], 7200: [image, ({"image": "private:other"}, 1)],
                        10800: [({"image": "private:unknown"}, 1)]}
            if "working_set" in query:
                return {3600: [({"container": "backend", "pod": "private"}, 50)]}
            if "count_over_time" in query:
                return {3600: [({}, 4)], 7200: [({}, 3)]}
            if "quantile" in query:
                return {3600: [({}, 2500000)], 7200: [({}, 1), ({}, 2)]}
            return {}
        sample.side_effect = values
        rows = baseline.hourly_report([], "metrics", "logs", "ns", {h: {} for h in [7200, 10800, 3600]})
        self.assertEqual([row["backend_revision"] for row in rows], ["abcdef0", None, None])
        self.assertEqual([row["backend_images"] for row in rows], [1, 2, 1])
        self.assertEqual(rows[0]["backend_peak_MiB"], 50)
        self.assertEqual(rows[0]["requests"], 4)
        self.assertEqual(rows[0]["p95_ms"], 2.5)
        self.assertIsNone(rows[1]["p95_ms"])
        self.assertIsNone(rows[0]["postgresql_throttled_pct"])
        self.assertNotIn("private", json.dumps(rows))

    @patch.object(baseline.subprocess, "check_output")
    def test_partial_release_matrix_never_becomes_single_image(self, call):
        call.return_value = json.dumps({"status": "success", "data": {"resultType": "matrix", "result": [
            {"metric": {"image": "private:sha-abcdef0"}, "values": [[3600, "1"], [7200, "1"]]},
            {"metric": {"image": "private:sha-abcdef1"}, "values": [[3600, "NaN"]]},
        ]}})
        rows = baseline.hourly_report([], "metrics", None, "ns", {3600: {}, 7200: {}})
        self.assertIsNone(rows[0]["backend_revision"])
        self.assertEqual(rows[1]["backend_revision"], "abcdef0")
        self.assertNotIn("private", json.dumps(rows))

    @patch.object(baseline, "range_samples")
    def test_archive_needs_valid_counts_and_matching_series(self, sample):
        def values(kube, proxy, query, hours):
            if "count_over_time" in query:
                return {3600: [({}, 0)], 7200: [({}, 3)], 10800: [({}, 5)]}
            if "quantile" in query:
                return {ts: [({}, 1000000)] for ts in hours}
            if "by(image)" in query:
                return {7200: [({"image": "repo:sha-abcdef1"}, 0)]}
            return {}
        sample.side_effect = values
        rows = baseline.hourly_report([], "metrics", "archive", "ns", {h: {} for h in range(3600, 14401, 3600)})
        self.assertIsNone(rows[1]["backend_revision"])
        self.assertEqual([row["p99_ms"] for row in rows], [None, 1, 1, None])


if __name__ == "__main__":
    unittest.main()
