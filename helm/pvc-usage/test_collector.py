import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from collector import measure


class CollectorTest(unittest.TestCase):
    def test_counts_allocated_blocks_once_and_never_follows_links(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "claim"
            root.mkdir()
            outside = Path(tmp) / "outside"
            outside.mkdir()
            (outside / "other").write_bytes(b"x" * 65536)
            (root / "link").symlink_to(outside, target_is_directory=True)
            (root / "broken").symlink_to("missing")
            (root / "subdir").mkdir()
            sparse = root / "subdir" / "data"
            with sparse.open("wb") as file:
                file.seek(1024 * 1024)
                file.write(b"x")
            os.link(sparse, root / "second-name")
            used, inodes = measure(root)
            self.assertEqual(inodes, 5)
            du = subprocess.check_output(["du", "-sx", "-B1", root])
            self.assertEqual(used, int(du.split()[0]))
            self.assertLess(used, sparse.stat().st_size)

    def test_failed_scan_cannot_report_partial_usage(self):
        with tempfile.TemporaryDirectory() as root:
            with patch("os.scandir", side_effect=PermissionError):
                with self.assertRaises(PermissionError):
                    measure(root)


if __name__ == "__main__":
    unittest.main()
