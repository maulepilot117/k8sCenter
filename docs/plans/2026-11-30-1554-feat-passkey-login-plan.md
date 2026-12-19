---
title: Passkey Login - Plan
type: feat
date: 2026-11-30
topic: passkey-login
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-brainstorm
execution: code
deepened: 2026-11-30
---

# Passkey Login - Plan

## Goal Capsule

- **Objective:** Local k8sCenter users sign in, and confirm sensitive actions, without a password that can be phished or reused. Once a user moves to passkeys, k8sCenter no longer accepts a password for that account.
- **Means:** WebAuthn passkeys through `go-webauthn` with all ceremony state in Postgres (KTD1, KTD3), and a server-side step-up grant tied to each sign-in session (KTD5).
- **Product authority:** The Product Contract below, made with the project owner on 2026-11-30, wins on product behavior. Key Technical Decisions win on mechanism within it. Passkey sign-in in the mobile app, multi-replica backends and the hardware-only enrollment rule are not active scope.
- **Execution profile:** Deep. Three PRs: step-up (PR1), passkey core (PR2), admin controls (PR3). `main` requires an approving human review per PR, and one PR covering all of this would be too large for one careful review. Follow CLAUDE.md's agent directives within each PR: phases of at most 5 files, `gitnexus impact` before editing a symbol, `detect_changes` before each commit, `/ce:review` before merge.
- **Stop conditions:** Stop and ask if a new dependency version is under 7 days old, if `gitnexus impact` reports HIGH or CRITICAL risk on a symbol not named in a unit's Files, or if implementation shows a Key Decision cannot work as written.
- **Who finishes:** `ce-work` builds and verifies each PR; the project owner reviews, smoke-tests on the homelab and merges.
- **Open blockers:** None.

---

## Product Contract

### Summary

Local users can sign in with passkeys, and enrolling one turns off that account's password. New and locked-out users are onboarded through single-use enrollment links rather than passwords, and the first admin registers a passkey during setup. A command run inside the cluster recovers a locked-out last admin. Admins can require passkeys for everyone, see who is still on a password, and revoke passkeys. Sensitive actions, including opening a pod terminal, sit behind a short step-up window that every user opens by re-verifying with their own credential. The plan ships step-up first, then passkeys, then the admin controls.

### Problem Frame

Local accounts are the k8sCenter sign-in that k8sCenter itself is responsible for. OIDC and LDAP users authenticate against an identity provider that can offer its own passkeys or MFA; local users have only a password stored as an Argon2id hash. A password can be phished, reused from a breached site, or typed into a look-alike page, and adding MFA on top leaves the password as the first thing an attacker collects. For a platform whose sessions impersonate users against Kubernetes clusters, a stolen local password means cluster access.

Today there is no second factor, no self-service account page, and no way for a user to manage their own credential; only an admin can set a local user's password. Sensitive actions such as revealing a Secret, opening a pod terminal or deleting a user run on the strength of whatever session token the browser holds.

### Key Decisions

