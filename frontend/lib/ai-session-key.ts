import { getAccessToken } from "./api.ts";
import { useAuth as authSignals } from "./auth.ts";
import { base64urlToBytes } from "./passkey.ts";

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
