import type { IncomingMessage, ServerResponse } from "node:http";
import type { Socket } from "node:net";
import { type WebSocket as ServerClientSocket, WebSocketServer } from "ws";
import { clientIp } from "./api-proxy.ts";
import { rawHeaderLines } from "./headers.ts";
import { checkWsPath, remapCloseCode } from "./ws-allowlist.ts";

/**
 * The native WebSocket bridge to the Go backend (KD5, KTD2). Ported from
 * frontend/routes/ws/[...path].ts's allowlist + relay + close-code
 * remapping (behaviour port, not a redesign — R6), with one addition U1
 * found necessary rather than assumed: a bounded queue, handshake timeout,
 * and idle timeout. The original queues client messages (including the auth
 * first-message) until the backend socket opens, with no limit — a slow or
 * dead backend lets a client hold an allowlisted socket open and push
 * messages until memory runs out.
 *
 * Every route, exec included, authenticates in-band with its first message,
 * so the bridge forwards no credential. The one header it does carry to the
 * backend leg is the browser's `Origin`: outside dev mode the backend refuses
 * a WebSocket with no Origin, and checks the one it gets against
 * `cors.allowedOrigins` (its cross-site WebSocket defence). Bun's WebSocket
 * client sends no Origin of its own, so without this every bridged socket was
 * refused with 403 on a non-dev install.
 */

export const MAX_QUEUE_MESSAGES = 32;
export const MAX_QUEUE_BYTES = 256 * 1024;
export const HANDSHAKE_TIMEOUT_MS = 10_000;
export const IDLE_TIMEOUT_MS = 60_000;
/**
 * Largest single message a browser may send. `ws` buffers a frame whole, before
 * any auth, and its default is 100 MiB, so a few frames could OOM the pod.
 * Browsers only send subscribe frames and terminal keystrokes.
 */
export const MAX_PAYLOAD_BYTES = 1024 * 1024;
/**
 * Backend data queued for a browser that does not read it (a busy log tail
 * to a stalled tab). Past this the bridge closes instead of growing memory.
 */
export const MAX_CLIENT_BUFFERED_BYTES = 8 * 1024 * 1024;
/**
 * How often the bridge pings the browser to prove the connection is alive.
 *
 * Comfortably under IDLE_TIMEOUT_MS so a healthy peer always answers before
 * the idle bound expires, and not so frequent that it is noise.
 */
export const KEEPALIVE_PING_MS = 20_000;

const OPEN = 1;
const CONNECTING = 0;

/**
 * Bun's WebSocket client accepts `{ headers }` as its second argument, which
 * is how the bridge sets Origin on the backend leg. The DOM lib type the
 * frontend compiles against only knows `protocols` there, so this names the
 * constructor Bun actually provides.
 */
const BunWebSocket = WebSocket as unknown as new (
  url: string,
  init: { headers: Record<string, string> },
) => WebSocket;

export function getBackendUrl(): string {
  return process.env.BACKEND_URL ?? "http://localhost:8080";
}

function writeRawRejection(
  socket: Socket,
  status: 400 | 404 | 426,
  message: string,
): void {
  const statusText =
    status === 400
      ? "Bad Request"
      : status === 404
        ? "Not Found"
        : "Upgrade Required";
  const head = [
    `HTTP/1.1 ${status} ${statusText}`,
    ...rawHeaderLines(),
    "Content-Type: text/plain; charset=utf-8",
    `Content-Length: ${Buffer.byteLength(message)}`,
    "Connection: close",
    "",
    "",
  ].join("\r\n");
  try {
    socket.write(head + message);
  } catch {
    /* the socket may already be gone */
  } finally {
    socket.destroy();
  }
}

/**
 * Handles a plain (non-upgrade) HTTP request under /ws/*. Node's http
 * server only fires the 'upgrade' event when the client actually sent
 * Connection/Upgrade handshake headers, so any /ws/* request that reaches
 * the ordinary request path did NOT ask to upgrade — which is exactly the
 * 426 case, once the path itself clears the allowlist. Returns true if it
 * handled the request (caller should stop), false if the path isn't under
 * /ws/ at all.
 */
export function handleWsHttpRequest(
  req: IncomingMessage,
  res: ServerResponse,
): boolean {
  const url = req.url ?? "/";
  if (url !== "/ws" && !url.startsWith("/ws/")) {
    return false;
  }

  const check = checkWsPath(url);
  if (!check.ok) {
    res.statusCode = check.status;
    res.end(check.status === 400 ? "Invalid WS path" : "Unknown WS endpoint");
    return true;
  }

  res.statusCode = 426;
  res.end("Expected WebSocket upgrade");
  return true;
}

