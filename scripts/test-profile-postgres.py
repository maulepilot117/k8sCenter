import runpy
import unittest
from pathlib import Path

summarize = runpy.run_path(str(Path(__file__).with_name("profile-postgres.py")))["summarize"]


class ProfileTest(unittest.TestCase):
    def test_intervals_and_service(self):
        out = summarize(["0 1 30 0 1 50 20", "1 1 25 1 1 55 15", "2 1 20 1 1 65 0"])
        self.assertEqual(out["peak_waiting"], 2)
        self.assertEqual(out["queue_p95_us"], 20)
        self.assertEqual(out["read_p95_us"], 10)
        self.assertEqual(out["write_p95_us"], 20)
        self.assertEqual(out["scheduled_p95_us"], 30)
        self.assertEqual(out["writes"], 2)

    def test_unexpected_records(self):
        for row in ["0 1 3 1 1 50 4", "0 1 3 3 1 50 0", "0 1 skipped 1 1 50 0"]:
            with self.assertRaises(ValueError):
                summarize([row])


if __name__ == "__main__":
    unittest.main()
