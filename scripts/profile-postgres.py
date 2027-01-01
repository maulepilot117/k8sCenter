"""Replay a fixed read/write mix on two disposable, CPU-limited PostgreSQL servers.

Linux, cgroup v2, user systemd and PostgreSQL 18 tools on PATH.
Run as an unprivileged user with python3 scripts/profile-postgres.py.
No cluster connection, credentials, real application data or external DSN.
This models statement cost and client queuing, not production API latency.
"""

import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time


def percentile95(values):
    return sorted(values)[math.ceil(len(values) * 0.95) - 1]


def summarize(rows):
    # pgbench with -R logs latency from scheduled time, including lag.
    # Integrate scheduled-to-dispatched intervals for waiting operations.
    edges = []
    active = peak = 0
    lag, latency_us = [], []
    service = [[], []]
    for line in rows:
        _, _, latency, kind, sec, usec, delay = map(int, line.split())
        if not 0 <= delay <= latency or kind not in (0, 1):
            raise ValueError("unexpected pgbench record")
        service[kind].append(latency - delay)
        latency_us.append(latency)
        lag.append(delay)
        if delay:
            start = sec * 1_000_000 + usec - latency
            edges.extend([(start, 1), (start + delay, -1)])
    for _, delta in sorted(edges):
        active += delta
        peak = max(peak, active)
    return {"scheduled_p95_us": percentile95(latency_us), "peak_waiting": peak, "queue_p95_us": percentile95(lag),
            "read_p95_us": percentile95(service[0]), "write_p95_us": percentile95(service[1]),
            "writes": len(service[1]), "requests": len(lag)}


def postgres_profile(quota, work):
    # Ignore PGHOST, service files, client settings and inherited connection options.
    env = {k: os.environ[k] for k in ("PATH", "HOME", "LD_LIBRARY_PATH") if k in os.environ}
    env.update(PGHOST=str(work), PGDATABASE="postgres", LC_ALL="C")
    def run(*args):
        return subprocess.check_output(args, env=env, cwd=work, text=True, timeout=120).strip()

    def sql(query):
        return run("psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-c", query)

    data = work / "db"
    run("initdb", "-D", data, "--no-locale", "--auth-host=reject", "--auth-local=trust")
    launch = ["systemd-run", "--user", "--quiet", "--collect", "--pipe", "--wait",
              "-p", "RuntimeMaxSec=180", "-p", f"CPUQuota={quota}%", "--working-directory=" + str(work)]
    if "LD_LIBRARY_PATH" in env:
        launch.append("--setenv=LD_LIBRARY_PATH=" + env["LD_LIBRARY_PATH"])
    launch.extend([shutil.which("postgres"), "-D", str(data), "-k", str(work),
                   "-c", "listen_addresses=", "-c", "io_method=sync"])
    with subprocess.Popen(launch, stdout=subprocess.DEVNULL) as server:
        try:
            for _ in range(200):
                if server.poll() is not None:
                    raise RuntimeError("server launch failed")
                if (work / ".s.PGSQL.5432").exists() and "ready" in (data / "postmaster.pid").read_text():
                    break
                time.sleep(.05)
            else:
                raise TimeoutError("no private socket")
            pid = int((data / "postmaster.pid").read_text().splitlines()[0])
            group = Path("/sys/fs/cgroup") / Path(f"/proc/{pid}/cgroup").read_text().strip().split("::")[1].lstrip("/")
            budget, period = (group / "cpu.max").read_text().split()
            if int(budget) * 100 != quota * int(period):
                raise RuntimeError("unexpected CPU limit")

            def throttled():
                return int(dict(line.split() for line in (group / "cpu.stat").read_text().splitlines())["throttled_usec"])

            sql("CREATE TABLE jobs AS SELECT id, id%50 AS pool, 0 AS attempts FROM generate_series(1,10000) id")
            sql("ALTER TABLE jobs ADD PRIMARY KEY(id)")
            sql("CREATE INDEX ON jobs(pool)")
            sql("VACUUM ANALYZE jobs")
            (work / "read.sql").write_text("SELECT sum(attempts) FROM jobs WHERE pool=7;\n")
            (work / "write.sql").write_text("\\set id random(1,10000)\nUPDATE jobs SET attempts=attempts+1 WHERE id=:id;\n")
            wal = sql("SELECT pg_current_wal_insert_lsn()")
            base = throttled()
            start = time.monotonic()
            run("pgbench", "-n", "-c", "4", "-j", "1", "-R", "2000", "-t", "3000", "-l",
                "--random-seed=41", "-f", "read.sql@4", "-f", "write.sql@1")
            elapsed = time.monotonic() - start
            seconds = (throttled() - base) / 1e6
            wal_bytes = int(sql(f"SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),'{wal}')"))
            rows = [line for path in work.glob("pgbench_log.*") for line in path.read_text().splitlines()]
            result = summarize(rows)
            if result["requests"] != 12000 or result["writes"] != int(sql("SELECT sum(attempts) FROM jobs")):
                raise ValueError("incomplete replay")
            return dict(result, cpu_millicores=quota * 10, throttled_seconds=seconds,
                        wal_bytes=wal_bytes, elapsed_s=round(elapsed, 4),
                        writes_per_second=round(result["writes"] / elapsed, 2))
        finally:
            if server.poll() is None and (data / "postmaster.pid").exists():
                run("pg_ctl", "-D", data, "-m", "fast", "-w", "stop")


if __name__ == "__main__":
    for limit in (15, 100):
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp:
            print(json.dumps(postgres_profile(limit, Path(tmp))), flush=True)
