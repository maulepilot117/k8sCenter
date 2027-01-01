#!/usr/bin/env python3
"""Read-only performance baseline. Aggregate locally and never emit raw logs."""

import argparse
import collections
import datetime as dt
import json
import math
import re
import subprocess
import sys
import time
import urllib.parse


CONTAINERS = ("backend", "frontend", "ai-worker", "postgresql")
WINDOWS = (24, 168)
HOUR = 3600
# Fixed bins keep memory independent of both traffic and tenant count.
BUCKETS = tuple(2 ** (i / 4) for i in range(-24, 81))


class Traffic:
    def __init__(self):
        self.bins = collections.Counter()
        self.mix = collections.Counter()
        self.bytes = self.failures = 0

    def observe(self, row):
        path = row.get("path", "")
        duration = row.get("duration")
        size, status = row.get("bytes", 0), row.get("status", 0)
        if (not isinstance(path, str) or not path.startswith("/api/v1/")
                or path.startswith(("/api/v1/ws/", "/api/v1/internal/"))
                or any(type(n) is not int or not 0 <= n < 2**63
                       for n in (duration, size, status))):
            return False
        group = path.split("/", 4)[3]
        if group not in ("audit", "notifications", "resources", "ai", "auth", "dashboard"):
            group = "other"
        self.mix[group] += 1
        self.bytes += size
        self.failures += 500 <= status < 600
        ms = max(duration / 1e6, BUCKETS[0])
        index = min(len(BUCKETS) - 1, math.ceil(math.log2(ms) * 4) + 24)
        self.bins[index] += 1
        return True

    def summary(self):
        count = sum(self.bins.values())
        result = {"requests": count, "mix": self.mix, "5xx": self.failures}
        if not count:
            return result
        result["bytes_per_request"] = round(self.bytes / count, 2)
        for q in (50, 95, 99):
            cumulative = 0
            for index in sorted(self.bins):
                cumulative += self.bins[index]
                if cumulative * 100 >= count * q:
                    result[f"p{q}_ms_bucket"] = round(BUCKETS[index], 4)
                    break
        return result


