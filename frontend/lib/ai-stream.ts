/** Client only. Never serialize this module's resume state into a page. */

import { effect } from "@/src/lib/signals.ts";
import {
  ApiError,
  api,
  apiStream,
  getAccessToken,
  onAccessTokenChange,
} from "./api.ts";
import { useAuth as authSignals } from "./auth.ts";
import { currentTarget } from "./cluster.ts";
import { base64urlToBytes } from "./passkey.ts";

interface Frame {
  jobId: string;
  sequence: number;
  cursor: string;
  evidenceIds?: string[];
}
export type AIEvent = Frame &
  (
    | { kind: "state" | "terminal"; payload: { state: string } }
    | { kind: "consent"; payload: { state: "awaiting_consent" } }
    | { kind: "delta"; payload: { text: string } }
    | { kind: "citation"; evidenceIds: string[]; payload?: never }
  );

interface InvestigationDetail {
  id: string;
  jobId: string;
  state: string;
  [field: string]: unknown;
}

/** Replace the displayed investigation with detail. Never append across a gap. */
export class AICursorExpired extends Error {
  constructor(readonly detail: InvestigationDetail) {
    super("AI cursor expired");
    this.name = "AICursorExpired";
  }
}

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
function validID(id: unknown): id is string {
  return (
    typeof id === "string" &&
    uuid.test(id) &&
    id !== "00000000-0000-0000-0000-000000000000"
  );
}

const decoder = new TextDecoder("utf-8", { fatal: true });
// The API client checks the displayed provider and account before every fetch.
// Also pin the sign-in session across refreshes and while a response is open.
export function sessionKey() {
  const user = authSignals().user.value;
  const token = getAccessToken();
  if (!user || !token) return;
  try {
    const { sub, provider, sid } = JSON.parse(
      decoder.decode(base64urlToBytes(token.split(".")[1])),
    );
    if (
      sub === user.id &&
      provider === user.provider &&
      typeof sid === "string" &&
      sid
    )
      return JSON.stringify([sub, provider, sid]);
  } catch {
    // Malformed credentials cannot identify a session.
  }
}

function parseEvent(bytes: Uint8Array): AIEvent {
  // Avoid exposing JSON.parse's private input excerpt in an error.
  try {
    const event: AIEvent = JSON.parse(decoder.decode(bytes));
    const { jobId, sequence, cursor, evidenceIds } = event;
    if (
      validID(jobId) &&
      Number.isSafeInteger(sequence) &&
      sequence > 0 &&
      typeof cursor === "string" &&
      /^[0-9a-f]{64}$/.test(cursor) &&
      (evidenceIds === undefined ||
        (Array.isArray(evidenceIds) && evidenceIds.every(validID)))
    ) {
      switch (event.kind) {
        case "citation":
          if (evidenceIds?.length && event.payload === undefined) return event;
          break;
        case "delta":
          if (typeof event.payload?.text === "string") return event;
          break;
        case "consent":
          if (event.payload?.state === "awaiting_consent") return event;
          break;
        case "state":
        case "terminal":
          if (typeof event.payload?.state === "string" && event.payload.state)
            return event;
          break;
      }
    }
  } catch {
    // The same generic error covers invalid UTF-8 and invalid JSON.
  }
  throw new Error("Invalid AI event");
}

class Disconnected extends Error {}
class Gap extends Error {}

async function* frames(response: Response, signal: AbortSignal) {
  if (!response.body) throw new Disconnected("Empty AI response");
  const reader = response.body.getReader();
  const cancel = () => {
    void reader.cancel().catch(() => {});
  };
  signal.addEventListener("abort", cancel, { once: true });
  const frame = new Uint8Array(100 * 1024);
  let used = 0;
  try {
    while (true) {
      signal.throwIfAborted();
      const { done, value } = await reader.read().catch(() => {
        throw new Disconnected("AI stream disconnected");
      });
      signal.throwIfAborted();
      if (done) {
        // A newline commits the frame. Never join partial bytes across requests.
        if (used) throw new Disconnected("Incomplete AI event");
        return;
      }
      let start = 0;
      while (start < value.length) {
        const newline = value.indexOf(10, start);
        const end = newline === -1 ? value.length : newline;
        if (used + end - start > frame.length)
          throw new Error("Invalid AI event");
        frame.set(value.subarray(start, end), used);
        used += end - start;
        if (newline !== -1) {
          if (used) yield parseEvent(frame.subarray(0, used));
          used = 0;
        }
        start = end + 1;
      }
    }
  } finally {
    signal.removeEventListener("abort", cancel);
    cancel();
    reader.releaseLock();
  }
}

