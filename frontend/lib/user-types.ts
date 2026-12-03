/** How a local account signs in, derived by the server (passkey plan KTD4):
 * any passkey means passkey; no password and no passkey is awaiting
 * enrollment. */
export type SignInMethod = "password" | "passkey" | "awaiting_enrollment";

/** Local user record from /api/v1/users — matches backend auth.UserRecord (json:"-" on password). */
export interface LocalUser {
  id: string;
  username: string;
  k8sUsername: string;
  k8sGroups: string[];
  roles: string[];
  /** Absent when the server could not read passkey usage. */
  signInMethod?: SignInMethod;
  passkeyCount?: number;
  passkeyLastUsedAt?: string | null;
}

/** A one-time enrollment link, from POST /users (as `enrollmentLink`) or
 * POST /users/{id}/enrollment-link. */
export interface EnrollmentLinkIssued {
  url: string;
  expiresAt: string;
}