/**
 * The only thing attachWsProxy needs from "the server". Deliberately
 * structural (not node:http's concrete Server type) so it also accepts
 * Vite's ViteDevServer#httpServer, whose type is a union including
 * Http2SecureServer — dev-plugin.ts passes that union through as-is rather
 * than narrowing it, and this is the real, minimal contract either side
 * satisfies.
 */
export interface UpgradeCapableServer {
  on(
    event: "upgrade",
    listener: (req: IncomingMessage, socket: Socket, head: Buffer) => void,
  ): unknown;
}

export interface AttachWsProxyOptions {
  /** Overridable for tests; defaults to BACKEND_URL / http://localhost:8080. */
  backendUrl?: string;
  maxQueueMessages?: number;
  maxQueueBytes?: number;
  handshakeTimeoutMs?: number;
  idleTimeoutMs?: number;
  maxClientBufferedBytes?: number;
  /**
   * Whether this listener may reject upgrades for paths outside `/ws/`.
   *
   * True in production, where prod.ts owns the server outright and an
   * unknown upgrade path should get a rejection rather than hang. False
   * under `astro dev`, where Vite owns the same httpServer for its HMR
   * socket at `/`: Vite completes that upgrade first, and this listener
   * still runs afterward. Rejecting there writes a raw HTTP response onto
   * an already-upgraded socket and destroys it, which kills HMR and makes
   * Vite full-page-reload in a loop. The bridge owns `/ws/*` and nothing
   * else, so off this path it must leave the socket alone.
   */
  ownUnmatchedPaths?: boolean;
}

/**
 * Attaches the WS bridge to any node:http-compatible server's 'upgrade'
 * event — the real production server (prod.ts) and Vite's dev httpServer
 * (dev-plugin.ts) both call this, so dev and prod run the identical
 * dispatch logic (R18).
 */
export function attachWsProxy(
  httpServer: UpgradeCapableServer,
  options: AttachWsProxyOptions = {},
): void {
  const ownUnmatchedPaths = options.ownUnmatchedPaths ?? true;
  const wss = new WebSocketServer({
    noServer: true,
    maxPayload: MAX_PAYLOAD_BYTES,
  });

  httpServer.on(
    "upgrade",
    (req: IncomingMessage, socket: Socket, head: Buffer) => {
      const rawUrl = req.url ?? "";
      const check = checkWsPath(rawUrl);
      if (!check.ok) {
        // A path outside `/ws/` belongs to whoever else is listening on this
        // server — under `astro dev` that is Vite's HMR socket, which has
        // already completed its own upgrade by the time this listener runs.
        // Writing a rejection onto that socket destroys a live connection.
        if (check.reason === "outside" && !ownUnmatchedPaths) return;
        writeRawRejection(
          socket,
          check.status,
          check.status === 400 ? "Invalid WS path" : "Unknown WS endpoint",
        );
        return;
      }

      if ((req.headers.upgrade ?? "").toLowerCase() !== "websocket") {
        writeRawRejection(socket, 426, "Expected WebSocket upgrade");
        return;
      }

      // No client negotiates a subprotocol, and a tab loaded before exec moved
      // to in-band auth offers its bearer token as one. Under Bun, `ws` echoes
      // the first offered subprotocol unless handleProtocols names another,
      // which would put that token in a response header, so an offer is
      // refused before the handshake.
      if (req.headers["sec-websocket-protocol"] !== undefined) {
        writeRawRejection(
          socket,
          400,
          "WebSocket subprotocols are not supported",
        );
        return;
      }

      wss.handleUpgrade(req, socket, head, (clientWs) => {
        // An 'upgrade' listener runs outside any request-scoped error
        // handling: a throw here is an uncaughtException, and node's default
        // for that is to exit. One malformed upgrade would take down the
        // whole frontend for every user. Everything below this line is
        // reachable from an unauthenticated request, so it is contained.
        try {
          bridgeConnection(clientWs, check.path, {
            backendUrl: options.backendUrl ?? getBackendUrl(),
            origin: req.headers.origin,
            clientIp: clientIp(req),
            maxQueueMessages: options.maxQueueMessages ?? MAX_QUEUE_MESSAGES,
            maxQueueBytes: options.maxQueueBytes ?? MAX_QUEUE_BYTES,
            handshakeTimeoutMs:
              options.handshakeTimeoutMs ?? HANDSHAKE_TIMEOUT_MS,
            idleTimeoutMs: options.idleTimeoutMs ?? IDLE_TIMEOUT_MS,
            maxClientBufferedBytes:
              options.maxClientBufferedBytes ?? MAX_CLIENT_BUFFERED_BYTES,
          });
        } catch (err) {
          console.error("[ws-proxy] failed to bridge upgrade:", err);
          try {
            clientWs.close(1011, "bridge failed");
          } catch {
            /* the socket may already be unusable; destroying it is enough */
          }
          socket.destroy();
        }
      });
    },
  );
}

