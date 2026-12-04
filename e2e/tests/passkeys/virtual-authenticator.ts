import { readFileSync, writeFileSync, mkdirSync } from "fs";
import path from "path";
import { fileURLToPath } from "url";
import type { CDPSession, Page } from "@playwright/test";

/**
 * Chromium's virtual WebAuthn authenticator, driven over CDP (passkey plan
 * U14, KTD18). It answers navigator.credentials.create/get without a prompt:
 * a platform authenticator with resident keys and user verification, so
 * every passkey the app creates is discoverable and user-verified, as the
 * server requires.
 *
 * An authenticator belongs to one page. A passkey made in one page is moved
 * to another by exporting it (credentials()) and adding it there
 * (addCredentials()); the setup project saves the first admin's passkey to
 * a file for the specs that sign in with it.
 */

/** A credential as WebAuthn.getCredentials returns it. */
export interface VirtualCredential {
  credentialId: string;
  isResidentCredential: boolean;
  rpId?: string;
  privateKey: string;
  userHandle?: string;
  signCount: number;
}

export interface VirtualAuthenticator {
  cdp: CDPSession;
  id: string;
  /** The passkeys this authenticator holds. */
  credentials(): Promise<VirtualCredential[]>;
  /** Adds passkeys exported from another authenticator. */
  addCredentials(creds: VirtualCredential[]): Promise<void>;
  /** Removes one passkey, as if the user deleted it from the device. */
  removeCredential(credentialId: string): Promise<void>;
}

/** Attaches a virtual authenticator to page. */
export async function addVirtualAuthenticator(
  page: Page,
): Promise<VirtualAuthenticator> {
  // The virtual authenticator answers a conditional (autofill) request on its
  // own, which no browser does until the user picks a passkey, so the login
  // page would sign in as it loads and race the button a spec presses. Report
  // conditional UI as unavailable: only a button, a step-up or a registration
  // starts a ceremony.
  await page.addInitScript(() => {
    const credential = (globalThis as { PublicKeyCredential?: object })
      .PublicKeyCredential;
    if (credential) {
      Object.defineProperty(credential, "isConditionalMediationAvailable", {
        value: () => Promise.resolve(false),
        configurable: true,
      });
    }
  });
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  const { authenticatorId } = await cdp.send(
    "WebAuthn.addVirtualAuthenticator",
    {
      options: {
        protocol: "ctap2",
        transport: "internal",
        hasResidentKey: true,
        hasUserVerification: true,
        isUserVerified: true,
        automaticPresenceSimulation: true,
      },
    },
  );
  return {
    cdp,
    id: authenticatorId,
    async credentials() {
      const res = await cdp.send("WebAuthn.getCredentials", {
        authenticatorId,
      });
      return res.credentials as VirtualCredential[];
    },
    async addCredentials(creds) {
      for (const credential of creds) {
        await cdp.send("WebAuthn.addCredential", {
          authenticatorId,
          credential,
        });
      }
    },
    async removeCredential(credentialId) {
      await cdp.send("WebAuthn.removeCredential", {
        authenticatorId,
        credentialId,
      });
    },
  };
}

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const AUTH_DIR = path.join(__dirname, "../../playwright/.auth");

/** The first admin's username, registered by passkey.setup.ts. */
export const PASSKEY_ADMIN = "admin";

/** Where the setup project saves the admin's session (its refresh cookie). */
export const PASSKEY_ADMIN_STATE = path.join(AUTH_DIR, "passkey-admin.json");

const ADMIN_PASSKEY_FILE = path.join(AUTH_DIR, "passkey-admin-credential.json");

/**
 * How far each load raises the admin passkey's signature counter: more than
 * the ceremonies one test makes with it.
 */
const COUNTER_STEP = 1000;

/** Saves the admin's passkey for the specs that sign in with it. */
export function saveAdminPasskey(creds: VirtualCredential[]): void {
  mkdirSync(AUTH_DIR, { recursive: true });
  writeFileSync(ADMIN_PASSKEY_FILE, JSON.stringify(creds));
}

/**
 * Attaches a virtual authenticator holding the admin's passkey to page, as
 * if it were the device the admin registered it on.
 *
 * The server refuses a device-bound passkey whose signature counter does not
 * go up (clone detection, KTD16), and the virtual one is device-bound. A real
 * device keeps one counter; here every page starts from the saved file, so
 * each load raises the counter past what earlier pages and retries used, and
 * saves the raised value for the next load. That assumes loads do not
 * overlap: CI runs the passkey project on one worker.
 */
export async function addAdminPasskey(
  page: Page,
): Promise<VirtualAuthenticator> {
  const authenticator = await addVirtualAuthenticator(page);
  const saved = JSON.parse(
    readFileSync(ADMIN_PASSKEY_FILE, "utf8"),
  ) as VirtualCredential[];
  const raised = saved.map((credential) => ({
    ...credential,
    signCount: credential.signCount + COUNTER_STEP,
  }));
  writeFileSync(ADMIN_PASSKEY_FILE, JSON.stringify(raised));
  await authenticator.addCredentials(raised);
  return authenticator;
}

/**
 * Signs page in with the passkey button and returns the access token the
 * sign-in issued, for API calls the spec makes beside the UI. The page's
 * authenticator must hold a passkey for the account.
 */
export async function signInWithPasskey(page: Page): Promise<string> {
  await page.goto("/login");
  const finished = page.waitForResponse(
    (res) =>
      res.url().endsWith("/api/v1/auth/passkey/login/finish") &&
      res.request().method() === "POST",
  );
  await page.getByRole("button", { name: "Sign in with passkey" }).click();
  const res = await finished;
  if (!res.ok()) {
    throw new Error(`passkey sign-in failed: ${res.status()}`);
  }
  const token = (await res.json())?.data?.accessToken;
  if (typeof token !== "string" || token === "") {
    throw new Error("passkey sign-in returned no access token");
  }
  await page.waitForURL("/");
  return token;
}

/**
 * Opens a step-up window for the session token belongs to by confirming with
 * the passkey on page's authenticator, outside the step-up dialog: for specs
 * whose subject is something else that needs one (creating a user, issuing
 * a link). The window is per session and lasts 10 minutes.
 */
export async function stepUpWithPasskey(
  page: Page,
  token: string,
): Promise<void> {
  const failure = await page.evaluate(async (accessToken) => {
    const headers = {
      Authorization: `Bearer ${accessToken}`,
      "Content-Type": "application/json",
      "X-Requested-With": "XMLHttpRequest",
    };
    const begin = await fetch("/api/v1/auth/stepup/passkey/begin", {
      method: "POST",
      headers,
      body: "{}",
    });
    if (!begin.ok) return `begin: ${begin.status}`;
    const { data } = await begin.json();
    const cred = (await navigator.credentials.get({
      publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(
        data.options.publicKey,
      ),
    })) as PublicKeyCredential | null;
    if (!cred) return "no credential";
    const finish = await fetch("/api/v1/auth/stepup/passkey/finish", {
      method: "POST",
      headers,
      body: JSON.stringify({
        ceremonyId: data.ceremonyId,
        credential: cred.toJSON(),
      }),
    });
    return finish.ok ? "" : `finish: ${finish.status}`;
  }, token);
  if (failure) throw new Error(`passkey step-up failed (${failure})`);
}
