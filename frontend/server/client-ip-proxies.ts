import { BlockList, isIPv4 } from "node:net";
import { BACKEND_URL } from "@/lib/constants.ts";

/**
 * The proxies (ingress, load balancer) whose X-Forwarded-For the API and
 * WebSocket proxies believe when they relay the browser's address. An admin
 * lists them under Settings, or server.clientIPProxyCIDRs presets them; the
 * backend serves the list only to this pod (GET /internal/client-ip-proxies).
 *
 * Until a list is known (none saved, or the backend not yet reached), a hop
 * from a private address is trusted, as before the list existed.
 */

let proxies: BlockList | null = null;

/** Replaces the list; an empty one restores the private-hop default. */
export function setClientIpProxies(cidrs: string[]): void {
  if (cidrs.length === 0) {
    proxies = null;
    return;
  }
  const list = new BlockList();
  for (const cidr of cidrs) {
    const [addr, bits] = cidr.split("/");
    // The backend validated each entry; one it sent malformed is skipped.
    if (!addr || !bits) continue;
    try {
      list.addSubnet(addr, Number(bits), isIPv4(addr) ? "ipv4" : "ipv6");
    } catch {}
  }
  proxies = list;
}

/** Whether a socket peer may supply the browser's address. */
export function isTrustedProxy(peer: string): boolean {
  if (proxies === null) return isPrivateAddress(peer);
  return proxies.check(peer, isIPv4(peer) ? "ipv4" : "ipv6");
}

/** Loopback, RFC 1918, CGNAT (100.64/10), link-local and IPv6 ULA. */
export function isPrivateAddress(ip: string): boolean {
  const v4 = ip.toLowerCase().replace(/^::ffff:/, "");
  const m = v4.match(/^(\d+)\.(\d+)\.\d+\.\d+$/);
  if (m) {
    const [a, b] = [Number(m[1]), Number(m[2])];
    return (
      a === 10 ||
      a === 127 ||
      (a === 172 && b >= 16 && b <= 31) ||
      (a === 192 && b === 168) ||
      (a === 100 && b >= 64 && b <= 127) ||
      (a === 169 && b === 254)
    );
  }
  return v4 === "::1" || /^f[cd]/.test(v4) || /^fe[89ab]/.test(v4);
}

let lastFailure: string | null = null;

/** Logs only when the fetch outcome changes, so the refresh loop cannot spam. */
function noteOutcome(failure: string | null): void {
  if (failure === lastFailure) return;
  if (failure) {
    console.warn(
      `client IP proxy list not fetched (${failure}); ${
        proxies === null
          ? "trusting any private hop"
          : "keeping the list in force"
      }`,
    );
  } else {
    console.info("client IP proxy list fetched");
  }
  lastFailure = failure;
}

/**
 * Fetches the list once and says whether it arrived. A failed fetch keeps
 * the list already in force, so a backend restart does not loosen it.
 */
export async function refreshClientIpProxies(
  backendUrl: string = BACKEND_URL,
): Promise<boolean> {
  try {
    const res = await fetch(`${backendUrl}/api/v1/internal/client-ip-proxies`, {
      signal: AbortSignal.timeout(5_000),
    });
    if (!res.ok) {
      noteOutcome(`backend answered ${res.status}`);
      return false;
    }
    const body = (await res.json()) as { data?: { cidrs?: unknown } };
    const cidrs = body.data?.cidrs;
    if (!Array.isArray(cidrs) || !cidrs.every((c) => typeof c === "string")) {
      noteOutcome("malformed response");
      return false;
    }
    setClientIpProxies(cidrs);
    noteOutcome(null);
    return true;
  } catch (err) {
    noteOutcome(err instanceof Error ? err.message : String(err));
    return false;
  }
}

/**
 * Fetches the list now, retries every few seconds until it first arrives
 * (a pod just started may not yet be in the backend's view of the frontend
 * Service, and until then any private hop is trusted), then refreshes every
 * minute. Returns a stop function for tests.
 */
export function startClientIpProxyRefresh({
  backendUrl = BACKEND_URL,
  intervalMs = 60_000,
  firstRetryMs = 2_000,
} = {}): () => void {
  let stopped = false;
  let retry: ReturnType<typeof setTimeout> | undefined;
  const first = async () => {
    if (stopped || (await refreshClientIpProxies(backendUrl))) return;
    if (!stopped) retry = setTimeout(first, firstRetryMs);
    retry?.unref();
  };
  void first();
  const timer = setInterval(
    () => void refreshClientIpProxies(backendUrl),
    intervalMs,
  );
  timer.unref();
  return () => {
    stopped = true;
    clearTimeout(retry);
    clearInterval(timer);
  };
}