// Keep only the opaque binding and job in memory, never a bearer or event text.
interface Binding extends Pick<Frame, "jobId" | "cursor" | "sequence"> {
  ambiguous: boolean;
}
const bindings = new Map<string, Binding>();
// Eviction forgets whether a job has rotated. New entries then require the
// explicit opaque cursor to resume, just like a known handoff.
let evicted = false;
function remember(key: string, event: AIEvent): Binding {
  const previous = bindings.get(key);
  const same =
    previous?.jobId === event.jobId && previous.cursor === event.cursor;
  const binding = {
    jobId: event.jobId,
    cursor: event.cursor,
    sequence: same
      ? Math.max(previous.sequence, event.sequence)
      : event.sequence,
    ambiguous: previous ? previous.ambiguous || !same : evicted,
  };
  bindings.delete(key);
  bindings.set(key, binding);
  if (bindings.size > 64) {
    bindings.delete(bindings.keys().next().value as string);
    evicted = true;
  }
  return binding;
}

function backoff(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    function cancel() {
      clearTimeout(timer);
      reject(signal.reason);
    }
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", cancel);
      resolve();
    }, ms);
    signal.addEventListener("abort", cancel, { once: true });
  });
}

/** Follow a single investigation using only read requests. A 204 confirms that
 * there is no later turn after the last terminal, consent or paused event.
 * Pass the last emitted cursor alongside its offset to resume after handoffs. */
export async function followAI(
  id: string,
  after: number,
  signal: AbortSignal,
  emit: (e: AIEvent) => void,
  cursor?: string,
): Promise<void> {
  signal.throwIfAborted();
  if (!validID(id) || !Number.isSafeInteger(after) || after < 0)
    throw new Error("Invalid AI stream position");
  const session = sessionKey();
  if (!session) throw new ApiError(401, 401, "Missing AI session");
  const { clusterId, generation, epoch } = currentTarget();
  const key = JSON.stringify([session, clusterId, generation, id]);
  const scope = new AbortController();
  const active = AbortSignal.any([signal, scope.signal]);
  const check = (): undefined => {
    const target = currentTarget();
    if (
      sessionKey() !== session ||
      target.epoch !== epoch ||
      target.clusterId !== clusterId ||
      target.generation !== generation
    )
      scope.abort();
  };
  const stopWatching = effect(check);
  const stopToken = onAccessTokenChange(check);
  const path = `/v1/ai/investigations/${id}`;
  let binding = after ? bindings.get(key) : undefined;
  let failures = 0;
  try {
    if (
      (after &&
        (!binding ||
          after > binding.sequence ||
          (binding.ambiguous && !cursor))) ||
      (cursor !== undefined && cursor !== binding?.cursor)
    )
      throw new Gap();
    while (true) {
      active.throwIfAborted();
      const start = Date.now();
      const previous = after;
      const attempt = AbortSignal.any([active, AbortSignal.timeout(20_000)]);
      try {
        const response = await apiStream(`${path}/events?after=${after}`, {
          clusterId,
          signal: attempt,
          headers: binding ? { "X-AI-Cursor": binding.cursor } : undefined,
        }).catch((error) => {
          if (error instanceof TypeError) throw new Disconnected(error.message);
          throw error;
        });
        active.throwIfAborted();
        if (response.status === 204) return;
        for await (const event of frames(response, attempt)) {
          active.throwIfAborted();
          if (
            binding &&
            (event.jobId !== binding.jobId || event.cursor !== binding.cursor)
          )
            throw new Gap();
          if (event.sequence <= after) continue;
          if (event.sequence !== after + 1) throw new Gap();
          try {
            // Keep the wire position intact even if the consumer edits its copy.
            emit({ ...event });
          } catch (error) {
            // Return directly so neither transport recovery nor a simultaneous
            // abort can replace the consumer's original failure.
            return Promise.reject(error);
          }
          binding = remember(key, event);
          after = event.sequence;
        }
        // Idle segments normally last ~14s. Avoid a tight loop on a broken proxy.
        if (after === previous && Date.now() - start < 10_000)
          throw new Disconnected("Empty AI segment");
        failures = 0;
      } catch (error) {
        active.throwIfAborted();
        if (
          !(error instanceof Disconnected) &&
          !attempt.aborted &&
          !(error instanceof ApiError && [502, 503, 504].includes(error.status))
        )
          throw error;
        if (after !== previous) failures = 0;
        if (failures >= 3) throw error;
        await backoff(100 * 2 ** failures++, active);
      }
    }
  } catch (error) {
    active.throwIfAborted();
    if (
      !(error instanceof Gap) &&
      !(
        error instanceof ApiError &&
        error.status === 409 &&
        error.reason === "cursor_expired"
      )
    )
      throw error;
    // Retain the previous job identity so a subsequent fresh replay cannot
    // silently rebind an old offset to a new job.
    const { data } = await api<InvestigationDetail>(path, {
      method: "GET",
      cache: "no-store",
      clusterId,
      signal: active,
    });
    active.throwIfAborted();
    if (
      data?.id !== id ||
      !validID(data.jobId) ||
      typeof data.state !== "string"
    )
      throw new Error("Invalid AI investigation");
    throw new AICursorExpired(data);
  } finally {
    stopWatching();
    stopToken();
  }
}
