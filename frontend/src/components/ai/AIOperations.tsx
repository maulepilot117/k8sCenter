import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { apiGet } from "@/lib/api.ts";
import { currentTarget } from "@/lib/cluster.ts";

interface Snapshot {
  workerEnabled: boolean;
  workerRecent: boolean;
  poolInUse: number;
  poolMax: number;
  retainedBytes: number;
  limitBytes: number;
  queued: number;
  running: number;
  waiting: number;
  providerFailures: number;
  pressure: {
    observedAt?: string;
    stale: boolean;
    unavailable: boolean;
    kubernetesPressure: boolean;
    paused: boolean;
    recovering: boolean;
    cpuBusy: number;
    memoryAvailable: number;
    ioWait: number;
    dbP95Ms: number;
    processCPU: number;
    processRSSBytes: number;
    processReadBytes: number;
    processWriteBytes: number;
  };
}

const mib = (n: number) =>
  (n / 1048576).toLocaleString(undefined, { maximumFractionDigits: 2 }) +
  " MiB";
const percent = (n: number) => `${Math.round(n)}%`;

export function AIOperations() {
  const [version, refresh] = useState(0);
  return (
    <OperationsSnapshot key={version} reload={() => refresh((v) => v + 1)} />
  );
}

function OperationsSnapshot({ reload }: { reload: () => void }) {
  const [data, setData] = useState<Snapshot | null>();
  const [aged, setAged] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    const { clusterId } = currentTarget();
    let timer: ReturnType<typeof setTimeout> | undefined;
    setData(undefined);
    setAged(false);
    apiGet<Snapshot>("/v1/ai/admin/operations", {
      signal: controller.signal,
      clusterId,
    })
      .then(({ data }) => {
        if (controller.signal.aborted) return;
        const stamp = Date.parse(data.pressure.observedAt ?? "");
        const age = Date.now() - stamp;
        if (!Number.isFinite(age) || age < -5000 || age >= 60000) setAged(true);
        else timer = setTimeout(() => setAged(true), 60000 - age);
        setData(data);
      })
      .catch(() => {
        if (!controller.signal.aborted) setData(null);
      });
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, []);
  const p = data?.pressure;
  const stale = aged || p?.stale;
  const blocked =
    stale ||
    p?.unavailable ||
    p?.kubernetesPressure ||
    p?.paused ||
    !data?.workerRecent;
  const reason = !data?.workerEnabled
    ? "Worker disabled"
    : stale
      ? "Pressure data stale"
      : p?.unavailable
        ? "Pressure inputs unavailable"
        : p?.kubernetesPressure
          ? "Kubernetes node under pressure"
          : !data.workerRecent
            ? "No recent worker poll"
            : p?.recovering
              ? "Resuming one job at a time"
              : p?.paused
                ? "Background dispatch paused"
                : "Pressure normal · recent worker poll";
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="m-0 text-base font-semibold">AI Operations</h2>
        <Button
          size="sm"
          variant="secondary"
          disabled={data === undefined}
          onClick={reload}
        >
          Refresh operations
        </Button>
      </div>
      {data === undefined ? (
        <p role="status">Checking installation…</p>
      ) : data === null ? (
        <p role="alert" className="text-warning">
          Operations unavailable. Check database and audit access.
        </p>
      ) : (
        p && (
          <>
            <div role="status" className="space-y-1">
              <strong className={blocked ? "text-warning" : "text-success"}>
                {reason}
              </strong>
              <p className="m-0 text-xs text-text-secondary">
                Installation snapshot ·{" "}
                {p.observedAt
                  ? new Date(p.observedAt).toLocaleString()
                  : "Awaiting first sample"}
              </p>
            </div>
            <dl className="m-0 grid gap-4 sm:grid-cols-2 lg:grid-cols-3 [&_dd]:m-0 [&_dt]:mb-1 [&_dt]:text-xs [&_dt]:text-text-secondary">
              <div>
                <dt>Jobs</dt>
                <dd>
                  {data.running} running · {data.queued} queued · {data.waiting}{" "}
                  waiting
                </dd>
              </div>
              <div>
                <dt>AI database pool</dt>
                <dd>
                  {data.poolInUse} of {data.poolMax} connections in use
                </dd>
              </div>
              <div>
                <dt>Retained content</dt>
                <dd>
                  {mib(data.retainedBytes)}{" "}
                  {data.limitBytes > 0
                    ? `of ${mib(data.limitBytes)}`
                    : "· no quota"}
                </dd>
              </div>
              {!stale && !p.unavailable && (
                <>
                  <div>
                    <dt>Backend node</dt>
                    <dd>
                      {percent(p.cpuBusy)} CPU busy ·{" "}
                      {percent(p.memoryAvailable)} memory available ·{" "}
                      {percent(p.ioWait)} I/O wait
                    </dd>
                  </div>
                  <div>
                    <dt>Database probe p95</dt>
                    <dd>{Math.round(p.dbP95Ms)} ms</dd>
                  </div>
                  <div>
                    <dt>Backend process</dt>
                    <dd>
                      {mib(p.processRSSBytes)} resident ·{" "}
                      {percent(p.processCPU)} of host CPU
                    </dd>
                  </div>
                  <div>
                    <dt>Process I/O since start</dt>
                    <dd>
                      {mib(p.processReadBytes)} read ·{" "}
                      {mib(p.processWriteBytes)} written
                    </dd>
                  </div>
                </>
              )}
            </dl>
            {data.limitBytes > 0 && data.retainedBytes >= data.limitBytes && (
              <p role="alert" className="text-warning">
                Content quota reached. New content is blocked. Audit remains
                active.
              </p>
            )}
            <p
              className={
                data.providerFailures ? "text-warning" : "text-text-secondary"
              }
            >
              {data.providerFailures} recent provider failure
              {data.providerFailures === 1 ? "" : "s"} or uncertain outcomes ·
              last 100 dispatches within 15 minutes
            </p>
          </>
        )
      )}
    </>
  );
}
