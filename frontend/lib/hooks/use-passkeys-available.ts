import { useEffect, useState } from "react";
import { api } from "@/lib/api.ts";
import { passkeysSupported } from "@/lib/passkey.ts";
import { hasDom } from "@/src/lib/has-dom.ts";

/** Whether /auth/providers' metadata says this install offers passkeys. */
export function passkeysAvailableFrom(metadata: unknown): boolean {
  return (
    (metadata as { passkeysAvailable?: unknown } | undefined)
      ?.passkeysAvailable === true
  );
}

export interface PasskeysAvailability {
  /** The answer once known; null while checking, or after the check failed. */
  available: boolean | null;
  /** Why the check failed, or null. */
  error: unknown;
}

const CHECKING: PasskeysAvailability = { available: null, error: null };

/**
 * Asks /auth/providers whether this install offers passkeys. The first render
 * is always still checking, on the server and in the browser alike.
 *
 * With `inThisBrowser`, the answer is also no when this browser cannot use
 * passkeys here (see passkeysSupported), and the server is not asked.
 */
export function usePasskeysAvailable({
  inThisBrowser = false,
}: {
  inThisBrowser?: boolean;
} = {}): PasskeysAvailability {
  const [result, setResult] = useState(CHECKING);

  useEffect(() => {
    if (!hasDom()) return;
    if (inThisBrowser && !passkeysSupported()) {
      setResult({ available: false, error: null });
      return;
    }
    let active = true;
    api<unknown>("/v1/auth/providers")
      .then((res) => {
        if (active) {
          setResult({
            available: passkeysAvailableFrom(res.metadata),
            error: null,
          });
        }
      })
      .catch((error: unknown) => {
        if (active) setResult({ available: null, error });
      });
    return () => {
      active = false;
    };
  }, [inThisBrowser]);

  return result;
}