def aggregate(lines, end, windows, hourly_pool=None):
    # Each stream represents one pod. Do not subtract counters across pods.
    previous = None
    for line in lines:
        try:
            row = json.loads(line)
            stamp = dt.datetime.fromisoformat(row["time"].replace("Z", "+00:00")).timestamp()
            if stamp > end or stamp < end - max(WINDOWS) * HOUR:
                continue
            if row.get("msg") == "database pool pressure":
                current = [row[k] for k in ("acquires_total", "waits_total", "wait_seconds_total",
                                            "canceled_total", "timeouts_total")]
                if not all(type(n) in (float, int) and math.isfinite(n) and n >= 0 for n in current):
                    continue
                if previous and 0 < stamp - previous[0] < 180:
                    delta = [n - old for n, old in zip(current, previous[1])]
                    if min(delta) >= 0:
                        counters = dict(zip(("acquires", "waits", "wait_seconds", "canceled", "timeouts"), delta))
                        for hours, window in windows.items():
                            if previous[0] >= end - hours * HOUR:
                                window["pool"].update(counters)
                        # Never assign a delta spanning an hour boundary to one release.
                        if hourly_pool is not None:
                            bucket = math.ceil(stamp / HOUR) * HOUR
                            if bucket in hourly_pool and previous[0] >= bucket - HOUR:
                                hourly_pool[bucket].update(counters)
                previous = (stamp, current)
            if row.get("msg") != "http request":
                continue
            for hours, window in windows.items():
                if stamp > end - hours * HOUR and window["traffic"].observe(row):
                    window["hours"].add(int((end - stamp) // HOUR))
        except (ValueError, KeyError, TypeError, AttributeError, OverflowError):
            continue


def signals(ns, hours):
    app = 'namespace="' + ns + '",container=~"backend|frontend|ai-worker|postgresql"'
    interval = f"[{hours}h]"
    def series(name):
        return name + "{" + app + "}" + interval

    return {
        "peak_MiB": "max by(container)(max_over_time(" + series("container_memory_working_set_bytes") + "))/1048576",
        "limit_MiB": 'min by(container)(min_over_time(kube_pod_container_resource_limits{' + app +
                     ',resource="memory"}' + interval + '))/1048576',
        "cpu_seconds": "sum by(container)(increase(" + series("container_cpu_usage_seconds_total") + "))",
        "throttled_pct": "100*sum by(container)(increase(" + series("container_cpu_cfs_throttled_periods_total") +
                         "))/sum by(container)(increase(" + series("container_cpu_cfs_periods_total") + "))",
        "restarts": "sum by(container)(increase(" + series("kube_pod_container_status_restarts_total") + "))",
        "oom": "sum by(container)(increase(" + series("container_oom_events_total") + "))",
        "images_seen": "count by(container)(count by(container,image)(max_over_time(" +
                       series("kube_pod_container_info") + ")))",
        "gc_seconds": 'sum by(container)(increase(' + series("go_gc_duration_seconds_sum") + '))',
        "wal_bytes": 'sum by(container)(increase(pg_stat_wal_wal_bytes{namespace="' + ns + '"}' + interval + '))',
        "sum_resource_peaks": 'sum(max by(resource)(max_over_time(apiserver_storage_objects' + interval + ')))',
    }


def metrics(kube, proxy, query, end):
    url = proxy + "?" + urllib.parse.urlencode({"query": query, "time": end})
    raw = subprocess.check_output([*kube, "get", "--raw", url], timeout=25, stderr=subprocess.DEVNULL)
    answer = json.loads(raw)
    if answer.get("status") != "success" or answer.get("warnings"):
        raise ValueError("incomplete query")
    result = {}
    for row in answer["data"]["result"]:
        container = row["metric"].get("container", "cluster")
        value = float(row["value"][1])
        if container in (*CONTAINERS, "cluster") and math.isfinite(value):
            result[container] = round(value, 4)
    return result


def new_windows():
    return {h: dict(traffic=Traffic(), hours=set(), pool=collections.Counter()) for h in WINDOWS}

def api_stream(ns):
    # Query only aggregates. Group away stream labels on the server, and
    # filter parsed fields so unrelated text cannot change route counts.
    # Drop paths before aggregation to keep series cardinality bounded.
    return ('{namespace="' + ns + '",container="backend"} |= "http request" '
              '|= "/api/v1/" | json event="msg", route="path", d="duration" '
              '| event="http request" | route=~"/api/v1/.*" '
              '| route!~"/api/v1/(ws|internal)/.*" | d >= 0 | __error__="" ')


def historical(kube, proxy, ns, hours, end):
    source = api_stream(ns)
    span = f"[{hours}h]"
    def scalar(query):
        try:
            return metrics(kube, proxy, query, end).get("cluster")
        except (subprocess.SubprocessError, ValueError, KeyError):
            return None

    def count(match):
        return scalar(f"sum(count_over_time({source}{match} | keep container {span}))")

    n = count("")
    if not n:
        return {"comparison": "no archived samples or archive unavailable"}
    result = {"requests": n, "requests_per_hour": round(n / hours, 2)}
    for q in (50, 95, 99):
        query = (f"quantile_over_time({q/100}, {source}"
                 '| keep d | unwrap d | __error__="" ' + span + ') by ()')
        ns_value = scalar(query)
        result[f"p{q}_ms"] = None if ns_value is None else round(ns_value / 1e6, 3)
    result["mix"] = {group: count('| route=~"/api/v1/' + group + '(/.*)?"')
                     for group in ("audit", "notifications", "resources", "ai", "auth", "dashboard")}
    result["comparison"] = "includes rollout warmup and all releases in range"
    return result


def range_samples(kube, proxy, query, ends):
    """One bounded request per metric. Fail closed on partial query results."""
    params = {"query": query, "start": min(ends), "end": max(ends), "step": HOUR}
    url = proxy + "_range?" + urllib.parse.urlencode(params)
    out = collections.defaultdict(list)
    incomplete = set()
    try:
        raw = subprocess.check_output([*kube, "get", "--raw", url], timeout=25, stderr=subprocess.DEVNULL)
        answer = json.loads(raw)
        if answer.get("status") != "success" or answer.get("warnings") or answer["data"]["resultType"] != "matrix":
            return {}
        for series in answer["data"]["result"]:
            if not isinstance(series["metric"], dict):
                return {}
            for stamp, value in series["values"]:
                number = float(value)
                if stamp not in ends:
                    continue
                # Dropping one invalid series from an otherwise valid hour
                # could turn a rollout into an apparent single-image sample.
                if not math.isfinite(number) or isinstance(value, bool):
                    incomplete.add(stamp)
                else:
                    out[stamp].append((series["metric"], number))
    except (subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError, OverflowError):
        return {}
    for stamp in incomplete:
        out.pop(stamp, None)
    return out


def hourly_report(kube, proxy, archive, ns, pool):
    """Keep simultaneous observations together. A rollout is never one release."""
    hours = sorted(pool)
    rows = {ts: {"end_utc": dt.datetime.fromtimestamp(ts, dt.timezone.utc).isoformat(),
                 "current_pods_pool_deltas": pool[ts] or None} for ts in hours}
    query = ('count by(image)(max_over_time(kube_pod_container_info{namespace="' + ns +
             '",container="backend"}[1h]))')
    images = range_samples(kube, proxy, query, hours)
    for ts, row in rows.items():
        releases = images.get(ts, [])
        if any(count <= 0 or not float(count).is_integer() for _, count in releases):
            releases = []
        row["backend_images"] = len(releases) or None
        tag = releases[0][0].get("image") if len(releases) == 1 else None
        match = re.search(r":sha-([a-f0-9]{7,40})\Z", tag) if isinstance(tag, str) else None
        # Never export registry names, pod identifiers or arbitrary metric labels.
        row["backend_revision"] = match[1] if match else None

    queries = signals(ns, 1)
    queries["cpu_limit_cores"] = ('min by(container)(min_over_time(kube_pod_container_resource_limits{'
                                  'namespace="' + ns + '",container="postgresql",resource="cpu"}[1h]))')
    # Optional exporters. A missing series or a zero denominator stays unknown.
    queries["heap_peak_MiB"] = ('max by(container)(max_over_time(go_memstats_heap_alloc_bytes{'
                                'namespace="' + ns + '",container="backend"}[1h]))/1048576')
    def statement_total(metric):
        return 'sum(increase(pg_stat_statements_' + metric + '{namespace="' + ns + '"}[1h]))'
    queries["statement_mean_ms"] = ("1000*" + statement_total("seconds_total") + "/" +
                                    statement_total("calls_total"))
    queries["wal_bytes"] = 'sum(increase(pg_stat_wal_wal_bytes{namespace="' + ns + '"}[1h]))'
    fields = {
        "peak_MiB": ("backend", "postgresql"), "limit_MiB": ("backend",),
        "cpu_seconds": ("backend", "postgresql"), "oom": ("backend",),
        "gc_seconds": ("backend",), "heap_peak_MiB": ("backend",),
        "wal_bytes": ("cluster",), "statement_mean_ms": ("cluster",),
        "sum_resource_peaks": ("cluster",), "throttled_pct": ("postgresql",),
        "cpu_limit_cores": ("postgresql",),
    }
    for metric, names in fields.items():
        samples = range_samples(kube, proxy, queries[metric], hours)
        for ts, row in rows.items():
            for name in names:
                values = [v for labels, v in samples.get(ts, [])
                          if labels.get("container", "cluster") == name]
                row[name + "_" + metric] = round(values[0], 5) if len(values) == 1 else None

    if archive:
        stream = api_stream(ns)
        traffic = {"requests": "sum(count_over_time(" + stream + "| keep container [1h]))"}
        for q in (95, 99):
            traffic[f"p{q}_ms"] = (f"quantile_over_time({q/100}, " + stream +
                                    '| keep d | unwrap d | __error__="" [1h]) by ()')
        for key, query in traffic.items():
            samples = range_samples(kube, archive, query, hours)
            for ts, row in rows.items():
                values = samples.get(ts, [])
                value = values[0][1] if len(values) == 1 and not values[0][0] else None
                if key == "requests":
                    row[key] = (int(value) if value is not None and value >= 0
                                and float(value).is_integer() else None)
                else:
                    # Empty or failed count queries cannot substantiate a tail.
                    row[key] = (round(value / 1e6, 4) if row["requests"] and value is not None
                                and value >= 0 else None)
    return list(rows.values())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True)
    parser.add_argument("--namespace", default="k8scenter")
    parser.add_argument("--prometheus-namespace", default="monitoring")
    parser.add_argument("--prometheus-service", default="prometheus-kube-prometheus-prometheus")
    parser.add_argument("--loki-service", help="optional Loki service with an http-metrics port")
    parser.add_argument("--hourly", action="store_true",
                        help="add 24 closed UTC hours of release, memory, database and optional API aggregates")
    args = parser.parse_args()
    for value in (args.namespace, args.prometheus_namespace, args.prometheus_service, args.loki_service or "none"):
        if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,61}[a-z0-9]|[a-z0-9]", value):
            parser.error("expected a Kubernetes DNS label")
    kube = ["kubectl", "--context=" + args.context, "--request-timeout=20s"]
    proxy = (f"/api/v1/namespaces/{args.prometheus_namespace}/services/"
             f"http:{args.prometheus_service}:9090/proxy/api/v1/query")
    end = int(time.time())
    windows = new_windows()
    hourly_pool = {end // HOUR * HOUR - i * HOUR: collections.Counter()
                   for i in range(24)} if args.hourly else None
    # List only names, container names and start time. Discard the first
    # five minutes of each backend's logs to reduce warmup bias.
    template = '{range .items[*]}{.metadata.name}{" "}{.status.startTime}{" "}{.spec.containers[*].name}{"\\n"}{end}'
    raw = subprocess.check_output([*kube, "-n", args.namespace, "get", "pods", "-o", "jsonpath="+template],
                                  timeout=25, text=True)
    pods = 0
    for line in raw.splitlines():
        parts = line.split(" ")
        if len(parts) < 3 or not parts[1] or "backend" not in parts[2:]:
            continue
        start = dt.datetime.fromisoformat(parts[1].replace("Z", "+00:00")).timestamp()
        since = max(start + 300, end - max(WINDOWS) * HOUR)
        if since >= end:
            continue
        since_iso = dt.datetime.fromtimestamp(since, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        with subprocess.Popen([*kube, "-n", args.namespace, "logs", parts[0], "-c", "backend",
                               "--since-time="+since_iso], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
            aggregate(proc.stdout, end, windows, hourly_pool)
            if proc.wait():
                sys.exit("Log query failed. No baseline published.")
        pods += 1
    output = {"end_utc": dt.datetime.fromtimestamp(end, dt.timezone.utc).isoformat(),
              "backend_log_streams": pods, "windows": {}}
    archive = None
    for hours, w in windows.items():
        series = {}
        missing = []
        for name, query in signals(args.namespace, hours).items():
            try:
                values = metrics(kube, proxy, query, end)
            except (subprocess.SubprocessError, ValueError, KeyError):
                values = {}
            if not values:
                missing.append(name)
            series[name] = values
        for name, peak in series["peak_MiB"].items():
            limit = series["limit_MiB"].get(name)
            if limit:
                series.setdefault("headroom_pct", {})[name] = round(100 * (1 - peak / limit), 2)
        traffic = w["traffic"].summary()
        observed = len(w["hours"])
        result = {
            "observed_log_hours": observed, "current_pods_only": True,
            "traffic": traffic, "pool_deltas": w["pool"] or None,
            "signals": series, "missing": missing,
        }
        if observed != hours or series["images_seen"].get("backend") != 1:
            result["comparison"] = "partial coverage or mixed releases"
        else:
            result["comparison"] = "verify rates, mix, replicas and object counts before comparing"
            if traffic["requests"]:
                traffic["requests_per_hour"] = round(traffic["requests"] / hours, 2)
        if args.loki_service:
            archive = (f"/api/v1/namespaces/{args.prometheus_namespace}/services/"
                       f"http:{args.loki_service}:http-metrics/proxy/loki/api/v1/query")
            result["archive"] = historical(kube, archive, args.namespace, hours, end)
        output["windows"][str(hours)+"h"] = result
    if hourly_pool is not None:
        output["hourly"] = hourly_report(kube, proxy, archive, args.namespace, hourly_pool)
    print(json.dumps(output, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()