- **A passkey replaces the password; it does not sit beside it.** Enrolling a first passkey turns off password sign-in for that account. Governs R5, R6. (session-settled: user-directed — chosen over keeping the password as an alternative, a password-then-passkey second factor, and mandatory passkeys for everyone at install: a password that still works keeps the phishing hole open.)
- **Single-use enrollment links are the only onboarding and recovery path when passkeys are available.** Governs R10–R13. (session-settled: user-directed — chosen over a temporary password followed by enrollment, and over a per-user choice of either: one mechanism covers onboarding and recovery, and no password ever exists for a passkey user.)
- **A command run in the backend pod recovers a locked-out last admin.** Governs R14. (session-settled: user-directed — chosen over a long-lived recovery token in Helm values and over prevention-only warnings: cluster access is the trust anchor, and no unlock secret sits in config.)
- **Web first; mobile passkey sign-in is a follow-up.** Governs R31, R32. (session-settled: user-directed — chosen over shipping web and mobile together and over a separate mobile app password: mobile has not launched publicly, and its passkeys need the same domain-association prerequisites still pending for the public-store launch.)
- **v1 is feature complete apart from the hardware-only rule: require-passkeys policy, alerts with session sign-out, step-up, and authenticator identity are all in.** Governs R17–R19, R20–R22, R23–R30, R33, R34. (session-settled: user-directed — chosen over the smaller baseline of self-service management, enrollment links, admin revoke and audit.)
- **The hardware-only enrollment rule is deferred; v1 only displays synced vs device-bound.** Governs R19, R34. (session-settled: user-directed — chosen over verified attestation against FIDO metadata and over trusting the authenticator's self-reported flag: real enforcement needs attestation plus an operator metadata step, and a self-reported rule is not enforcement.)
- **Step-up covers every user with their strongest credential.** Governs R24. (session-settled: user-directed — chosen over local and LDAP users only, and over passkey users only: every sensitive action is guarded however the user signed in.)
- **Opening a pod terminal is a guarded action.** Governs R23. (session-settled: user-directed — chosen over leaving exec unguarded and over guarding every YAML and wizard write: exec can read every Secret mounted in a pod, so leaving it out sidesteps the Secret-reveal guard.)
- **Step-up opens a short "sudo" window rather than prompting per action.** Governs R25, R26. (session-settled: user-directed — chosen over re-verifying for every action and over a window plus an always-prompt list: fewest rules, and the OIDC round-trip happens once per window.)
- **Mobile blocks guarded actions instead of answering step-up.** Governs R32. (session-settled: user-directed — chosen over adding a password re-entry sheet to the Flutter app: no mobile work now, accepting that Secret reveal moves to the web until the mobile follow-up.)
- **Passkey alerts are in-app only.** Governs R20. (session-settled: user-approved — chosen over adding an email address to local accounts: local users have no email on file, and today's email channel sends to a fixed recipient list, not to a user.)
- **Passkeys are available only on an install with a configured HTTPS hostname.** Browsers refuse WebAuthn on plain-HTTP origins other than localhost, and a passkey cannot be bound to an IP address. Governs R1–R3.
- **Adding or removing a passkey on your own account is itself a guarded action.** Without it, a stolen session could register an attacker's passkey and keep access after the session ends. Governs R23.
- **A user's first enrollment signs out their other sessions.** Those sessions were opened with the password being retired; if it was phished, the attacker's session would otherwise outlive the move. Governs R21. (session-settled: user-approved — chosen over leaving existing sessions alone on first enrollment: confirmed in the plan scoping summary.)
- **The step-up window has a fixed length of about 10 minutes in v1**, not an admin setting. Governs R25.
- **A user cannot remove their own last passkey**, because a passkey-only account would then have no way in. Recovery goes through an admin-issued link. Governs R8.

### Actors

- A1. Local user: signs in, manages their own passkeys, re-verifies for sensitive actions.
- A2. Admin: a local, LDAP or OIDC user with the admin role. Onboards users, revokes passkeys, sets passkey policy.
- A3. Cluster operator: has kubectl access to the k8sCenter namespace, configures the install, runs the recovery command. May be the same person as A2.
- A4. LDAP or OIDC user: never has a k8sCenter passkey, but is subject to step-up.
- A5. Mobile app and API clients: sign in with a password and cannot perform a passkey ceremony in v1.

### Account sign-in states

A local account moves between these states. The diagram complements R5–R16; the requirements are the authority.

```mermaid
stateDiagram-v2
  direction TB
  [*] --> PasswordOnly: created with a password (passkeys unavailable)
  [*] --> AwaitingEnrollment: created with an enrollment link
  PasswordOnly --> PasskeyOnly: user enrolls first passkey
  AwaitingEnrollment --> PasskeyOnly: link used to register a passkey
  PasskeyOnly --> PasskeyOnly: add or remove passkeys (never the last)
  PasskeyOnly --> AwaitingEnrollment: admin revokes all passkeys and issues a link
  PasskeyOnly --> PasswordOnly: admin password reset or recovery command while passkeys are unavailable
  PasswordOnly --> EnrollOnlySession: require-passkeys policy on, next password sign-in
  EnrollOnlySession --> PasskeyOnly: user enrolls
```

### Requirements

**Availability**

- R1. Passkey features are available only when the operator has configured the hostname k8sCenter is served on and it is served over HTTPS; a configured `localhost` hostname counts for development.
- R2. When passkeys are unavailable, every passkey control is hidden, sign-in and user creation work exactly as today, and the require-passkeys policy cannot be turned on.
- R3. When passwordless accounts exist, admins are warned that changing or removing the configured hostname will stop every passkey from working.

**Signing in**

- R4. The login page offers "Sign in with passkey" without the user typing a username, and also offers saved passkeys from the browser's autofill in the username field.
- R5. A local account that has at least one passkey cannot sign in with a password; the attempt fails the same way an invalid password does.
- R6. Local users who have not enrolled keep signing in with their password until they enroll or the require-passkeys policy applies to them (R17).
- R7. Passkey sign-in issues the same session as password sign-in today, with the same token lifetimes.

**Self-service passkey management**

- R8. A new account page lets a local user add a passkey, rename one, remove one, and see each passkey's provider, whether it is synced or hardware-bound, when it was added and when it was last used. Removing the last passkey is refused.
- R9. When a passkey is deleted on the server, k8sCenter tells the browser so the stale passkey stops being offered.

**Onboarding and recovery**

- R10. When passkeys are available, an admin creates a local user without a password and receives a single-use enrollment link to hand over.
- R11. An enrollment link expires after a short fixed period, works only for the account it was issued for, and stops working once used or once a newer link is issued for that account.
- R12. An admin can issue an enrollment link for an existing user who has lost their passkeys; using it registers a new passkey and signs the user out of every other session.
- R13. During first-run setup on an install where passkeys are available, the first admin registers a passkey instead of choosing a password. The setup token still gates setup.
- R14. A cluster operator can run a recovery command inside the backend pod that issues a one-time enrollment link for a named existing admin account, or a one-time password when passkeys are unavailable. It requires no shell in the container and is audit-logged.
- R15. On an install where passkeys are unavailable, an admin password reset restores password sign-in for an account that has no usable passkeys.
- R16. When passkeys are available, an admin cannot set a password for an account that has passkeys; recovery for that account uses an enrollment link.

**Admin controls**

- R17. An admin can turn on a require-passkeys policy, off by default. While it is on, a user still on a password is taken straight to passkey enrollment after their next password sign-in and cannot use k8sCenter until they enroll; their password stops working once they do. On mobile, such a user is told to enroll on the web.
- R18. The user list shows each local user's sign-in method (password, passkey, or awaiting enrollment), their passkey count, and when a passkey was last used, so admins can see who is still on a password.
- R19. An admin can revoke one or all of a user's passkeys.

**Alerts and session safety**

- R20. The affected user gets an in-app notification when a passkey is added to their account, when one is removed (by them or by an admin), when an enrollment link is used on their account, and when their password is turned off.
- R21. Removing or revoking a passkey, using an enrollment link on an existing account, and a user's first enrollment sign that user out of every other session.
- R22. Enrolling, renaming, removing and revoking passkeys, issuing and using enrollment links, running the recovery command, passkey sign-in, policy changes, and step-up success and failure are all audit-logged.

**Step-up re-verification**

- R23. These actions are guarded: revealing a Secret value; opening a terminal into a pod; creating or deleting a user, resetting a password, and changing a user's roles; issuing an enrollment link; adding or removing a passkey on your own account; revoking another user's passkeys; registering or removing a cluster; changing app settings; and changing the require-passkeys policy.
- R24. A guarded action needs a recent re-verification with the user's own strongest credential: a passkey if they have one, otherwise their local or LDAP password, otherwise a fresh sign-in at their OIDC provider that brings them back to what they were doing.
- R25. A successful re-verification opens a step-up window of about 10 minutes, during which guarded actions run without another prompt.
- R26. While the window is open the UI shows an "elevated" indicator with a time remaining and a control that ends the window early.
- R27. A guarded action attempted without an open window prompts for re-verification in place and then completes the action, without losing what the user entered.
- R28. A guarded request from a client that cannot re-verify gets a distinct "step-up required" error, not a generic authorization failure.
- R29. Failed re-verification attempts are rate-limited like sign-in, in a separate per-user allowance so they cannot lock the user out of signing in.
- R30. Step-up applies on remote clusters as well as the local one: registering or removing a cluster is guarded, and revealing a Secret or opening a terminal is guarded regardless of which cluster holds it.

**Mobile**

- R31. A passkey-only user cannot sign in on mobile in v1. The account page warns a user before their first enrollment that it will end mobile sign-in for them until the app supports passkeys.
- R32. On mobile, a guarded action shows a clear "do this on the web" message instead of a generic error.

**Authenticator identity**

- R33. Each passkey shows the provider that holds it (for example a platform password manager or a named security key) when the authenticator discloses it, and "Unknown provider" otherwise.
- R34. Each passkey shows whether it is synced across devices or bound to one device.

### Key Flows

- F1. First admin on a new install
  - **Trigger:** An operator opens setup on an install with a configured HTTPS hostname.
  - **Actors:** A3, A2
  - **Steps:** Operator presents the setup token, enters the admin username, and registers a passkey. Setup completes and the admin is signed in.
  - **Covered by:** R1, R13
- F2. Onboarding a new user
  - **Trigger:** An admin creates a local user.
  - **Actors:** A2, A1
  - **Steps:** Admin re-verifies (step-up), creates the user without a password, and copies the enrollment link. The user opens the link, registers a passkey, and is signed in.
  - **Covered by:** R10, R11, R23, R25
- F3. Existing password user moves to passkeys
  - **Trigger:** A password user opens the account page, or signs in while the require-passkeys policy is on.
  - **Actors:** A1
  - **Steps:** User re-verifies with their password, reads the mobile warning, and registers a passkey. Their password stops working, their other sessions end, and they get an in-app notification.
  - **Covered by:** R5, R8, R17, R20, R21, R23, R31
- F4. Step-up for a sensitive action
  - **Trigger:** A user clicks reveal on a Secret, or opens a pod terminal, with no open window.
  - **Actors:** A1 or A4
  - **Steps:** A prompt asks for the user's strongest credential. On success, the window opens, the indicator appears, and the action completes. Further guarded actions in the window do not prompt.
  - **Covered by:** R23–R27
- F5. Lost all passkeys
  - **Trigger:** A user cannot sign in because their only passkey is gone.
  - **Actors:** A1, A2
  - **Steps:** Admin re-verifies and issues an enrollment link. User registers a new passkey, other sessions are signed out, and the user is notified.
  - **Covered by:** R12, R20, R21
- F6. Last admin locked out
  - **Trigger:** No admin can sign in.
  - **Actors:** A3
  - **Steps:** Operator runs the recovery command in the backend pod for the admin's username, receives a one-time link (or a one-time password when passkeys are unavailable), and the admin regains access.
  - **Covered by:** R14, R22

### Acceptance Examples

- AE1. Covers R5. Given a user with one passkey, when they submit their old password on the login form, the sign-in fails with the standard invalid-credentials message and a failed-login audit entry.
- AE2. Covers R8. Given a user with exactly one passkey, when they try to remove it, the removal is refused and the passkey remains.
- AE3. Covers R11. Given an admin issued link A and then link B for the same user, when the user opens link A, it is rejected as no longer valid.
- AE4. Covers R2. Given an install with no configured hostname, when an admin opens the user list, there is no passkey column or enrollment-link control, and creating a user asks for a password as today.
- AE5. Covers R17. Given the require-passkeys policy is on, when a password user signs in with a correct password, they reach the enrollment screen and cannot open any other page until they register a passkey.
- AE6. Covers R24, R27. Given an OIDC user with no open window, when they click delete on a user, they complete a fresh sign-in at their identity provider and the delete confirmation is still in place and completes.
- AE7. Covers R25, R26. Given an open window, when the user clicks "end elevation", the next guarded action prompts again.
- AE8. Covers R28, R32. Given a mobile user reveals a Secret, the backend returns "step-up required" and the app shows "do this on the web".
- AE10. Covers R21. Given a user signed in on two browsers, when an admin revokes one of the user's passkeys, the other browser's session ends at its next request.
- AE11. Covers R15. Given passkeys were made unavailable by removing the hostname, when an admin resets a passwordless user's password, that user can sign in with the new password.
- AE12. Covers R23, R30. Given a user with no open window, when they open a terminal into a pod on a remote cluster, the terminal does not connect and the step-up prompt appears; after re-verifying, the terminal connects.
- AE13. Covers R29. Given someone holding a user's session fails step-up repeatedly until it is rate-limited, the real user can still sign in normally.

### Success Criteria

- A look-alike login page on another domain cannot collect anything that signs in a passkey-only account.
- The Playwright suite exercises passkey sign-in, enrollment, the enrollment link, and step-up end to end with a virtual authenticator.

<!-- ce-section: work-relationships -->
### How This Work Fits Together

This plan covers web passkey login, onboarding, admin controls and step-up for local users. The surrounding breakdown below is the current understanding, not a committed roadmap.

- Mobile passkey sign-in and step-up in the Flutter app.
  - Depends on this plan, and on the domain-association files still pending for the mobile public-store launch.
  - Lifts the restrictions in R31 and R32.
- Hardware-only enrollment rule with verified attestation.
  - Depends on this plan's credential storage (KTD3 records attestation format and AAGUID).
  - Still to decide: online FIDO metadata versus an operator-supplied metadata file for air-gapped clusters.
- Running more than one backend replica.
  - Can proceed independently of this plan. Refresh sessions and OIDC flow state live in process memory today.
  - Shares a constraint: this plan keeps all new passkey and step-up state in Postgres (KTD3, KTD5).
- Local passkeys for LDAP and OIDC users.
  - Still to decide. Their identity provider is the natural owner of their credentials.

### Scope Boundaries

- Deferred: passkey sign-in on mobile, and a mobile password re-entry sheet for step-up.
- Deferred: the hardware-only enrollment rule (requires verified attestation).
- Deferred: making refresh sessions and OIDC state survive multiple backend replicas.
- Deferred: email alerts, which would need an email address on local accounts.
- Deferred: users changing their own password.
- Deferred: an admin-configurable step-up window length.
- Deferred: an always-prompt list of actions that re-verify even inside an open window.
- Not in scope: k8sCenter passkeys for LDAP or OIDC users, passkeys as a second factor after a password, and guarding every YAML or wizard write.
- Considered and not built: a per-device session list on the account page. Refresh sessions carry no device or IP data today, and R21's sign-out does not need it; revisit if users ask which sessions are active.
- Considered and not built: denying already-issued access tokens through a token denylist. KTD6's per-user session epoch closes the same gap for local users with one cached lookup; a denylist would only add value for LDAP and OIDC users, whom no requirement signs out.

- Considered and not built: refresh-token reuse detection that revokes a whole session family, and hashing `sid` in the grants table. Rotation already deletes the old refresh token, a grant is useless without a valid access token for the same `sid`, and neither is needed by a requirement; revisit if session theft is observed.
- Considered and not built: alerting every admin when `recover-admin` runs. The audit row records it; add an alert if operators ask for one.

#### Deferred to Follow-Up Work

- Mobile passkey sign-in (see How This Work Fits Together).
- Hardware-only enrollment rule (see How This Work Fits Together).

### Dependencies / Assumptions

- The operator serves k8sCenter on a stable hostname over HTTPS. Installs reached by IP address or plain HTTP stay on passwords (R1, R2).
- API scripts that sign in with a token receive "step-up required" on guarded actions and have no way to answer it in v1 (R28). This was accepted.
- The backend container has no shell, so the recovery command is part of the k8sCenter binary and runs through `kubectl exec` (R14, KTD13).

### Sources / Research

- Library: `github.com/go-webauthn/webauthn` v0.18.2, published 2026-09-19 (72 days before planning), requires Go 1.26+. New indirect modules `go-webauthn/x` v0.3.1, `google/go-tpm` v0.9.8, `tinylib/msgp` v1.6.4, `philhofer/fwd` v1.2.0; bumps `fxamacker/cbor/v2` 2.9.1→2.9.4 and `mapstructure/v2` 2.4.0→2.5.0. All were older than 7 days at planning time.
- Browser side: native `PublicKeyCredential.parseCreationOptionsFromJSON`, `parseRequestOptionsFromJSON` and `toJSON` (Baseline 2025); no npm dependency. `@simplewebauthn/browser` 14.0.0 (published 2026-09-02) was the alternative considered.
- WebAuthn Level 3, passkeys.dev and OWASP guidance on discoverable credentials, conditional mediation, the Signal API (Chromium/Edge 132+), sign-counter handling for synced passkeys, RP ID rules, and magic-link token handling; OIDC Core `prompt=login`, `max_age=0` and `auth_time`.
- AAGUID display names: FIDO Convenience Metadata Service (C-MDS, spec v1.0 PS 2025-05-21, `https://c-mds.fidoalliance.org/`), with a names-only snapshot of the deprecated community `passkey-authenticator-aaguids` list (commit `cd4f847a`, 2026-11-15) as fallback. The community list stops receiving submissions on 2026-11-01 and serves `{}` from 2027-01-06; it carries no licence.
- Current local auth: `backend/internal/auth/local.go`, `backend/internal/auth/provider.go`, `backend/internal/auth/session.go`, `backend/internal/auth/jwt.go`, `backend/internal/auth/oidcstate.go`, `backend/internal/store/users.go`, `backend/internal/store/migrations/000004_create_local_users.up.sql`.
- Token minting: `issueTokenPairAt` in `backend/internal/server/response.go` is the single minting point for login, refresh and OIDC.
- Routes: `backend/internal/server/routes.go` auth block, the admin-only `/users`, `/settings`, `/settings/auth` and `/clusters` groups; Secret reveal `GET /api/v1/resources/secrets/{namespace}/{name}/reveal/{key}` (`backend/internal/k8s/resources/secrets.go`); pod exec authenticates in-band in `backend/internal/server/ws_helpers.go` and `handle_ws_exec.go`.
- Notifications: `nc_notifications` has no recipient (`000007_create_notification_center.up.sql`); source CHECK last recreated in `000031_create_rubrik.up.sql`.
- Learnings: `docs/solutions/http-insecure-context-crypto.md`, `docs/solutions/postgres-test-harness-conventions.md`, `docs/solutions/backend-resilience-conventions.md`.
- Prior plans: `plans/step-12-oidc-ldap-auth.md`, `plans/feat-persistent-local-accounts.md`.

---

## Planning Contract

**Product Contract preservation:** changed: R19, R35, AE9 — the user deferred the hardware-only rule (R35 and AE9 removed; R19 keeps admin revoke); R23, R30 — the user added pod terminals to the guarded list; R21 — first enrollment signs out other sessions (user-approved in the plan scoping summary). Restructured, no scope change: R1 (localhost only when configured), R14 (one-time password when passkeys are unavailable, closing a lockout the brainstorm left open), R17 (mobile message), R29 (separate allowance, so step-up failures cannot lock sign-in). Added AE12, AE13. Product Contract Outstanding Questions resolved into KTD4, KTD7, KTD8, KTD9, KTD11 and KTD15.

### Key Technical Decisions

- KTD1. **`go-webauthn/webauthn` v0.18.2 on the server, native browser JSON helpers on the client.** The library covers ceremony verification and sign-count; the native `parse…FromJSON`/`toJSON` APIs avoid a frontend dependency. Attestation conveyance is `none` (the hardware-only rule is deferred). Passkey sign-in uses `BeginDiscoverableLogin`/`FinishPasskeyLogin`; step-up uses `BeginLogin`/`FinishLogin` scoped to the user.
- KTD2. **Availability is one config block, never derived from request headers.** `KUBECENTER_AUTH_PASSKEYS_RPID` and `KUBECENTER_AUTH_PASSKEYS_ORIGINS` (koanf `auth.passkeys.rpid`, `auth.passkeys.origins`). Passkeys are available when the RP ID is set; config validation fails startup when an origin is not `https://` (or `http://localhost[:port]`) or does not match the RP ID. The Helm chart exposes `auth.passkeys.rpID` and `auth.passkeys.origins`, and `_validate.tpl` fails a render with a non-HTTPS origin. `GET /auth/providers` adds `passkeysAvailable`. Governs R1, R2.
- KTD3. **All passkey state lives in Postgres.** Credentials, in-flight ceremonies (challenge session data, 5-minute TTL, consumed on finish), and enrollment links each get their own table. Each credential row stores its RP ID, AAGUID, backup-eligible and backup-state flags, transports, sign count, name, created-at and last-used-at. Nothing new joins the in-memory `SessionStore`/`OIDCStateStore` pattern.
- KTD4. **A passkey-only account has a NULL password.** `local_users.password_phc` becomes nullable. `LocalProvider.Authenticate` still burns the dummy Argon2id hash and returns `ErrInvalidCredentials` for a NULL password, so timing and errors do not reveal that the account is passkey-only (R5). Sign-in method is derived, never stored: passkeys present → passkey; NULL password and no passkeys → awaiting enrollment; otherwise password. An account never holds both: setting a password while passkeys are unavailable (R15, R14's one-time password) deletes that account's credentials in the same transaction, with an audit row, so re-enabling passkeys cannot leave a password beside them (R5).
- KTD5. **Step-up is a server-side grant keyed to the sign-in session.** Each refresh-session family gets a stable session id (`sid`) that survives token rotation and is carried as a JWT claim. A `step_up_grants` row (sid, user subject, method, expires_at) opens the window; the guard reads it on each guarded request; "end elevation" deletes it. The grant never rides the JWT, because a JWT claim cannot be revoked early (R26) and refresh re-mints tokens. Grants also end on logout, on a session-epoch bump for a local user (KTD6), and on user delete. An empty `sid` (a token minted before deploy) never matches a grant. Governs R25, R26.
- KTD6. **Per-user session epoch for local users.** `local_users.session_epoch BIGINT NOT NULL DEFAULT 0` is incremented, in the same transaction as the change, by first enrollment, passkey removal or revoke, link redemption on an existing account, and the recovery command. Access tokens and refresh sessions carry the epoch they were minted at (`ep` claim). Refresh and every token check reject an epoch below the current one, and reject a local-provider token whose user row no longer exists. A per-user cache with a 15-second TTL serves the check; writes in the server process invalidate it, and writes from another process (the recovery command) take effect within the TTL, which is accepted. When the actor is the user themselves, their own session is re-minted at the new epoch; its step-up grant still ends (KTD5). A counter avoids the one-second `iat` resolution and clock-skew problems of a timestamp cutoff. Governs R21, AE10. (session-settled: user-approved — chosen over cutting only refresh sessions and leaving access tokens valid up to 15 minutes: confirmed in the plan scoping summary.)
- KTD7. **Step-up error is HTTP 428 with `reason: "step_up_required"`.** `extra.methods` lists what the user can re-verify with (`passkey`, `password`, `oidc`) and `extra.windowSeconds`. 428 avoids the web and mobile clients' 401 (re-login) and 403 (permissions refetch) handling. Pod exec refuses with an error frame carrying the same reason. Governs R28.
- KTD8. **Step-up method is the user's strongest credential, chosen server-side.** Local user with passkeys → passkey only. Local user without passkeys → password. LDAP → password re-bound against the directory. OIDC → fresh IdP sign-in. The server rejects a weaker method than the user's strongest. Governs R24.
- KTD9. **OIDC step-up runs in a popup with a dedicated flow kind.** An authenticated start endpoint stores flow state (kind `step-up`, sid, subject, start time, provider) and returns an authorization URL with `prompt=login` and `max_age=0`. The existing callback branches on the flow kind and refuses a login state on the step-up path and the reverse. For step-up it verifies the ID token, requires `sub` to match and `auth_time` to be present and at or after the flow start (a missing `auth_time` is a rejection, since `prompt` and `max_age` are only requests to the IdP), writes the grant, and renders a page that closes itself. The start endpoint also sets a short-lived httpOnly, `Secure`, `SameSite=Lax` cookie holding a random binder whose hash is stored in the flow; the callback writes no grant unless that cookie matches, so a stolen-session holder cannot send the real user the authorization URL and collect the grant. The dialog keeps the popup's window handle only to detect a blocked or closed popup; it learns of success solely by polling `GET /auth/stepup`, never from a cross-window message. The callback never mints a session. If the popup is blocked, the same flow runs as a full redirect whose return path must be a single-slash relative path (no `//` or `/\` prefix). Governs R24, R27, AE6. (session-settled: user-approved — chosen over a full-page redirect only: the popup keeps what the user typed; confirmed in the plan scoping summary.)
- KTD10. **Step-up failures use their own per-user limiter.** Same allowance as sign-in (5 per minute), keyed `stepup:<subject>`, separate from `accountThrottle("login", …)`. Every step-up method, passkey included, uses that limiter. Passkey login and enrollment begin/finish get a dedicated per-IP limiter (30 per minute) so conditional UI does not drain the shared 5-per-minute auth bucket. Those public POSTs also require `X-Requested-With` and a JSON content type, which blocks cross-site login CSRF. A stolen-session holder can still exhaust the victim's step-up allowance, which is accepted; an admin can revoke the session. Governs R29, AE13. (session-settled: user-approved — chosen over sharing the sign-in bucket: a stolen session could otherwise lock the real user out; confirmed in the plan scoping summary.)
- KTD11. **Enrollment links: 256-bit random token, SHA-256 hash at rest, token in the URL fragment.** Links are `https://<host>/enroll#<token>`; the page sends `Referrer-Policy: no-referrer`. Begin validates without consuming; finish consumes the link and inserts the credential in one transaction (`UPDATE … WHERE used_at IS NULL AND superseded_at IS NULL AND expires_at > now() RETURNING`), so a cancelled ceremony does not burn the link and a double finish fails. Issuing a link supersedes earlier unused links for that account. TTL is 24 hours for admin-issued links and 1 hour for recovery-command links. Issuing a link does not revoke existing passkeys. The credential's owner comes from the link row, never the request. When redemption adds an account's first credential, the same transaction nulls its password (R5), exactly as self-service first enrollment does. The page strips the fragment with `history.replaceState` once read; request and audit logging never record the token; responses that carry a link are `Cache-Control: no-store`. Every invalid-link case (unknown, expired, used, superseded) returns the same error body. Governs R10–R12.
- KTD12. **In-app alerts reuse the notification centre with a recipient.** `nc_notifications` gains a nullable `target_user_id` and a `security` source. The feed shows a `security` row only to its target; external dispatch (Slack, webhook, email, push) is skipped for that source; each event sets a unique resource UID so the 15-minute dedup does not swallow repeats; the WebSocket payload is id-only, as for Rubrik. Governs R20.
- KTD13. **Recovery is a subcommand of the backend binary.** `kubectl exec deploy/<release>-backend -- /kubecenter recover-admin --username <name>` dispatches on `os.Args[1]` before `flag.Parse()`, loads config and Postgres only (no Kubernetes client, informers or server), refuses non-admin targets, and prints the link (passkeys available) or a one-time password (passkeys unavailable) to stdout. It bumps the session epoch and writes an audit row attributed to `system:recovery`, and prints a warning that the output is a credential. The one-time password stays valid until an admin resets it from the user page (admins can reset their own); there is no forced change, because self-service password change is deferred. Anyone with `pods/exec` on the backend pod can therefore take over an admin account; the docs state this. Logic lives in `internal/recovery` for testability. Governs R14.
- KTD14. **Require-passkeys policy issues an enroll-only session.** The policy is a `require_passkeys` column on `app_settings`. A local password sign-in under the policy issues a session whose JWT carries `scope: enroll`; the auth middleware allows only the passkey registration routes, `GET /auth/stepup`, `POST /auth/stepup/password`, `/auth/me`, refresh and logout for that scope, and WebSockets refuse it. The step-up routes are on the list because adding a passkey is guarded (R23), so an enroll-only user re-verifies with the password they just used before enrolling. Refresh re-checks the policy so long-lived sessions are downgraded. Mobile login under the policy gets 403 `reason: "passkey_enrollment_required"`. Turning the policy on requires passkeys to be available. Governs R17, AE5.
- KTD15. **Provider names resolve at display time from FIDO C-MDS, then an embedded snapshot.** Lookup order: the cached C-MDS copy, then an embedded names-only snapshot of the deprecated community list, then "Unknown provider". A missing or all-zero AAGUID skips the lookup. Names are never stored on the credential row, so later C-MDS updates show without a migration. C-MDS is plain JSON (about 5.4 MB, mostly icons) with no signature, behind a Cloudflare rate limit; integrity rests on HTTPS, which is enough because the name is display-only and the AAGUID is self-reported under `none` attestation. Only `no` and `friendlyNames["en-US"]` are kept: icons are never stored or rendered, since they are SVG `data:` URLs. Names are trimmed, stripped of control characters and capped at 128 runes. One replica refreshes per 24 hours through a Postgres lease, sending `localCopySerial`; 304 or a serial not above the cached one changes nothing; a failure retries after an hour and falls back to the snapshot meanwhile. `auth.passkeys.providerMetadataURL` defaults to the C-MDS URL, accepts an `https://` mirror, and disables fetching when empty. Governs R33, R34. (session-settled: user-directed — chosen over shipping the snapshot alone and adding C-MDS later; the planned signature check was dropped because C-MDS publishes no signature.)
- KTD16. **Sign-count is advisory for synced passkeys.** Every successful assertion writes back sign count, backup state, user-verified and last-used. A counter regression is audited as a clone warning; the assertion is rejected only when the credential is not backup-eligible.
- KTD17. **Last-passkey and last-admin guards are transactional.** Removing a passkey locks the owner's `local_users` row and refuses when it is the last credential (R8). Admin revoke-all is allowed (it is the recovery path) but refused for the last admin unless an enrollment link is issued in the same request.
- KTD18. **Existing e2e keeps password sign-in; passkey specs run in their own shard.** The default e2e backend leaves passkeys unavailable, so `admin/admin123` setup and login stay unchanged. A helper passes step-up with the admin password for specs that hit guarded actions. A new `passkeys` Playwright project runs on its own runner with `KUBECENTER_AUTH_PASSKEYS_RPID=localhost` and a fresh database, using Chromium's CDP virtual authenticator. (session-settled: user-approved — chosen over turning passkeys on for the whole e2e suite: existing specs keep `admin/admin123`; confirmed in the plan scoping summary.)
- KTD20. **One lock order and race-proof constraints for credential changes.** Every state-changing passkey, link and password store method locks the `local_users` row `FOR UPDATE` first, then touches `enrollment_links`, then `webauthn_credentials`. A partial unique index allows one active link per user (`used_at IS NULL AND superseded_at IS NULL`); issuing supersedes the old link in the same transaction. Last-admin decisions (delete, revoke-all) take a transaction-scoped advisory lock. Ceremony signatures are verified before the transaction opens; audit rows and alerts are written after commit, so an alert failure never rolls back a change. Governs R8, R11, R16, R19.
- KTD21. **One token validator for every path that accepts a JWT.** The bearer middleware, the Grafana proxy's cookie-or-bearer middleware and the WebSocket auth helper all call the same function, which applies the epoch (KTD6) and enroll-scope (KTD14) checks. Open exec and log WebSockets re-check the epoch every 30 seconds and close when it is stale. Governs R21, R17.
- KTD22. **Expired rows are purged.** A `recoverutil.Tick` loop deletes expired ceremonies and grants, and links used, superseded or expired more than 30 days ago. All three tables index `expires_at`, and expiry comparisons use database `now()`. Rate limits plus the purge bound unauthenticated ceremony rows; a hard cap on live ceremonies was considered and not built.
- KTD19. **Setup offers a passkey only when passkeys are available.** `/setup/init` accepts either a password (unchanged) or a completed registration ceremony; the UI shows the passkey path when `passkeysAvailable` is true. Governs R13.

### High-Level Technical Design

**Components.** New pieces and their dependencies.

```mermaid
flowchart TB
  subgraph Web[Frontend]
    Login[LoginForm + passkey button and autofill]
    Enroll[/enroll page/]
    Account[Account page]
    StepUp[StepUpDialog + elevated indicator]
    ApiTs[lib/api.ts 428 interceptor]
  end
  subgraph Backend
    Routes[Auth and passkey handlers]
    Guard[RequireStepUp middleware + exec check]
    PK[passkey service: go-webauthn wrapper]
    Cut[session epoch check]
    Notif[notifications: security source]
    Rec[recover-admin subcommand]
  end
  subgraph PG[Postgres]
    Creds[(webauthn_credentials)]
    Cer[(webauthn_ceremonies)]
    Links[(enrollment_links)]
    Grants[(step_up_grants)]
    Users[(local_users: nullable password, session_epoch)]
  end
  ApiTs --> StepUp
  Login --> Routes
  Enroll --> Routes
  Account --> Routes
  StepUp --> Routes
  Routes --> PK
  PK --> Creds
  PK --> Cer
  Routes --> Links
  Routes --> Notif
  Guard --> Grants
  Cut --> Users
  Rec --> Links
  Rec --> Users
```

**Passkey sign-in and enrollment-link redemption.**

```mermaid
sequenceDiagram
  participant B as Browser
  participant S as Backend
  participant D as Postgres
  B->>S: POST passkey/login/begin
  S->>D: store ceremony (challenge, 5 min)
  S-->>B: request options + ceremony id
  B->>B: navigator.credentials.get (button or autofill)
  B->>S: POST passkey/login/finish (assertion, ceremony id)
  S->>D: consume ceremony, load credential by id
  S->>S: verify signature, origin, RP ID, UV
  S->>D: update sign count, flags, last used
  S-->>B: access token + refresh cookie (issueTokenPairAt)
  Note over B,S: Link redemption: begin validates the token hash without consuming it. Finish consumes the link and inserts the credential in one transaction, then bumps the session epoch.
```

**Step-up.**

```mermaid
sequenceDiagram
  participant B as Browser
  participant S as Backend
  participant I as OIDC IdP
  B->>S: guarded request
  S-->>B: 428 step_up_required, methods
  B->>B: StepUpDialog (keeps page state)
  alt passkey
    B->>S: stepup/passkey begin, then finish
  else password (local or LDAP)
    B->>S: stepup/password
  else OIDC
    B->>S: stepup/oidc/start
    S-->>B: authorization URL (prompt=login, max_age=0)
    B->>I: popup sign-in
    I->>S: callback (flow kind step-up)
    S->>S: verify sub matches, auth_time >= start
    S-->>B: popup notifies opener and closes
  end
  S->>S: write step_up_grants (sid, expires in 10 min)
  B->>S: retry original request once
  S-->>B: 200
```

**Step-up method selection** (KTD8).

```mermaid
flowchart TB
  A[Guarded request without grant] --> P{Provider}
  P -->|local| L{Has passkeys?}
  L -->|yes| PK[passkey]
  L -->|no| PW[password]
  P -->|ldap| LP[password re-bind]
  P -->|oidc| O[fresh IdP sign-in]
```

**Mode combinations.**

| Passkeys available | Require-passkeys | Local user state | Password sign-in | Passkey sign-in | Step-up method |
|---|---|---|---|---|---|
| No | cannot be on | password | allowed | hidden | password |
| No | cannot be on | NULL password (stranded) | refused | hidden | none — admin reset or recovery command (R15, R14) |
| Yes | off | password | allowed | offered | password |
| Yes | on | password | enroll-only session (KTD14) | offered | password, enroll routes only |
| Yes | either | passkey | refused (R5) | allowed | passkey |
| Yes | either | awaiting enrollment | refused | not yet | none — enrollment link only |

### System-Wide Impact

- **Auth boundary:** every path that accepts a JWT (bearer middleware, the Grafana proxy cookie path, WebSocket auth) gains the session-epoch check for local users (KTD6) and the enroll-scope check (KTD14) through one validator (KTD21).
- **Token shape:** access tokens gain `sid`, `ep` and optional `scope` claims. Old tokens without `sid` stay valid until expiry; they cannot hold a grant, so a guarded action from one gets a 428 and the refresh that follows issues a `sid`.
- **Clients:** web `lib/api.ts` and mobile `dio_client.dart` both meet the new 428. Mobile shows the web-only message; web opens the dialog.
- **Notifications:** the feed query, unread count and mark-read paths learn the recipient rule. Default rules must not fan security rows out to external channels.
- **Operations:** a new chart value block, a new subcommand, and a migration that makes `password_phc` nullable. Once a NULL row exists, no pre-PR2 binary may run against the database; the down migration fills NULL rows with a locked sentinel hash that can never verify before restoring NOT NULL, and recovery is then an admin password reset or `recover-admin`.

### Risks & Mitigations

| Risk | Mitigation |
|---|---|
| Operator changes the hostname and strands passkey-only users | Credential rows keep their RP ID; startup logs and the admin user page warn when stored RP IDs differ from config (R3); the recovery command and admin reset cover the fallback |
| Step-up breaks existing e2e specs | KTD18 password step-up helper; PR1 updates the specs it touches before merging |
| A guard is missed on a guarded route | PR1 adds a route-walk test asserting the guard on every R23 route, next to the existing `routes_*_test.go` walks |
| Enumeration through passkey or password sign-in | Uniform 401 for unknown user, no passkey, bad assertion and NULL password (KTD4); discoverable login takes no username |
| Security alerts leak to Slack or webhooks | Source-level dispatch skip (KTD12) with a test that a default rule matching all sources does not dispatch a security row |
| Dependency drift past the cooldown during implementation | Pin exactly the versions in Sources; re-check publish dates before `go mod tidy` accepts any change |
| Guard bypass through unguarded writes: a YAML or wizard apply can mount a Secret into a pod the user then reads; pod logs, the Prometheus and Loki proxies and Secret create are also unguarded | Accepted residual risk: the user chose not to guard every write. Exec-like routes (exec and any ephemeral or debug container that runs commands) are inventoried in U2 and guarded |
| `pods/exec` on the backend pod equals admin takeover through `recover-admin` | Documented in U17 with an RBAC note; the command writes an audit row and a stdout warning |
| Rollback after PR2 with passkey-only accounts | Sentinel down migration (System-Wide Impact) and a PR2 rollout note |
| Migration numbers 000033–000037 collide with another open plan | Re-check `docs/plans` and `backend/internal/store/migrations` before each PR merges |

### Open Questions

**Deferred to Implementation**

- Exact admin-banner wording and placement for the hostname-change warning (R3), beyond the startup log.
- Whether the AAGUID list's licence requires a NOTICE entry; check when embedding it.
- How the e2e workflow allocates the extra `passkeys` runner relative to the four existing shards.

---

## Implementation Units

| U-ID | Title | Key files | Depends on |
|---|---|---|---|
| U1 | Session family identity | `backend/internal/auth/session.go`, `jwt.go`, `server/response.go` | — |
| U2 | Step-up grants and guard | `store/migrations/000033_*`, `store/step_up.go`, `server/middleware/stepup.go`, `routes.go`, `ws_helpers.go` | U1 |
| U3 | Password and LDAP re-verification | `server/handle_stepup.go` | U2 |
| U4 | OIDC re-verification | `auth/oidcstate.go`, `server/handle_auth.go`, `server/handle_stepup_oidc.go` | U2 |
| U5 | Web step-up experience | `frontend/lib/api.ts`, `frontend/src/islands/StepUpDialog.tsx`, `PodTerminal.tsx` | U3, U4 |
| U6 | Mobile message and e2e adaptation | `mobile/lib/features/resources/secret_screens.dart`, `e2e/helpers.ts` | U3 |
| U7 | Passkey configuration and availability | `config/config.go`, `helm/kubecenter/*`, `server/handle_auth.go` | U6 |
| U8 | Passkey storage | `store/migrations/000034_*`, `000035_*`, `store/passkeys.go`, `store/passkey_purge.go`, `auth/passkey_store.go` | U7 |
| U9 | Passkey service and session epoch | `auth/passkey/*`, `auth/local.go`, `middleware/auth.go`, `ws_helpers.go` | U8 |
| U11 | Per-user security alerts | `store/migrations/000036_*`, `notifications/*` | U8 |
| U10 | Passkey sign-in and passkey step-up | `server/handle_passkey_login.go`, `handle_stepup.go`, `routes.go` | U9 |
| U18 | Self-service passkey lifecycle | `server/handle_passkey_me.go`, `handle_users.go` | U10, U11 |
| U19 | Enrollment links, setup and admin onboarding | `server/handle_enroll.go`, `handle_setup.go`, `handle_users.go` | U18 |
| U12 | Recovery command | `internal/recovery/*`, `cmd/kubecenter/main.go` | U9 |
| U13 | Web passkey UI | `LoginForm.tsx`, `pages/enroll.astro`, `pages/account.astro`, `SetupWizard.tsx`, `lib/passkey.ts` | U19, U5 |
| U14 | Passkey e2e shard | `e2e/passkeys/*`, `e2e/playwright.config.ts`, `.github/workflows/e2e.yml` | U13 |
| U15 | Require-passkeys policy | `store/migrations/000037_*`, `store/settings.go`, `middleware/auth.go`, `handle_auth.go` | U14 |
| U16 | Admin passkey management | `handle_users.go`, `UserManager.tsx`, `AuthSettings.tsx`, `mobile/lib/auth/auth_repository.dart` | U15 |
| U17 | Documentation | `CLAUDE.md`, `README.md`, `migrations/NOTES.txt`, `docs/solutions/passkeys-and-step-up.md` | U16 |

### PR1: Step-up re-verification

Waits on: nothing.

### U1. Session family identity

**Goal:** Every sign-in session has a stable id that survives token rotation and reaches handlers.

**Requirements:** R25, R26 (KTD5)

**Dependencies:** none

**Files:**
- Modify: `backend/internal/auth/session.go`, `backend/internal/auth/jwt.go`, `backend/internal/auth/provider.go`, `backend/internal/server/response.go`, `backend/internal/server/handle_auth.go`, `backend/internal/server/handle_oidc_mobile.go`
- Test: `backend/internal/auth/session_test.go`, `backend/internal/auth/jwt_test.go`, `backend/internal/server/handle_auth_test.go`

**Approach:**
1. Add `SessionID` to `RefreshSession`; new sessions get a random id; `Rotate` copies it to the successor.
2. Add a `sid` claim to `TokenClaims`; `issueTokenPairAt` takes the session id; `UserFromClaims` surfaces it on `auth.User` (or a sibling context value) for middleware.
3. Thread it through login, refresh, OIDC web and mobile exchange.

**Patterns to follow:** `issueTokenPairAt` as the single minting point; existing `RefreshSession.CachedUser` copy-on-rotate.

**Test scenarios:**
- Login issues a token whose `sid` equals the stored session's id.
- Refresh rotates the token but keeps the same `sid`.
- Two separate logins for one user get different `sid`s.
- A token without `sid` (issued before deploy) still authenticates and yields an empty session id.

**Verification:** Every minted access token carries a `sid` matching its refresh session.

### U2. Step-up grants and guard

**Goal:** Guarded routes refuse with 428 unless the caller's session holds an unexpired grant.

**Requirements:** R23, R25, R26, R28, R30, R22; AE7, AE12 (KTD5, KTD7)

**Dependencies:** U1

**Files:**
- Create: `backend/internal/store/migrations/000033_create_step_up_grants.up.sql`, `.down.sql`, `backend/internal/store/step_up.go`, `backend/internal/server/middleware/stepup.go`, `backend/internal/server/handle_stepup.go` (status and end endpoints)
- Modify: `backend/internal/server/routes.go`, `backend/internal/server/ws_helpers.go`, `backend/internal/server/handle_ws_exec.go`, `backend/internal/audit/logger.go`, `backend/pkg/api` (error helper with `Reason`/`Extra`)
- Test: `backend/internal/store/step_up_test.go`, `backend/internal/server/middleware/stepup_test.go`, `backend/internal/server/routes_stepup_test.go`, `backend/internal/server/handle_ws_exec_test.go`

**Approach:**
1. Table keyed by `sid` with subject, method, granted_at, expires_at; store offers grant, active, revoke, and revoke-by-subject. An expired row is treated as absent.
2. `RequireStepUp` middleware: read the caller's `sid`, check for an active grant, otherwise write 428 per KTD7 with the user's methods (KTD8) and audit `ResultDenied`.
3. Mount it on the R23 routes that exist today: Secret reveal, `POST/DELETE /users`, `PUT /users/{id}/password`, `PUT /settings`, `POST/DELETE /clusters`. No role-change route exists today; any later one joins the list. Passkey and policy routes add it when PR2 and PR3 create them.
4. Exec: check the grant in the WebSocket auth path before upgrade and refuse with an error frame carrying `step_up_required`. Inventory every route that runs commands in a pod (exec, ephemeral or debug containers) and guard each one found.
5. `GET /auth/stepup` returns window state and methods; `DELETE /auth/stepup` ends the window; logout deletes the session's grant. A grant row's `sid` is never empty, and an empty caller `sid` never matches.

**Patterns to follow:** `RequireAdmin` shape; `writeJSON` with `api.APIError.Reason` (precedent `cluster_pin_mismatch`); `routes_preferences_test.go` route walk; `refuse(...)` frames in `handle_ws_exec.go`.

**Test scenarios:**
- Secret reveal without a grant returns 428 with `reason` `step_up_required` and the methods list, and writes a denied audit row.
- Secret reveal with an active grant succeeds; with an expired grant returns 428.
- Covers AE7. After `DELETE /auth/stepup`, the next guarded call returns 428.
- A grant for session A does not satisfy a request from session B of the same user.
- A token without `sid` gets 428 even when the user holds a grant on another session.
- After logout, the session's grant row is gone.
- Covers AE12. Exec on a remote cluster without a grant is refused with the `step_up_required` frame and no upstream connection is opened.
- Route walk: every route on the R23 list that exists in PR1 carries `RequireStepUp`.
- Store tests against the Postgres harness: grant, overwrite, expiry, revoke-by-subject, scoped by a test-controlled subject.

**Verification:** Guarded routes and exec are refused without a grant and allowed with one.

### U3. Password and LDAP re-verification

**Goal:** Local password users and LDAP users can open a window by re-entering their password.

**Requirements:** R24, R25, R29, R22; AE13 (KTD8, KTD10)

**Dependencies:** U2

**Files:**
- Modify: `backend/internal/server/handle_stepup.go`, `backend/internal/server/routes.go`, `backend/internal/server/middleware/ratelimit.go`
- Test: `backend/internal/server/handle_stepup_test.go`

**Approach:**
1. `POST /auth/stepup/password` takes only a password; the username and provider come from the authenticated user, never the body.
2. Local: verify with `LocalProvider.Authenticate`. LDAP: re-bind through the LDAP provider. OIDC callers get 400 pointing to the OIDC method.
3. Enforce KTD10's per-user limiter before verifying; on success write the grant and audit success.
4. Reject the password method for a local user who has passkeys (enforced once PR2 adds passkeys; PR1 has none to check).

**Patterns to follow:** `handleLogin` uniform failure; `accountThrottle` and `RateLimitByUser`.

**Test scenarios:**
- Correct local password opens a grant for the caller's `sid` with method `password`.
- Wrong password returns 401, audits failure, opens no grant.
- LDAP user re-binds successfully against a fake directory and gets a grant.
- An OIDC user calling the password method gets 400.
- Covers AE13. Six failures in a minute return 429 from the step-up limiter, and a password login for the same user still succeeds.
- A body carrying a different username is ignored.

**Verification:** A guarded action succeeds after password re-verification, and limiter exhaustion does not affect sign-in.

### U4. OIDC re-verification

**Goal:** OIDC users re-verify with a forced fresh IdP sign-in without losing their page.

**Requirements:** R24, R27; AE6 (KTD9)

**Dependencies:** U2

**Files:**
- Modify: `backend/internal/auth/oidcstate.go`, `backend/internal/auth/oidc.go`, `backend/internal/server/handle_auth.go` (callback branch), `backend/internal/server/routes.go`
- Create: `backend/internal/server/handle_stepup_oidc.go`
- Test: `backend/internal/server/handle_stepup_oidc_test.go`, `backend/internal/auth/oidc_test.go`

**Approach:**
1. Add a flow kind and step-up fields (sid, subject, started_at, return path) to `OIDCFlowState`.
2. `POST /auth/stepup/oidc/start` (authenticated) stores the flow and returns the authorization URL with `prompt=login` and `max_age=0`.
3. The callback, on a step-up flow, applies KTD9's checks, writes the grant, and renders a minimal page that closes itself; when it was a full redirect, it sends the browser to the stored return path.
4. No session is minted on this path.

**Patterns to follow:** existing state/nonce/PKCE handling in `handleOIDCLogin`/`handleOIDCCallback`; `oidc_testhelpers.go` fake provider.

**Test scenarios:**
- Start returns a URL containing `prompt=login` and `max_age=0` and stores a step-up flow for the caller's `sid`.
- Callback with matching `sub` and fresh `auth_time` writes a grant and issues no refresh cookie.
- Callback with a different `sub` is rejected and audited; no grant.
- Callback with `auth_time` before the flow start (silent SSO) is rejected.
- Callback with no `auth_time` claim is rejected.
- Callback without the binder cookie, or with another browser's binder, writes no grant.
- A login-flow state presented to the step-up branch is rejected, and a step-up state presented to the login branch is rejected.
- Return paths `https://evil.example`, `//evil.example` and `/\evil.example` are replaced with `/`.
- State reuse after completion is rejected.

**Verification:** An OIDC user's guarded action succeeds after a popup re-sign-in, and a mismatched or stale IdP session cannot open a window.

### U5. Web step-up experience

**Goal:** Any guarded web action prompts in place, retries once, and shows the elevated indicator.

**Requirements:** R26, R27, R28; F4, AE6, AE7, AE12

**Dependencies:** U3, U4

**Files:**
- Modify: `frontend/lib/api.ts`, `frontend/src/islands/PodTerminal.tsx`, `frontend/src/layouts/ChromeLayout.astro`
- Create: `frontend/src/islands/StepUpDialog.tsx`, `frontend/src/islands/ElevatedIndicator.tsx`, `frontend/lib/step-up.ts`
- Test: `frontend/lib/api_test.ts`, `frontend/src/islands/StepUpDialog_test.tsx`, `frontend/src/islands/ElevatedIndicator_test.tsx`, `frontend/src/islands/PodTerminal_test.tsx`

**Approach:**
1. In `api.ts`, on 428 with `reason === "step_up_required"`, await a shared step-up promise (one dialog for concurrent calls), then retry the request once.
2. `StepUpDialog` renders the server's method: password field, OIDC popup button (per KTD9: keep the window handle to detect a blocked or closed popup, show a waiting state with cancel and "open sign-in again", and treat only `GET /auth/stepup` polling as success), or (after PR2) passkey button; shows inline errors and 429 messaging; cancel rejects the original call with a typed error.
3. `ElevatedIndicator` polls `GET /auth/stepup` on mount and after a grant, shows time remaining and an end control.
4. `PodTerminal` maps the `step_up_required` frame to the dialog and reconnects after a grant.
5. Keep every render free of browser checks per the render guard; open the popup only in a click handler.

**Patterns to follow:** the 401 retry block in `api.ts`; `ConfirmDialog.tsx` focus and Escape handling; `AlertBanner` mount in `ChromeLayout.astro`.

**Test scenarios:**
- A 428 response opens the dialog; after success the original request is retried once and resolves.
- Two concurrent 428s open one dialog and both retry after it.
- The OIDC method completes only when the status poll reports a grant; a `message` event from any window has no effect.
- A blocked popup switches to the full-redirect path; a popup the user closes shows "open sign-in again" and cancel.
- Covers AE6. An OIDC user's pending delete-user confirmation is still mounted after the popup step-up and completes.
- Cancel rejects the original call and does not retry.
- A 428 without `step_up_required` is not intercepted.
- Indicator shows remaining time and calls `DELETE /auth/stepup` on end.
- Terminal receiving the `step_up_required` frame opens the dialog and reconnects after a grant.

**Verification:** Revealing a Secret or opening a terminal without a window prompts, then completes without a page reload; `bun run check` passes.

### U6. Mobile message and e2e adaptation

**Goal:** Mobile shows "do this on the web" for guarded actions, and existing e2e specs pass with step-up in place.

**Requirements:** R32; AE8 (KTD18)

**Dependencies:** U3

**Files:**
- Modify: `mobile/lib/features/resources/secret_screens.dart`, `mobile/lib/api/dio_client.dart` (confirm 428 passes through untouched), `e2e/helpers.ts`, `e2e/fixtures/auth.setup.ts`, specs that reveal Secrets, open terminals or manage users and settings
- Test: `mobile/test/features/resources/secret_screens_test.dart`, `mobile/test/api/dio_client_test.dart`

**Approach:**
1. In `_revealKey`, branch on `e.reason == 'step_up_required'` to show the web-only message.
2. Add `stepUpWithPassword(page)` to `e2e/helpers.ts` calling `POST /auth/stepup/password` with the admin password; call it in specs before guarded actions.

**Patterns to follow:** reason matching in `mobile/lib/features/eso/force_sync_controller.dart`; existing e2e helper style.

**Test scenarios:**
- Covers AE8. A 428 `step_up_required` on reveal shows "do this on the web", not "Reveal failed".
- The Dio interceptor does not refresh or re-login on 428.
- Existing Secret-reveal and user-management e2e specs pass with the helper.

**Verification:** Mobile tests and the full existing e2e suite pass.

### PR2: Passkey core

Waits on: PR1, merge order only. Separate PR because `main` requires a human approving review, and step-up plus passkeys in one diff is too large to review well.

### U7. Passkey configuration and availability

**Goal:** Operators enable passkeys with one config block; the app reports availability and fails fast on bad values.

**Requirements:** R1, R2, R3 (KTD2)

**Dependencies:** U6

**Files:**
- Modify: `backend/internal/config/config.go`, `backend/internal/config/config_test.go`, `backend/internal/server/handle_auth.go` (`handleAuthProviders`), `helm/kubecenter/values.yaml`, `helm/kubecenter/values.schema.json`, `helm/kubecenter/templates/configmap-app.yaml`, `helm/kubecenter/templates/_validate.tpl`, `frontend/server/headers.ts`
- Test: `backend/internal/config/config_test.go`, `backend/internal/server/handle_auth_test.go`, `frontend/server/headers_test.ts`

**Approach:**
1. `AuthConfig.Passkeys{RPID, Origins, DisplayName}`; `validate()` rejects non-HTTPS origins except `http://localhost`, origins whose host does not equal or end with the RP ID, and an IP-address RP ID.
2. `passkeysAvailable` on `GET /auth/providers`.
3. Helm values with a comment that changing `rpID` invalidates every passkey (R3); `_validate.tpl` fails on a non-HTTPS origin.
4. `headers.ts` sends `Referrer-Policy: no-referrer` for `/enroll`.

**Patterns to follow:** `KUBECENTER_AUTH_JWTSECRET` mapping; LDAP plaintext gate in `validate()`; P2-8 guard in `_validate.tpl`.

**Test scenarios:**
- RP ID `k8s.example.com` with origin `https://k8s.example.com` validates.
- Origin `http://k8s.example.com` fails startup with a clear message.
- RP ID `192.168.1.10` fails.
- RP ID `localhost` with `http://localhost:5173` validates.
- Unset RP ID → `passkeysAvailable: false`.
- `helm template` with an `http://` origin fails; with HTTPS renders the env vars.

**Verification:** `make helm-lint` and config tests pass; providers endpoint reports availability.

### U8. Passkey storage

**Goal:** Postgres holds credentials, ceremonies, enrollment links, nullable passwords and the session epoch, with race-proof transitions and expiry cleanup.

**Requirements:** R5, R8, R10, R11, R15, R16, R21, R33, R34 (KTD3, KTD4, KTD6, KTD11, KTD20, KTD22)

**Dependencies:** U7

**Files:**
- Create: `backend/internal/store/migrations/000034_local_users_passkey_columns.up.sql`, `.down.sql`, `backend/internal/store/migrations/000035_create_passkey_tables.up.sql`, `.down.sql`, `backend/internal/store/passkeys.go`, `backend/internal/store/enrollment_links.go`, `backend/internal/store/passkey_purge.go`, `backend/internal/auth/passkey_store.go` (interfaces)
- Modify: `backend/internal/store/users.go`, `backend/internal/store/step_up.go`, `backend/internal/auth/local.go` (`UserRecord` nullable password), `backend/internal/auth/memory_store.go`, `backend/internal/store/migrations/NOTES.txt`
- Test: `backend/internal/store/passkeys_test.go`, `backend/internal/store/enrollment_links_test.go`, `backend/internal/store/users_test.go`, `backend/internal/store/passkey_purge_test.go`, `backend/internal/store/migrate_passkeys_test.go`

**Approach:**
1. `000034`: `password_phc` nullable and `session_epoch BIGINT NOT NULL DEFAULT 0`. Its down migration writes a locked sentinel hash into NULL rows (one `LocalProvider.Authenticate` can never verify) before restoring NOT NULL, and `NOTES.txt` records that no pre-PR2 binary may run once a NULL row exists.
2. `000035`: `webauthn_credentials` (unique credential id, user FK ON DELETE CASCADE), `webauthn_ceremonies` (user FK nullable, ON DELETE CASCADE), `enrollment_links` (token hash PK, user FK ON DELETE CASCADE, purpose, `issued_by` plain TEXT because an admin can be OIDC, partial unique index on one active link per user). Each table indexes `expires_at` where it has one.
3. A separate `PasskeyStore` interface in `auth` (implemented in `store`) so `UserStore` implementers change only for the nullable field.
4. Store methods follow KTD20's lock order and do their checks in SQL: consume ceremony; consume link plus insert credential with the owner taken from the link row and the link's purpose checked; delete credential unless last; issue link superseding any unused one (expired included); set password, which deletes credentials when called for the passkeys-unavailable path (KTD4); bump epoch with `RETURNING`.
5. User delete also deletes the user's step-up grants in the same transaction.
6. `passkey_purge.go` implements KTD22, started from `main.go` under `recoverutil.Tick`.

**Patterns to follow:** `000031_create_rubrik.up.sql` header, comments and down-migration pre-checks; `store/preferences.go` sentinel errors and `pgUniqueViolation`; harness rules in `testdb_test.go` (every uniqueness constraint includes a test-controlled column: credential id and token hash derived from `testOwnerID(t)`).

**Test scenarios:**
- Insert and list credentials for a user; credential id uniqueness enforced.
- Consuming a ceremony twice: second returns not-found.
- Expired ceremony cannot be consumed.
- Covers AE3. Issuing link B supersedes link A; consuming A fails, B succeeds.
- Two concurrent link issues for one user leave exactly one active link.
- Two concurrent finishes on one link insert exactly one credential.
- A link issued for user A always yields a credential owned by A.
- Consuming a link and inserting the credential is atomic: an insert failure leaves the link unused.
- Covers AE2. Deleting the last credential returns the last-credential error; with two, delete succeeds.
- Concurrent last-credential deletes: exactly one succeeds.
- A password reset racing a first enrollment ends with either a password or passkeys, never both.
- Setting a password on the passkeys-unavailable path removes the user's credentials.
- Epoch bump returns the incremented value.
- Deleting a local user removes credentials, links, ceremonies and step-up grants.
- Purge removes only expired or long-used rows owned by the test.
- Migration: apply up, insert a NULL-password user, run down; the row holds the sentinel and cannot sign in.

**Verification:** Store tests pass against `KUBECENTER_TEST_DATABASE_URL`; both migrations round-trip.

### U9. Passkey service and session epoch

**Goal:** One service verifies registration, sign-in and step-up ceremonies; sessions from an older epoch stop working on every path.

**Requirements:** R5, R7, R21, R33, R34; AE1, AE10 (KTD1, KTD4, KTD6, KTD15, KTD16, KTD21)

**Dependencies:** U8

**Files:**
- Create: `backend/internal/auth/passkey/service.go`, `backend/internal/auth/passkey/service_fuzz_test.go`
- Modify: `backend/go.mod`, `backend/go.sum`, `backend/internal/auth/local.go`, `backend/internal/auth/jwt.go` (`ep` claim), `backend/internal/auth/session.go`, `backend/internal/server/middleware/auth.go` (shared validator, `AuthCookieOrBearer`), `backend/internal/server/handle_auth.go` (refresh epoch check), `backend/internal/server/ws_helpers.go`, `backend/internal/server/handle_ws_exec.go`, `.github/workflows/fuzz.yml`
- Test: `backend/internal/auth/passkey/service_test.go`, `backend/internal/auth/local_test.go`, `backend/internal/server/middleware/auth_test.go`

**Approach:**
1. Service wraps `webauthn.WebAuthn` built from KTD2 config: begin/finish registration (resident key required, user verification required, exclusions from existing credentials, random user handle), discoverable login, user-scoped login for step-up. Ceremony session data persists through U8.
2. After each assertion, write back counters and flags per KTD16.
3. Provider names are U9b's (KTD15).
4. `Authenticate` NULL-password branch per KTD4.
5. Epoch check per KTD6 through KTD21's single validator, used by the bearer middleware, the Grafana proxy cookie path, WebSocket auth and refresh; long-lived exec and log WebSockets re-check every 30 seconds.
6. At startup, log a warning when stored credentials carry an RP ID other than the configured one, or when passkeys are unavailable while passkey-only accounts exist (R3); expose the same condition for U16's banner.
7. Fuzz target over the assertion/attestation JSON parse seam with a `fuzz.yml` row.

**Execution note:** Pin `go-webauthn/webauthn` v0.18.2 and re-check every module `go mod tidy` adds against the 7-day rule before accepting it.

**Patterns to follow:** dummy-hash path in `LocalProvider.Authenticate`; fuzz conventions in `docs/solutions/backend-resilience-conventions.md`.

**Test scenarios:**
- Registration with a software authenticator stores the credential with backup flags and AAGUID.
- Discoverable login returns the owning user for a valid assertion.
- An assertion for origin `https://evil.example` is rejected.
- A counter regression on a non-backup-eligible credential is rejected and audited; on a synced credential it is accepted with a clone warning.
- Covers AE1. NULL-password user signing in with any password gets `ErrInvalidCredentials`, and timing matches the unknown-user path within the existing tolerance.
- Covers AE10. An access token minted at an older epoch is rejected with 401 within the cache TTL; a refresh with an older-epoch session is rejected.
- A stale-epoch token presented as the Grafana proxy cookie is rejected.
- An open exec WebSocket closes within 30 seconds of an epoch bump.
- A local-provider token for a deleted user is rejected.
- A token re-minted for the acting user at the new epoch keeps working.
- Fuzz: malformed client data never panics and never echoes key material.

**Verification:** Ceremonies verify end to end in tests, and epoch bumps end older sessions on every path.

### U9b. Passkey provider names from FIDO C-MDS

**Goal:** Each passkey's provider name comes from FIDO's Convenience Metadata Service, kept fresh without a release, with an offline fallback.

**Requirements:** R33 (KTD15)

**Dependencies:** U8, U9

**Files:**
- Create: `backend/internal/store/migrations/000036_create_passkey_provider_metadata.{up,down}.sql`, `backend/internal/store/passkey_metadata.go`, `backend/internal/auth/passkey/providers.go`, `backend/internal/auth/passkey/aaguid_snapshot.json`, `backend/internal/auth/passkey/provider_refresh.go`, `backend/internal/auth/passkey/providers_fuzz_test.go`
- Modify: `backend/internal/store/migrations/NOTES.txt`, `backend/internal/config/config.go`, `backend/cmd/kubecenter/main.go`, `helm/kubecenter/values.yaml`, `helm/kubecenter/values.schema.json`, `helm/kubecenter/templates/configmap-app.yaml`, `helm/kubecenter/templates/networkpolicy.yaml`, `.github/workflows/fuzz.yml`, `CHANGELOG.md`
- Test: `backend/internal/store/passkey_metadata_test.go`, `backend/internal/auth/passkey/providers_test.go`, `backend/internal/auth/passkey/provider_refresh_test.go`, `backend/internal/config/config_test.go`

**Approach:**
1. Migration 000036: one singleton row (`id = 1`) holding `serial`, `names JSONB` (AAGUID → name), `fetched_at`, `next_attempt_at`, `last_error`. Replacing the whole map in one row keeps readers consistent.
2. Store: claim a refresh lease (`UPDATE … SET next_attempt_at = now() + 1 hour WHERE next_attempt_at <= now() RETURNING serial`), so one replica fetches; save names with serial and `next_attempt_at = now() + 24 hours`, only when the serial is greater than the stored one; record a not-modified or failed attempt; load serial and names.
3. `ParseConvenienceMetadata` stream-decodes the body (capped at 32 MB), keeping `no` and each lower-case AAGUID key's `friendlyNames["en-US"]`; invalid keys, empty names and the zero AAGUID are skipped. The resolver holds the C-MDS map behind an atomic pointer over the embedded snapshot.
4. Refresher: every replica ticks every 10 minutes under `recoverutil.Tick`; it reloads the map when the stored serial changes, and fetches only when it holds the lease. `GET <url>?localCopySerial=<serial>` with a 60-second timeout; 200 parses and saves, 304 records not modified, 429 or any other failure records the error and keeps the hour backoff. A failure logs a warning once per state change, not every tick.
5. Config `auth.passkeys.providerMetadataURL`: default `https://c-mds.fidoalliance.org/`, must be `https://`, empty disables fetching. Helm exposes it; the backend NetworkPolicy, which blocks internet egress when `apiCIDRs` is set, gains an opt-in rule for it.
6. Fuzz `ParseConvenienceMetadata` (never panics, never returns a name with a control character or over the cap).

**Test scenarios:**
- A C-MDS name wins over the snapshot for the same AAGUID; a snapshot-only AAGUID resolves from the snapshot; an unknown or all-zero AAGUID gives "Unknown provider".
- Only one of two concurrent claims gets the lease; a save with a serial not above the stored one changes nothing.
- 304, 429, a 5xx, a timeout and an oversized body each leave the previous names in place and set the retry time.
- `localCopySerial` carries the stored serial.
- A name with control characters or over 128 runes is cleaned or capped; icon fields are never kept.
- Config rejects an `http://` metadata URL and accepts an empty one.

**Verification:** A fresh replica shows snapshot names at once and C-MDS names after its first successful refresh; with egress blocked it keeps the snapshot and logs one warning.

### U11. Per-user security alerts

**Goal:** The affected user sees in-app alerts for passkey events; no external channel receives them.

**Requirements:** R20 (KTD12)

**Dependencies:** U8

**Files:**
- Create: `backend/internal/store/migrations/000036_notification_target_user.up.sql`, `.down.sql`
- Modify: `backend/internal/notifications/types.go`, `backend/internal/notifications/store.go`, `backend/internal/notifications/service.go`, `backend/internal/notifications/handler.go`, `backend/internal/store/migrations/NOTES.txt`
- Test: `backend/internal/notifications/store_test.go`, `backend/internal/notifications/service_test.go`, `backend/internal/notifications/handler_test.go`

**Approach:**
1. Migration adds `target_user_id` (FK to `local_users`, ON DELETE CASCADE) and recreates the source CHECK with `security`; extend `Source.Valid()`. The down migration deletes `security` rows before restoring the old CHECK, as `000031` does for its source.
2. Feed, unread count and mark-read admit a security row only for its target; skip external dispatch for the source; unique resource UID per event.
3. Expose one `EmitSecurityAlert(userID, event)` helper. U18, U19 and U16 call it after their transactions commit (KTD20).

**Patterns to follow:** Rubrik source addition in `000031` and `service.go` id-only payload; audit-source dispatch short-circuit.

**Test scenarios:**
- A security notification for user A appears in A's feed and unread count, not in B's or an admin's.
- A notification rule matching all sources does not dispatch a security row to a webhook.
- Two identical events within 15 minutes produce two rows.
- Deleting user A removes A's security notifications.

**Verification:** Alerts reach only their target in tests; external channels stay silent.

### U10. Passkey sign-in and passkey step-up

**Goal:** Users sign in with a passkey and re-verify with one; these paths change no account state beyond counters.

**Requirements:** R4, R5, R7, R22, R24; F4 (KTD8, KTD10)

**Dependencies:** U9

**Files:**
- Create: `backend/internal/server/handle_passkey_login.go`
- Modify: `backend/internal/server/routes.go`, `backend/internal/server/handle_stepup.go`, `backend/internal/audit/logger.go`, `backend/internal/server/authz_fuzz_test.go`
- Test: `backend/internal/server/handle_passkey_login_test.go`, `backend/internal/server/handle_stepup_test.go`, `backend/internal/server/routes_passkey_test.go`

**Approach:**
1. Public, with KTD10's limiter and header requirements: `POST /auth/passkey/login/begin|finish`, minting through `issueTokenPairAt` at the user's current epoch.
2. Authenticated: `GET /auth/me/passkeys`; `POST /auth/stepup/passkey/begin|finish` using the step-up limiter.
3. The password step-up method now refuses users who have passkeys (KTD8).
4. Audit passkey sign-in and step-up; every unauthenticated failure returns the same 401 body (timing is not required to match across finish failures).

**Patterns to follow:** `handleLogin` response shape; `issueTokenPairAt`; `authz_fuzz_test.go` protected-path list.

**Test scenarios:**
- Passkey login finish issues tokens and a refresh cookie, and audits success.
- Unknown credential, wrong origin and replayed ceremony all return the same 401 body.
- A form-encoded or header-less POST to login begin is refused.
- Passkey step-up opens a grant for the caller's `sid`; failures count against the step-up limiter.
- Password step-up for a user with passkeys returns 400 naming the passkey method.
- Route walk: public passkey routes carry the passkey limiter and header checks; `GET /auth/me/passkeys` requires auth.

**Verification:** Passkey sign-in and passkey step-up work over HTTP in handler tests.

### U18. Self-service passkey lifecycle

**Goal:** Users add, rename and remove their own passkeys, and first enrollment retires the password.

**Requirements:** R5, R8, R16, R20, R21, R22, R23; F3; AE2 (KTD6, KTD17, KTD20)

**Dependencies:** U10, U11

**Files:**
- Create: `backend/internal/server/handle_passkey_me.go`
- Modify: `backend/internal/server/routes.go`, `backend/internal/server/handle_users.go` (R16 refusal), `backend/internal/audit/logger.go`
- Test: `backend/internal/server/handle_passkey_me_test.go`, `backend/internal/server/handle_users_test.go`

**Approach:**
1. `POST /auth/me/passkeys/begin|finish` and `DELETE /auth/me/passkeys/{id}` behind `RequireStepUp`; `PATCH /auth/me/passkeys/{id}` for rename.
2. First enrollment by a password user nulls the password and bumps the epoch in one transaction, then re-mints the caller's session (KTD6).
3. Removal bumps the epoch.
4. `PUT /users/{id}/password` refuses accounts with passkeys while passkeys are available (R16).
5. Alerts and audit after commit.

**Patterns to follow:** `handleDeleteUser` 409 sentinel mapping; `issueTokenPairAt` for the re-mint.

**Test scenarios:**
- Covers AE2. `DELETE /auth/me/passkeys/{id}` on the last passkey returns 409.
- Adding a passkey without a grant returns 428.
- First enrollment for a password user nulls the password; the old password no longer signs in; the user's other session ends; the caller's session continues; the user gets an alert.
- Removing a passkey ends the user's other sessions and alerts the owner.
- `PUT /users/{id}/password` for an account with passkeys returns 409 while passkeys are available.
- An alert-emit failure does not roll back the removal.
- Covers AE11. With passkeys unavailable, `PUT /users/{id}/password` on a passwordless user succeeds, deletes the user's stored credentials, and the user signs in with the new password.

**Verification:** Flow F3 works over HTTP in handler tests.

### U19. Enrollment links, setup and admin onboarding

**Goal:** Admins onboard users and recover lost passkeys with links; setup can start with a passkey.

**Requirements:** R10–R13, R20, R21, R22, R23; F1, F2, F5; AE3 (KTD11, KTD19, KTD20)

**Dependencies:** U18

**Files:**
- Create: `backend/internal/server/handle_enroll.go`
- Modify: `backend/internal/server/routes.go`, `backend/internal/server/handle_setup.go`, `backend/internal/server/handle_users.go`
- Test: `backend/internal/server/handle_enroll_test.go`, `backend/internal/server/handle_setup_test.go`, `backend/internal/server/handle_users_test.go`

**Approach:**
1. Public, with KTD10's limiter and header requirements: `POST /auth/enroll/begin|finish` with the token in the body.
2. Admin, behind `RequireStepUp`: `POST /users` without a password when passkeys are available returns a link; `POST /users/{id}/enrollment-link`. Responses carrying a link are `no-store`, and the link never enters audit detail.
3. Link redemption on an existing account bumps the epoch and alerts the owner; when it adds the first credential it also nulls the password and sends the "password turned off" alert (KTD11). Setup with a passkey creates the admin with no password.
4. Setup accepts a completed registration as the alternative to a password (KTD19).

**Patterns to follow:** `handleSetupInit` setup-token gate; `handleCreateUser` validation.

**Test scenarios:**
- Covers AE3. Enrollment finish with a superseded token fails; with the current token succeeds and signs the user in.
- Unknown, expired, used and superseded tokens return byte-identical error bodies from begin and finish.
- Enrollment begin twice then finish once succeeds; finish twice fails the second time.
- Redeeming a recovery link ends the user's other sessions and alerts them.
- Redeeming a link for a user still on a password leaves that password failing sign-in.
- `POST /users` without a password while passkeys are unavailable returns 400.
- The link response carries `Cache-Control: no-store`, and the audit row for link issue contains no token.
- Setup with a registration creates an admin with a passkey and no password; setup with a password still works.

**Verification:** Flows F1, F2 and F5 work over HTTP in handler tests.

### U12. Recovery command

**Goal:** An operator recovers a locked-out admin through `kubectl exec` without a shell.

**Requirements:** R14, R15, R21, R22; F6 (KTD13)

**Dependencies:** U9

**Files:**
- Create: `backend/internal/recovery/recovery.go`, `backend/internal/recovery/recovery_test.go`
- Modify: `backend/cmd/kubecenter/main.go`

**Approach:**
1. `main` checks `os.Args[1] == "recover-admin"` before `flag.Parse()` and calls `recovery.Run`.
2. `Run` loads config, opens the store, refuses unknown users and non-admins, then issues a recovery link (1-hour TTL) when passkeys are available or sets a random one-time password when not (deleting the account's credentials per KTD4); bumps the epoch; audits as `system:recovery`; prints the result with a credential warning to stdout and nothing secret to logs.

**Patterns to follow:** `config.Load`, `appstore.New`; Postgres test harness.

**Test scenarios:**
- Passkeys available: admin target gets a valid link; earlier links are superseded; epoch bumped; audit row written.
- Passkeys unavailable: admin target gets a working one-time password, the account's stored passkeys are deleted, and the account can sign in with the password.
- The output includes the credential warning, and nothing secret reaches the log.
- Non-admin target is refused with a non-zero exit and no change.
- Unknown username is refused.
- The command does not construct a Kubernetes client.

**Verification:** `recover-admin` restores access in harness tests under both availability modes.

### U13. Web passkey UI

**Goal:** Users sign in, enroll, redeem links, manage passkeys and step up with passkeys in the browser.

**Requirements:** R4, R8, R9, R13, R24, R31, R33, R34; F1, F2, F3 (KTD1, KTD19)

**Dependencies:** U19, U5

**Files:**
- Create: `frontend/lib/passkey.ts`, `frontend/src/pages/enroll.astro`, `frontend/src/islands/EnrollPasskey.tsx`, `frontend/src/pages/account.astro`, `frontend/src/islands/AccountPasskeys.tsx`
- Modify: `frontend/src/islands/LoginForm.tsx`, `frontend/lib/auth.ts`, `frontend/src/islands/SetupWizard.tsx`, `frontend/src/islands/StepUpDialog.tsx`, `frontend/src/lib/chrome-bypass.ts`, the user menu in the top bar, `e2e/fixtures/pre-migration-routes.json`
- Test: `frontend/lib/passkey_test.ts`, `frontend/src/islands/LoginForm_test.tsx`, `frontend/src/islands/EnrollPasskey_test.tsx`, `frontend/src/islands/AccountPasskeys_test.tsx`, `frontend/src/islands/SetupWizard_test.tsx`, `frontend/src/islands/StepUpDialog_test.tsx`

**Approach:**
1. `lib/passkey.ts`: feature detection (secure context and `PublicKeyCredential`), JSON conversion through the native helpers, conditional mediation with an `AbortController` aborted before a button ceremony starts, and Signal API calls guarded by feature detection (R9): `signalUnknownCredential` on self-removal, and `signalAllAcceptedCredentials` with the user's current credential ids after every passkey sign-in and on account-page load, so a passkey revoked elsewhere stops being offered.
2. `LoginForm`: passkey button and `autocomplete="username webauthn"`, shown only when `passkeysAvailable` and supported; keep the "Username", "Password" and "Sign in" accessible names.
3. `/enroll` reads the token from `location.hash` in an effect, strips it with `history.replaceState` (KTD11), runs the ceremony, and lands signed in; bypasses the authenticated chrome.
4. `/account` lists passkeys with provider, synced or device-bound, added and last used; add, rename, remove; the mobile warning before first enrollment (R31).
5. Setup shows the passkey path when available; `StepUpDialog` gains the passkey method.

**Patterns to follow:** `docs/solutions/http-insecure-context-crypto.md`; `useIsClient()` for browser-only markup; `UserManager.tsx` dialog patterns.

**Test scenarios:**
- Login form hides the passkey button when `passkeysAvailable` is false or `PublicKeyCredential` is absent.
- Starting the button ceremony aborts a pending conditional request.
- Enroll page with no fragment shows an invalid-link message.
- After reading the token, the enroll page's URL no longer contains the fragment.
- Account page renders provider and synced/device-bound labels and disables remove on the last passkey.
- First-enrollment flow shows the mobile warning before the ceremony.
- Removing a passkey calls `signalUnknownCredential` when available and does nothing when not.
- After a passkey sign-in, `signalAllAcceptedCredentials` receives exactly the server's current credential ids, so one revoked by an admin is dropped; it is never called with an empty list.
- Setup wizard shows the passkey path only when available.

**Verification:** `bun run check`, `bun test` and `bun run build` pass; the route inventory includes `/enroll` and `/account`.

### U14. Passkey e2e shard

**Goal:** Prove the passkey flows end to end in a browser.

**Requirements:** Success Criteria; F1–F5; AE1, AE2, AE3, AE10 (KTD18)

**Dependencies:** U13

**Files:**
- Create: `e2e/passkeys/fixtures/virtual-authenticator.ts`, `e2e/passkeys/passkey-setup.setup.ts`, `e2e/passkeys/passkey-login.spec.ts`, `e2e/passkeys/enrollment-link.spec.ts`, `e2e/passkeys/step-up.spec.ts`
- Modify: `e2e/playwright.config.ts`, `.github/workflows/e2e.yml`

**Approach:**
1. A `passkeys` project with its own setup that runs setup with a passkey through the CDP virtual authenticator.
2. A CI job with `KUBECENTER_AUTH_PASSKEYS_RPID=localhost`, matching origins and a fresh database.

**Test scenarios:**
- Covers F1. Setup with a passkey, then sign out and sign in with the passkey button.
- Covers AE1. The admin's old password (none) and a password user's password after enrollment both fail.
- Covers F2, AE3. Admin creates a user, copies the link, a second context redeems it; an older link fails.
- Covers AE2. Removing the last passkey is refused in the UI.
- Covers F4. Secret reveal prompts for a passkey and completes.
- Covers AE10. Revoking a passkey in one context ends the other context's session on its next request.

**Verification:** The `passkeys` job passes in CI alongside the existing shards.

### PR3: Admin controls

Waits on: PR2, merge order only. Separate PR because `main` requires a human approving review, and the policy and admin UI add a third large surface.

### U15. Require-passkeys policy

**Goal:** Admins can require passkeys; password users are confined to enrollment until they comply.

**Requirements:** R2, R17, R23; AE5 (KTD14)

**Dependencies:** U14

**Files:**
- Create: `backend/internal/store/migrations/000037_require_passkeys_setting.up.sql`, `.down.sql`
- Modify: `backend/internal/store/settings.go`, `backend/internal/server/handle_settings.go`, `backend/internal/server/handle_auth.go`, `backend/internal/server/middleware/auth.go`, `backend/internal/server/ws_helpers.go`, `backend/internal/auth/jwt.go`, `backend/internal/store/testdb_test.go` (app_settings advisory-lock helper), `frontend/src/islands/LoginForm.tsx`, `frontend/src/islands/AccountPasskeys.tsx`, `frontend/src/layouts/ChromeLayout.astro`
- Test: `backend/internal/store/settings_test.go`, `backend/internal/server/handle_settings_test.go`, `backend/internal/server/middleware/auth_test.go`, `backend/internal/server/handle_auth_test.go`, `frontend/src/islands/LoginForm_test.tsx`, `frontend/src/islands/AccountPasskeys_test.tsx`

**Approach:**
1. Add `RequirePasskeys *bool` to `AppSettings` across struct, update and refresh.
2. `PUT /settings` refuses turning it on while passkeys are unavailable; the route already requires step-up (U2).
3. Password login and refresh for a local password user under the policy issue `scope: enroll`; KTD21's validator allows only KTD14's route list for that scope, on every path including the Grafana proxy and WebSockets.
6. Web: the login response and `/auth/me` expose the scope. `LoginForm` sends an enroll-scope user to `/account?required=1`, which explains the policy, runs password step-up and the passkey ceremony, and offers sign-out. A small guard in the chrome layout sends any other page back there while the scope is enroll.
4. Body-mode (mobile) login under the policy returns 403 `passkey_enrollment_required`.
5. Only `store/settings_test.go` touches the real `app_settings` row. Its helper takes `pg_advisory_lock(hashtext('app_settings'))` on one dedicated acquired connection, snapshots the row, forces `require_passkeys = false`, and restores the snapshot in `t.Cleanup`. Server and middleware tests inject a fake settings source.

**Patterns to follow:** `COALESCE` patch pattern in `settings.go`; the `app_settings` exception documented in the `testdb_test.go` header.

**Test scenarios:**
- Turning the policy on with passkeys unavailable returns 400.
- Covers AE5. Under the policy, a password login gets an enroll-scope token; `GET /api/v1/resources/pods` returns 403; passkey enrollment succeeds and the next refresh issues a full session.
- Covers AE5. An enroll-scope user passes password step-up, enrolls a passkey, and the next refresh issues a full session; their password then fails.
- An enroll-scope sign-in on the web lands on the required-enrollment view, and navigating to another page returns there.
- A pre-existing full session for a password user is downgraded at its next refresh.
- Enroll-scope tokens are refused by WebSocket endpoints and the Grafana proxy.
- A failing settings store test still restores the original `app_settings` row.
- Mobile body-mode login under the policy returns 403 with `passkey_enrollment_required`.
- Passkey users and OIDC/LDAP users are unaffected.

**Verification:** Policy tests pass against the Postgres harness with the app_settings lock.

### U16. Admin passkey management

**Goal:** Admins see each user's sign-in method, issue links, revoke passkeys and set the policy in the UI.

**Requirements:** R3, R10, R12, R18, R19, R20, R21, R22, R23; F2, F5 (KTD17)

**Dependencies:** U15

**Files:**
- Modify: `backend/internal/server/handle_users.go`, `backend/internal/server/routes.go`, `frontend/src/islands/UserManager.tsx`, `frontend/src/islands/AuthSettings.tsx`, `frontend/src/islands/UserWizard.tsx`, `mobile/lib/auth/auth_repository.dart`
- Test: `backend/internal/server/handle_users_test.go`, `frontend/src/islands/UserManager_test.tsx`, `frontend/src/islands/AuthSettings_test.tsx`, `mobile/test/auth/auth_repository_test.dart`

**Approach:**
1. `GET /users` adds sign-in method, passkey count and last used (derived per KTD4).
2. `GET /users/{id}/passkeys` and `DELETE /users/{id}/passkeys[/{credId}]` behind `RequireStepUp`; revoke bumps the epoch and emits the alert after commit; last-admin guard per KTD17.
3. `UserManager`: method column, "Send enrollment link" with a copy dialog, revoke actions; user creation without password when available; hostname-change warning banner when stored RP IDs differ from config (R3).
4. `AuthSettings`: require-passkeys toggle, disabled with an explanation when passkeys are unavailable.
5. Mobile login maps `passkey_enrollment_required` to "Enroll a passkey on the web first".

**Patterns to follow:** `PasswordDialog` in `UserManager.tsx`; `handleDeleteUser` last-admin guard.

**Test scenarios:**
- User list shows password, passkey and awaiting-enrollment states correctly.
- Revoking one passkey removes it, ends the user's other sessions and creates an alert for them.
- Revoking all passkeys of the last admin without issuing a link returns 409.
- Covers AE4. With passkeys unavailable, no method column, link control or policy toggle is shown, and user creation asks for a password.
- Mobile shows the enroll-on-web message for `passkey_enrollment_required`.

**Verification:** Admin flows F2 and F5 work from the UI; unit tests pass on backend, web and mobile.

### U17. Documentation

**Goal:** Operators and contributors can configure, use and recover passkeys and step-up.

**Requirements:** R1, R3, R14

**Dependencies:** U16

**Files:**
- Modify: `CLAUDE.md` (API Design list, Security section), `README.md`, `backend/internal/store/migrations/NOTES.txt`, `helm/kubecenter/values-homelab.yaml.example`
- Create: `docs/solutions/passkeys-and-step-up.md`

**Approach:** Document the config block and HTTPS rule, the hostname-change warning, the `recover-admin` runbook, the 428 contract for API clients, and the e2e passkey shard. Record the session-epoch and step-up grant design as a solution doc with YAML frontmatter.

**Test expectation:** none -- documentation only.

**Verification:** Docs match the shipped endpoints and config names.

---

## Verification Contract

| Gate | Command | Applies to |
|---|---|---|
| Backend vet and tests | `cd backend && go vet ./... && go test ./...` | Every PR |
| Store integration | `KUBECENTER_TEST_DATABASE_URL=<postgres> go test ./internal/store/... ./internal/recovery/...` | U2, U8, U11, U12, U15 |
| Frontend | `cd frontend && bun run check && bun test && bun run build` | U5, U7, U13, U16 |
| Mobile | `cd mobile && flutter analyze && flutter test` | U6, U16 |
| Helm | `make helm-lint` and `make helm-template` | U7 |
| E2E | `make test-e2e` (existing shards) plus the `passkeys` project | U6, U14 and every PR touching guarded routes |
| Graph checks | `gitnexus impact` before editing `issueTokenPairAt`, `handleLogin`, `handleRefresh`, `validateAndInjectUser`, `SessionStore`, `TokenClaims`, `LocalProvider.Authenticate`, `NotificationService.Emit`, `SettingsService.Update`; `detect_changes --scope all` before each commit | Every PR |
| Dependency cooldown | `proxy.golang.org/<module>/@v/<ver>.info` shows every new or bumped module at least 7 days old | U9 |

Run the repo-wide forms, not scoped ones (CLAUDE.md Directive 4). CI adds `-race -cover -count=1` and the Postgres service.

## Definition of Done

- Every requirement R1–R34 is met, and each AE in the Product Contract has a passing test that names it.
- All gates in the Verification Contract pass for each PR, including the existing e2e shards and the new `passkeys` job.
- `/ce:review` has run on each PR and its findings are resolved or recorded.
- The homelab smoke test covers passkey setup or enrollment, passkey sign-in, an enrollment link, step-up for Secret reveal and exec, and `recover-admin`.
- No dependency newer than 7 days was added.
- Code from abandoned approaches is removed from the diff.
- Docs from U17 match the shipped behavior.

---

## Deferred / Open Questions

These are review items left for the author. They do not block implementation.

### From 2026-11-30 review

- **A phished password can enroll an attacker's passkey and lock out the owner** — Product Contract: password users keep signing in until they enroll, and the require-passkeys policy's enroll-only session (P1, adversarial, confidence 75)

  While an account is still on a password, whoever holds it can sign in, pass password step-up, and register their own passkey. That retires the password and signs the owner out, and the in-app alert never reaches an owner who is locked out. The require-passkeys policy funnels exactly these users into enrollment. Decide whether this trust-on-first-use window is accepted (admins see it in the sign-in-method view and recover with a link), or whether first enrollment on a password account needs an admin-issued link.

- **Recovery keeps any passkey an attacker planted** — Key Technical Decisions: enrollment links and the recovery command (P2, security-lens, confidence 75)

  Admin-issued recovery links and the recovery command add a new passkey but leave existing ones in place, so an attacker's passkey survives recovery and signs straight back in. Decide whether recovery revokes the account's existing passkeys (always for the recovery command; by default, with an admin option, for admin links).

- **The sign-in state diagram mixes an account state with a session restriction** — Product Contract: account sign-in states (P2, coherence, confidence 75)

  The diagram presents "enroll-only session" as one of the account's states, but it is a restriction on one session of a password account. An implementer could read it as a value to store on the account.

  Change: Drop the enroll-only node from the diagram and describe the restriction in a note under it.
