"""Publish a bounded-age snapshot of one read-only mount. Never read file data."""
import os
import stat
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer


def measure(path):
    blocks = inodes = 0
    links = set()

    def fail(error):
        raise error

    # Walk relative to open directory descriptors. Never follow a symlink,
    # even if a workload replaces a directory while the scan is running.
    for _, dirs, files, fd in os.fwalk(path, onerror=fail, follow_symlinks=False):
        root = os.fstat(fd)
        blocks += root.st_blocks
        inodes += 1
        for name in dirs + files:
            try:
                entry = os.stat(name, dir_fd=fd, follow_symlinks=False)
            except FileNotFoundError:
                continue  # A running workload may rotate or delete files.
            if stat.S_ISDIR(entry.st_mode):
                continue  # Count directories on entry, including the root.
            if entry.st_nlink > 1:
                key = (entry.st_dev, entry.st_ino)
                if key in links:
                    continue
                links.add(key)
            blocks += entry.st_blocks
            inodes += 1
    if not inodes:
        raise OSError("missing mount")
    return blocks * 512, inodes


class Metrics(BaseHTTPRequestHandler):
    snapshot = None

    def log_message(self, *_):
        pass

    def do_GET(self):
        if self.path != "/metrics":
            self.send_error(404)
            return
        sample = self.snapshot
        if sample is None or time.monotonic() - sample[0] > 600:
            body = b"kubecenter_pvc_scan_success 0\n"
        else:
            _, used, inodes = sample
            body = (f"kubecenter_pvc_scan_success 1\n"
                    f"kubecenter_pvc_used_bytes {used}\n"
                    f"kubecenter_pvc_inodes_used {inodes}\n").encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    server = HTTPServer(("", 9808), Metrics)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    while True:
        try:
            used, inodes = measure("/claim")
            Metrics.snapshot = (time.monotonic(), used, inodes)
        except OSError as error:
            Metrics.snapshot = None
            print(f"Scan failed (errno {error.errno})", flush=True)
        time.sleep(300)