/**
 * TypeScript's `ArrayBufferView`/typed-array types are generic over their
 * backing buffer, defaulting to the broader `ArrayBufferLike` (which
 * includes `SharedArrayBuffer`), while the global `WebSocket#send()`'s
 * `BufferSource` union pins that generic to plain `ArrayBuffer`. A Buffer
 * from `Buffer.concat`/`Buffer.from`/`Buffer.isBuffer` is always backed by
 * a real ArrayBuffer at runtime, so this narrows the static type to match
 * without copying the data.
 */
function asSendable(data: string | Buffer): string | Uint8Array<ArrayBuffer> {
  return typeof data === "string"
    ? data
    : (data as unknown as Uint8Array<ArrayBuffer>);
}

interface BridgeOptions {
  backendUrl: string;
  /** The browser's Origin header, relayed so the backend can check it. */
  origin: string | undefined;
  /** The browser's IP, relayed as X-Real-IP. */
  clientIp: string | undefined;
  maxQueueMessages: number;
  maxQueueBytes: number;
  handshakeTimeoutMs: number;
  idleTimeoutMs: number;
  maxClientBufferedBytes: number;
}

function bridgeConnection(
  clientWs: ServerClientSocket,
  path: string,
  opts: BridgeOptions,
): void {
  const target = new URL(opts.backendUrl);
  const wsProto = target.protocol === "https:" ? "wss:" : "ws:";
  const backendUrl = `${wsProto}//${target.host}/api/${path}`;

  // Every route authenticates in-band via the first queued message, so the
  // backend leg carries no credential of its own. It carries the browser's
  // Origin, unchanged, so the backend's origin check sees the real caller; a
  // request with no Origin is relayed without one, and the backend refuses it
  // outside dev mode.
  // It also carries the browser's IP as X-Real-IP (see clientIp).
  const headers: Record<string, string> = {};
  if (opts.origin) headers.Origin = opts.origin;
  if (opts.clientIp) headers["X-Real-IP"] = opts.clientIp;
  const backendSocket = new BunWebSocket(backendUrl, { headers });
  backendSocket.binaryType = "arraybuffer";

  let queue: Array<string | Buffer> = [];
  let queueBytes = 0;
  let closed = false;
  let idleTimer: ReturnType<typeof setTimeout>;
  let handshakeTimer: ReturnType<typeof setTimeout> | null = null;
  let keepaliveTimer: ReturnType<typeof setInterval> | null = null;

  const clearTimers = () => {
    clearTimeout(idleTimer);
    if (handshakeTimer) {
      clearTimeout(handshakeTimer);
      handshakeTimer = null;
    }
    if (keepaliveTimer) {
      clearInterval(keepaliveTimer);
      keepaliveTimer = null;
    }
  };

  /** Server-initiated teardown: idle timeout, handshake timeout, queue overflow. */
  const closeBoth = (code: number, reason: string) => {
    if (closed) return;
    closed = true;
    clearTimers();
    try {
      if (clientWs.readyState === OPEN) {
        clientWs.close(remapCloseCode(code), reason);
      }
    } catch {
      /* ignore */
    }
    try {
      if (
        backendSocket.readyState === OPEN ||
        backendSocket.readyState === CONNECTING
      ) {
        backendSocket.close();
      }
    } catch {
      /* ignore */
    }
  };

  /**
   * Restart the idle countdown.
   *
   * "Idle" has to mean "nobody is there", not "nobody has spoken recently".
   * The backend keeps every channel alive with a ping control frame every
   * 54s and sends no periodic data of its own, so counting only data frames
   * declared a perfectly healthy connection dead at 60s -- and then again
   * 60s after each reconnect. A quiet resource watch, a log tail on a silent
   * pod, an open terminal between keystrokes: all of them dropped on a loop.
   * The Fresh bridge had no idle timeout at all, so this was a regression
   * against the stack being replaced, not merely a rough edge.
   *
   * Control frames now count, on both legs. A genuinely dead peer stops
   * answering pings too, so the bound still does the job it was added for.
   */
  const resetIdle = () => {
    clearTimeout(idleTimer);
    idleTimer = setTimeout(() => {
      closeBoth(1000, "idle timeout");
      // A peer that stopped answering pings will not answer the close frame
      // either, and close() would hold the socket until its handshake times out.
      clientWs.terminate();
    }, opts.idleTimeoutMs);
  };
  resetIdle();

  // Liveness, not chattiness.
  //
  // The backend's own ping frames travel on the backend leg, where the
  // browser-standard WebSocket API gives no visibility into control frames
  // at all -- so the bridge cannot observe them and must not depend on
  // them. Instead it proves liveness itself: ping the browser on a cadence
  // well inside the idle bound and count the reply. Browsers answer a ping
  // frame automatically, so a healthy connection resets the timer whether or
  // not anyone is sending data, and a peer that has vanished stops replying
  // and is still reaped on schedule.
  clientWs.on("ping", resetIdle);
  clientWs.on("pong", resetIdle);
  // The cadence is derived from the bound, never fixed: a caller that lowers
  // idleTimeoutMs (the tests do) must still get a ping inside it, or the
  // keepalive cannot do its job and a healthy socket is reaped anyway.
  const keepalivePeriod = Math.max(
    50,
    Math.min(KEEPALIVE_PING_MS, Math.floor(opts.idleTimeoutMs / 3)),
  );
  keepaliveTimer = setInterval(() => {
    if (closed || clientWs.readyState !== OPEN) return;
    try {
      clientWs.ping();
    } catch {
      /* a socket mid-teardown will be reaped by the idle bound */
    }
  }, keepalivePeriod);

  handshakeTimer = setTimeout(() => {
    if (backendSocket.readyState !== OPEN) {
      closeBoth(1011, "backend handshake timeout");
    }
  }, opts.handshakeTimeoutMs);

  // Client -> backend (or queue, until the backend socket opens). This is
  // what protects the auth token sent as the first message on every route.
  clientWs.on("message", (data: Buffer | Buffer[], isBinary: boolean) => {
    if (closed) return;
    resetIdle();
    const buf = Buffer.isBuffer(data) ? data : Buffer.concat(data);
    const payload: string | Buffer = isBinary ? buf : buf.toString("utf-8");

    if (backendSocket.readyState === OPEN) {
      backendSocket.send(asSendable(payload));
      return;
    }
    if (backendSocket.readyState !== CONNECTING) {
      return; // backend already closing/closed -- nothing sane to do
    }

    const size = Buffer.byteLength(payload);
    if (
      queue.length + 1 > opts.maxQueueMessages ||
      queueBytes + size > opts.maxQueueBytes
    ) {
      closeBoth(1009, "queue limit exceeded");
      return;
    }
    queue.push(payload);
    queueBytes += size;
  });

  backendSocket.addEventListener("open", () => {
    if (closed) return;
    if (handshakeTimer) {
      clearTimeout(handshakeTimer);
      handshakeTimer = null;
    }
    const pending = queue;
    queue = [];
    queueBytes = 0;
    for (const msg of pending) {
      backendSocket.send(asSendable(msg));
    }
  });

  // Backend -> client.
  backendSocket.addEventListener("message", (event: MessageEvent) => {
    if (closed) return;
    resetIdle();
    if (clientWs.readyState !== OPEN) return;
    if (clientWs.bufferedAmount > opts.maxClientBufferedBytes) {
      closeBoth(1008, "client too slow");
      // A tab that stopped reading cannot take the close frame either, and
      // close() would hold the backlog until its handshake times out.
      clientWs.terminate();
      return;
    }
    const payload =
      typeof event.data === "string"
        ? event.data
        : Buffer.from(event.data as ArrayBuffer);
    clientWs.send(payload);
  });

  backendSocket.addEventListener("close", (event: CloseEvent) => {
    closeBoth(remapCloseCode(event.code), event.reason || "");
  });

  // Per the WebSocket spec, a 'close' event always follows an 'error' one
  // (failed handshake or abrupt termination both end in 'close' with a
  // code) -- so 'error' itself is a no-op here rather than a second,
  // racing path into closeBoth. Racing it against 'close' is what used to
  // make an abrupt backend termination surface as 1011 instead of the
  // 1006 -> 1000 remap 'close' is responsible for.
  backendSocket.addEventListener("error", () => {});

  clientWs.on("close", () => {
    if (closed) return;
    closed = true;
    clearTimers();
    try {
      if (
        backendSocket.readyState === OPEN ||
        backendSocket.readyState === CONNECTING
      ) {
        backendSocket.close();
      }
    } catch {
      /* ignore */
    }
  });

  clientWs.on("error", () => {
    try {
      backendSocket.close();
    } catch {
      /* ignore */
    }
  });
}
