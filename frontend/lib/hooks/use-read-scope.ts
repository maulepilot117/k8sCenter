import { useEffect, useMemo, useState } from "react";
import { getAccessToken, onAccessTokenChange } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { clusterEpoch, selectedCluster } from "@/lib/cluster.ts";
import { base64urlToBytes } from "@/lib/passkey.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

// This only identifies a read lifetime. Authorization remains server-side.
// Rotating a token for the same session should not restart a poll.
function identity(
  token: string,
  user: { id: string; provider: string } | null,
) {
  try {
    const { sub, provider, sid } = JSON.parse(
      new TextDecoder("utf-8", { fatal: true }).decode(
        base64urlToBytes(token.split(".")[1]),
      ),
    );
    if (
      typeof sub === "string" &&
      sub &&
      typeof provider === "string" &&
      provider &&
      typeof sid === "string" &&
      sid &&
      (!user || (sub === user.id && provider === user.provider))
    ) {
      return JSON.stringify([sub, provider, sid]);
    }
  } catch {
    // An opaque token during bootstrap can only match itself.
    if (!user) return token;
  }
  return null;
}

export function useReadScope() {
  const clusterId = useSignalValue(selectedCluster);
  const epoch = useSignalValue(clusterEpoch);
  const user = useSignalValue(useAuth().user);
  const [signedOut, setSignedOut] = useState(false);
  const lifetime = useMemo(
    () => ({ user, controller: new AbortController() }),
    [user],
  );
  const signal = lifetime.controller.signal;
  useEffect(() => {
    let pinned: string | null = null;
    const check = () => {
      const token = getAccessToken();
      const key = token && identity(token, lifetime.user);
      if (!key || (pinned && key !== pinned)) {
        // Abort synchronously, before a refresh can replay under a new session.
        lifetime.controller.abort();
        setSignedOut(true);
        return;
      }
      pinned = key;
      setSignedOut(lifetime.controller.signal.aborted);
    };
    // A cold page may need the first request to restore a session.
    if (getAccessToken()) check();
    return onAccessTokenChange(check);
  }, [lifetime]);
  return useMemo(
    () => ({ clusterId, epoch, user, signedOut, signal }),
    [clusterId, epoch, user, signedOut, signal],
  );
}
