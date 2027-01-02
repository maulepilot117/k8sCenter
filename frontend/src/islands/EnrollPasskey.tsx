import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { ApiError, setAccessToken } from "@/lib/api.ts";
import {
  createPasskey,
  isPasskeyCancelled,
  type PasskeyCeremony,
  passkeysSupported,
  postPublic,
  type SessionTokens,
  syncAcceptedPasskeys,
} from "@/lib/passkey.ts";

/** The longest passkey name the server accepts. */
const MAX_NAME = 64;

/** Shown for a link with no token, and for one the server refuses. */
const INVALID_LINK =
  "This enrollment link is invalid or has expired; ask an administrator for a new one.";

type Phase =
  | { kind: "loading" }
  | { kind: "invalid"; message: string }
  | { kind: "unsupported" }
  | { kind: "ready"; token: string; ceremony: PasskeyCeremony };

/** Whether err is the server refusing the link itself. */
function linkRefused(err: unknown): err is ApiError {
  return (
    err instanceof ApiError &&
    err.status === 400 &&
    /enrollment link/i.test(err.detail ?? "")
  );
}

/**
 * Redeems an enrollment link (passkey plan U13, R10–R12, KTD11): the holder
 * registers a passkey on the account the link was issued for and is signed
 * in. The one-time token is in the URL fragment; it is read, then stripped
 * from the address bar and history, and sent only in request bodies.
 */
export default function EnrollPasskey() {
  const [phase, setPhase] = useState<Phase>({ kind: "loading" });
  const [name, setName] = useState("My passkey");
  const [error, setError] = useState("");
  const [working, setWorking] = useState(false);
  // Counts the links read, so only the latest one's answer is shown.
  const latestLink = useRef(0);

  async function begin(token: string): Promise<void> {
    const link = ++latestLink.current;
    try {
      const ceremony = await postPublic<PasskeyCeremony>(
        "/v1/auth/passkey/enroll/begin",
        { token },
      );
      if (link !== latestLink.current) return;
      setPhase({ kind: "ready", token, ceremony });
    } catch (err) {
      if (link !== latestLink.current) return;
      setPhase({
        kind: "invalid",
        message: linkRefused(err)
          ? INVALID_LINK
          : "Could not check this enrollment link. Reload the page to try again.",
      });
    }
  }

  // Read the token from the fragment, then remove it from the URL so it is
  // not left in the address bar, history or a bookmark. A link opened over
  // this page changes only the fragment, which reloads nothing, so each
  // hashchange reads the new link.
  // biome-ignore lint/correctness/useExhaustiveDependencies: subscribes once on mount; begin only sets state
  useEffect(() => {
    function readLink() {
      const token = decodeURIComponent(globalThis.location.hash.slice(1));
      if (globalThis.location.hash) {
        history.replaceState(
          history.state,
          "",
          globalThis.location.pathname + globalThis.location.search,
        );
      }
      if (!token) {
        setPhase({ kind: "invalid", message: INVALID_LINK });
        return;
      }
      if (!passkeysSupported()) {
        setPhase({ kind: "unsupported" });
        return;
      }
      setError("");
      // An attempt on the previous link may still be running; it stops on
      // its own (handleSubmit), so this link's form starts idle.
      setWorking(false);
      setPhase({ kind: "loading" });
      void begin(token);
    }
    function onHashChange() {
      if (globalThis.location.hash) readLink();
    }
    readLink();
    globalThis.addEventListener("hashchange", onHashChange);
    return () => globalThis.removeEventListener("hashchange", onHashChange);
  }, []);

  async function handleSubmit(e: { preventDefault(): void }) {
    e.preventDefault();
    if (phase.kind !== "ready") return;
    const { token, ceremony } = phase;
    // A link opened over the page while this attempt runs replaces it: the
    // attempt stops at its next step rather than signing in with, showing
    // an error for, or retrying the old link.
    const link = latestLink.current;
    const superseded = () => link !== latestLink.current;
    setError("");
    setWorking(true);
    try {
      const credential = await createPasskey(ceremony.options);
      if (superseded()) return;
      const tokens = await postPublic<SessionTokens>(
        "/v1/auth/passkey/enroll/finish",
        { token, ceremonyId: ceremony.ceremonyId, credential, name },
      );
      if (superseded()) return;
      setAccessToken(tokens.accessToken);
      await syncAcceptedPasskeys();
      if (superseded()) return;
      // The one-time link has been consumed. If the session module cannot
      // load, offer sign-in with the new passkey instead of retrying the link.
      const session = await import("@/lib/auth.ts").catch(() => null);
      if (superseded()) return;
      const destination = session
        ? await session.signInDestination()
        : "/login";
      if (!superseded()) globalThis.location.href = destination;
      return;
    } catch (err) {
      if (superseded()) return;
      if (isPasskeyCancelled(err)) {
        // The ceremony was not used; the same one can be tried again.
        setWorking(false);
        return;
      }
      if (linkRefused(err)) {
        setPhase({ kind: "invalid", message: INVALID_LINK });
        setWorking(false);
        return;
      }
      setError(
        err instanceof ApiError
          ? (err.detail ?? "Could not add the passkey")
          : "Could not create a passkey on this device",
      );
      // A finish that failed used up its ceremony; start a fresh one so the
      // next attempt can run.
      await begin(token);
    }
    setWorking(false);
  }

  if (phase.kind === "loading") {
    return <p className="text-sm text-text-secondary">Checking your link…</p>;
  }
  if (phase.kind === "invalid") {
    return <Alert variant="error">{phase.message}</Alert>;
  }
  if (phase.kind === "unsupported") {
    return (
      <Alert variant="warning">
        This browser cannot create a passkey here. Open the link in an
        up-to-date browser, over the address your administrator gave you.
      </Alert>
    );
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-5">
      <p className="text-sm text-text-secondary">
        Create a passkey to sign in to k8sCenter. Your device will ask you to
        confirm with your fingerprint, face, screen lock or security key.
      </p>
      {error && <Alert variant="error">{error}</Alert>}
      <Input
        label="Passkey name"
        type="text"
        value={name}
        onChange={(e) => setName(e.currentTarget.value)}
        required
        maxLength={MAX_NAME}
        description="A name to tell this passkey apart from others you add later."
      />
      <Alert variant="info">
        After this, your account signs in with passkeys only. The k8sCenter
        mobile app cannot sign in with a passkey yet.
      </Alert>
      <Button
        type="submit"
        variant="primary"
        size="lg"
        loading={working}
        className="w-full"
      >
        Create passkey
      </Button>
    </form>
  );
}
