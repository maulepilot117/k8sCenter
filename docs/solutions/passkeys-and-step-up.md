---
title: Passkeys and step-up — configuration, recovery, the 428 contract, and the session design behind them
date: 2026-12-03
last_updated: 2026-12-05
category: docs/solutions
module: backend/internal/auth
problem_type: convention
component: authentication
severity: high
related_components: [api_layer, database, frontend, mobile, testing_framework]
tags: [passkeys, webauthn, step-up, session-epoch, enrollment-link, require-passkeys, recover-admin, e2e]
applies_when:
  - "Setting the passkey hostname (Settings or auth.passkeys), or changing the hostname k8sCenter is served on"
  - "Adding an endpoint or WebSocket that should need a fresh identity confirmation"
  - "Writing an API client (mobile, scripts) that calls a guarded endpoint"
  - "Changing anything that ends a local user's sessions, or adding a new kind of access token"
  - "Recovering a locked-out admin"
  - "Adding a passkey e2e spec"
---

# Passkeys and step-up

**Status:** active convention. Shipped in three PRs: step-up (PR1), passkey core
(PR2) and admin controls (PR3). The plan is
`docs/plans/2026-11-30-1554-feat-passkey-login-plan.md`; requirement (R), key
decision (KTD) and acceptance (AE) numbers below refer to it.

## What shipped

- **Passkey sign-in for local accounts** (WebAuthn, discoverable credentials).
  OIDC and LDAP users get passkeys from their identity provider instead.
- **Passkey-only accounts.** Once a passkey hostname is in force, a new user has no
  password: an admin hands them a one-time enrollment link. An account never
  holds both a password and passkeys; the first passkey turns the password off.
- **Step-up.** Sensitive actions need the session to confirm its identity again
  within the last 10 minutes, with a passkey, the password or the OIDC provider.
- **Admin controls.** The user list shows each account's sign-in method, sends
  enrollment links, and revokes one or all of a user's passkeys. The
  require-passkeys policy makes every local password user register one.
- **Security alerts.** Passkey and password changes notify the account's owner
  in the notification feed (only them; never Slack, email or push).

## Configuring passkeys

Passkeys are always on; there is no switch. Every passkey is bound to one
hostname, and until one is in force nobody can register a passkey. The
hostname comes from, in order:

1. **A deployment preset**, `auth.passkeys.rpid` (below). It wins, and
   Settings shows it read-only. The backend copies it into the saved
   hostname at startup (`Hostnames.RememberPreset`), so removing the preset
   later keeps the same hostname in force instead of locking passkey-only
   accounts out.
2. **The hostname an admin saves** under Settings › Authentication, stored in
   `app_settings.passkeys_rp_id` / `passkeys_origins` (migration 000039) and
   read through a 5-second per-replica cache. The form is prefilled from the
   address the page is on and explains when a browser would refuse passkeys
   there (an IP address or plain HTTP).

API: `GET`/`PUT /api/v1/settings/passkeys` (admin, `PUT` needs step-up and is
audited) carries `{rpId, origins, preset, configured}`. `PUT` answers 409
`passkey_hostname_preset` over a preset, and 409 `passkeys_would_strand`
(`extra.passkeys`, the count; `extra.includesYou` when the caller's own
passkeys are among them) when registered passkeys would stop working, until
resent with `confirmStrand: true`. The web form also sends `pageOrigin`, the
address it is saved from; when the submitted origins leave that address out,
`PUT` answers 409 `passkey_origin_unlisted` (`extra.origin`) until resent with
`confirmOrigin: true`, so an edit cannot quietly drop the address people use.
It is a confirmation, not a refusal: an admin on an IP address or plain HTTP
must still be able to save the real DNS name. An empty `pageOrigin` (scripts)
skips the check. The card keeps confirmations already given when it resends,
so the two questions are each asked once. The hostname is validated first, so
a typo answers 400, never a confirmation. With a hostname in force only the
passkeys bound to it count as newly stranded; ones an earlier change stranded
do not ask again. A saved hostname can be changed but not cleared: passkeys
have no off switch. Until a hostname is in force every
passkey ceremony answers 409 `passkeys_not_configured`. If the hostname cannot
be read, passkey routes answer 503 and nothing changes; the server never
guesses.

A saved row that fails validation (edited in the database, or refused by a
stricter check in a newer version) is never in force: ceremonies answer 503.
`GET` still answers 200 with the stored values, `configured: false` and
`invalid` set to the reason, and the card opens prefilled with them so an
admin corrects it there rather than in SQL. While the row is invalid,
passkeys count as off for sign-in and step-up: password users step up with
their password (so the admin can save the correction), and the
require-passkeys policy has no effect. A passkey-only admin has no password
to fall back on and needs `recover-admin --one-time-password`. A read that
started before a save never caches the hostname that save replaced.

The deployment settings, all optional:

| Setting (koanf) | Env var | Helm value | Meaning |
|---|---|---|---|
| `auth.passkeys.rpid` | `KUBECENTER_AUTH_PASSKEYS_RPID` | `auth.passkeys.rpID` | The hostname k8sCenter is served on, such as `k8s.example.com` |
| `auth.passkeys.origins` | `KUBECENTER_AUTH_PASSKEYS_ORIGINS` (comma-separated) | `auth.passkeys.origins` | Browser origins sign-in may come from. Helm defaults it to `https://<rpID>` |
| `auth.passkeys.displayname` | `KUBECENTER_AUTH_PASSKEYS_DISPLAYNAME` | `auth.passkeys.displayName` | The name authenticators show; default `k8sCenter` |
| `auth.passkeys.providermetadataurl` | `KUBECENTER_AUTH_PASSKEYS_PROVIDERMETADATAURL` | `auth.passkeys.providerMetadataURL` | Where provider names come from (FIDO C-MDS, fetched at most daily). Empty means never fetch, for air-gapped installs; a built-in snapshot is used |

Startup refuses a block a browser would refuse:

- `rpid` must be a lowercase bare hostname. An IP address is rejected: a
  passkey cannot be bound to one. `localhost` is accepted for development.
- Each origin must be `https://` (`http://` only for localhost), with no path,
  and its host must be `rpid` or a subdomain of it.
- `origins` without `rpid` is an error.
- A hostname saved in Settings passes the same checks.

**Browsers allow passkeys only on a hostname served over HTTPS.** An install
reached by IP address or plain HTTP (the homelab example's LoadBalancer) cannot
use passkeys until it is served on a DNS name with TLS; Settings says so.

**Rolling back past migration 000039** is refused while a hostname is saved:
the release before it reads the hostname only from `auth.passkeys.rpID`, so
it would treat passkeys as off, and a password reset there removes the
account's passkeys (R15). Scale the backend to zero first: every start
applies pending migrations, and a start with `auth.passkeys.rpID` set copies
it back into the row. Then clear the row, run the down by hand, check
`schema_migrations` reads `38 | f`, and upgrade to the older image with
`auth.passkeys.rpID`/`origins` set to the saved values in the same
`helm upgrade`. The steps, and how to clear the dirty version a refused run
leaves, are in `backend/internal/store/migrations/NOTES.txt` (000039).

### Changing the hostname strands passkeys (R3)

Every passkey is bound to the hostname it was registered under. Changing the
hostname stops all of them working, and a passkey-only account then has no way
to sign in. Settings asks before saving such a change, and k8sCenter warns in
two places:

- **At startup**, in the backend log: passkeys registered for another hostname,
  or passwordless accounts while no hostname is in force.
- **On the user list**, as a banner from `GET /api/v1/users/passkey-health`
  (admin): `{ok, warnings, foreignRpIds, foreignCredentials, strandedAccounts}`.

An admin whose own passkeys all stop working keeps only the step-up window
they saved with: within it they can register a passkey at the new address,
and after it only `recover-admin` gets them back (setting the hostname back
needs step-up too). The strand prompt says so (`includesYou`).

The ways out: set the hostname back; or, for each affected user, issue an
enrollment link (hostname in force) or reset their password (none in force);
for a locked-out admin, use `recover-admin`.

## Recovering a locked-out admin (R14)

```sh
kubectl exec deploy/<release>-backend -- /kubecenter recover-admin --username <name> [--one-time-password]
```

- Only an account with the admin role can be recovered.
- With a hostname in force (preset or saved), it prints a one-hour enrollment
  link, the origin it is on, and where the hostname came from (set by the
  deployment, or saved by an admin in Settings); the audit row records both.
  A saved hostname is whatever an admin typed, so check the origin before
  handing the link over: a lookalike name sends the account's new passkey to
  the wrong site. If the saved hostname cannot be read it stops with an
  error that names `--one-time-password`. Otherwise it deletes the account's
  passkeys and prints a one-time password, which stays valid until an admin
  resets it.
- `--one-time-password` takes the password path even while passkeys work,
  and does not read the hostname at all. Use it when the origin printed is
  not the address people use, or when the saved hostname is broken. If the
  require-passkeys policy is on, it turns it off first and says so (under
  the policy the password would sign in only to enroll a passkey, and that
  session cannot correct the hostname); turn it back on in Settings once the
  hostname is right.
- Any one-time password ends the account's unused enrollment links, so a
  link printed by an earlier run stops working.
- Every session the account had ends. The run is audited as `system:recovery`.
- It needs only the configuration and PostgreSQL: no Kubernetes client or
  server. Running pods notice the ended sessions within 15 seconds
  (`EpochCacheTTL`), since the command is another process.

## Step-up: the 428 contract for API clients (R23, KTD7)

These need an open step-up window:

- Secret value reveal (`GET /resources/secrets/{ns}/{name}/reveal/{key}`)
- Pod exec (`/ws/exec/...`)
- User management: create, delete, set password, issue an enrollment link,
  revoke a user's passkeys
- Adding or removing your own passkey
- `PUT /settings` and `PUT /settings/passkeys`
- Registering or deleting a cluster (`POST /clusters`, `DELETE /clusters/{id}`)

Without a window, an HTTP route answers **428** with:

```json
{"error": {"code": 428, "message": "confirm your identity to continue",
  "reason": "step_up_required",
  "extra": {"methods": ["passkey", "password"], "windowSeconds": 600}}}
```

`methods` lists what this account can confirm with (`passkey`, `password`,
`oidc`). The exec WebSocket upgrades first, because its authentication is
in-band, then sends one `{"type": "error", "reason": "step_up_required",
"methods": [...], "windowSeconds": 600}` frame and stops.

To open a window, then retry the original request:

| Method | Call |
|---|---|
| Password | `POST /auth/stepup/password` `{"password": "..."}` |
| Passkey | `POST /auth/stepup/passkey/begin`, then `/finish` with the assertion |
| OIDC | `POST /auth/stepup/oidc/start` (redirect to the provider) |

`GET /auth/stepup` reports the window and the methods; `DELETE /auth/stepup`
ends it early. A window belongs to one sign-in session (the token's `sid`
claim) and lasts 10 minutes (`auth.StepUpWindow`). A token minted before
session ids existed can never hold one: the step-up endpoints answer it with
401, asking the user to sign in again.
The web client handles all of this in `lib/api.ts` (it opens the step-up dialog
and retries once). Mobile cannot confirm yet (KTD18), so it tells the user to
use the web for these actions.

To guard a new route, wrap it with `s.requireStepUp`; for a WebSocket, check
`StepUpGrants.Active` after the upgrade, as `handle_ws_exec.go` does. A grant
store that cannot be read refuses the request (fail closed).

## The design behind it

### Step-up grants live in PostgreSQL (KTD5)

`step_up_grants` (migration 000033) holds one window per sign-in session. In
memory, a window would exist on one replica only and the next request could
land elsewhere. Expired rows are purged every minute.

### Session epochs end sessions everywhere (KTD6)

Each local account has a session epoch, and every access token carries the
epoch it was minted at. `TokenValidator` (KTD21), the one check every path that
accepts a token runs (bearer middleware, the Grafana proxy, WebSocket sign-in),
refuses a token below the account's current epoch, or for an account that no
longer exists.

The epoch moves when an account's way of signing in changes: its first passkey
is registered (the account becomes passkey-only), an enrollment link is
redeemed on an existing account, a passkey is removed by its owner or revoked
by an admin, an admin's password reset removes passkeys, or `recover-admin`
runs. The store bumps it in the same transaction as the change
(`bumpSessionEpochTx`), so the old sessions never outlive the change on disk.
When the account's own session made the change, the response carries new
tokens at the new epoch and that session carries on.

Epochs are cached per user for 15 seconds. A write in the same process calls
`TokenValidator.InvalidateEpoch`, so it applies at once; a write from another
replica or from `recover-admin` applies within the TTL. **A new code path that
changes how an account signs in must bump the epoch in its transaction and
call `InvalidateEpoch` after it commits.**

The middleware check runs when a request starts, so a request can still be in
flight when a bump ends its session. A path that mints tokens after a write
must therefore check the session again under the row lock. Adding your own
passkey does: `AddOwnPasskey` takes the requesting session's epoch and refuses
with `ErrSessionRevoked` (401 at the endpoint) when the locked account has
moved past it. Without that check, a registration finishing after an admin
revoked every passkey would count as the account's first passkey and re-mint
the session the revoke ended.

### Enrollment links (KTD11)

A link is a random token, stored hashed, valid once, and superseded by the next
link for the same account (one active link per user, enforced by a partial
unique index). Opening it registers a passkey without signing in first. Links
come from user creation, `POST /users/{id}/enrollment-link`, revoking all
passkeys with `?enrollmentLink=1`, and `recover-admin`. The URL is
`<first origin>/enroll#<token>`: the token is in the fragment, so it never
reaches a server log. With no hostname in force, issuing a link (on its own
or with a revoke) answers 409 `passkeys_not_configured` like every passkey
ceremony, and 503 only when the hostname cannot be read.

### The last admin who can sign in (KTD17)

Revoking all of an admin's passkeys is refused (409,
`reason: last_admin_passkeys`) when it would leave no local admin able to sign
in, unless an enrollment link is issued in the same step. "Able to sign in"
means holding a password or a passkey, not merely the role: counting role
holders would let two admins revoke each other. A transaction-scoped advisory
lock serializes these decisions. OIDC and LDAP admins are not counted.

### The require-passkeys policy (KTD14)

`app_settings.require_passkeys` (migration 000038). While it is on and passkeys
are available, a local password sign-in gets an access token with
`scope: "enroll"`. `TokenValidator.Validate` refuses any scoped token, so every
path is closed to it by default; only the bearer middleware calls
`ValidateAllowingEnrollment`, and only for seven routes enrollment needs:
`GET /auth/me`, the four `/auth/me/passkeys` list, accepted, begin and finish
routes, `GET /auth/stepup` and `POST /auth/stepup/password`. Anything else
answers 403 `reason: passkey_enrollment_required`. The web client sends that
session to `/passkey-required`; the first passkey re-mints a full session.
Mobile cannot register a passkey, so it treats an enroll-only session as
signed out and says to enroll on the web first; body-mode refresh under the
policy answers the same 403.

The policy is read from the row on every token minted, not from the settings
cache, which is per replica. Turning it on is refused while no passkey
hostname is in force.

**A session check that cannot be read fails closed and keeps the session.** If
the policy row or the account's passkey list cannot be read, no token is
minted. A password sign-in answers 500. A refresh puts the refresh session
back and answers an error: mobile body-mode answers 503 "session check
unavailable, try again", and web cookie-mode answers 500 through the shared
mint-failure path. The client can then retry once the database is back. This
is the same rule step-up uses for an unreadable grant store: a session is
never widened past what could be checked. The mobile client deletes its
refresh token only on 401 or 403, both in the interceptor and at cold start,
so a 503 or a network blip does not sign it out. When the server refuses a
refresh during a session, mobile signs out and shows the refusal's reason,
"enroll a passkey on the web first", when there is one.

### Rate limits (KTD10)

The public passkey ceremonies (`/auth/passkey/*`: sign-in, enrollment links,
setup) share a 30-a-minute per-IP limit, separate from the 5-a-minute password
sign-in bucket, because a browser's autofill begins a ceremony on every visit
to the login page.

## Testing

- **Backend:** store tests need `KUBECENTER_TEST_DATABASE_URL`; last-admin tests
  use fresh scratch databases, because the guard's subject is every admin.
- **E2E:** the passkey specs live in `e2e/tests/passkeys/` and run only with
  `E2E_PASSKEYS=1`, which starts the backend with the hostname preset to `localhost` and
  selects the `passkeys-setup` and `passkeys` projects. CI runs them as the
  `passkeys` leg of the e2e `suite` matrix. The hostname saved in Settings
  (no preset) has its own leg, `passkeys-settings`: `E2E_PASSKEYS=settings`
  starts the backend with no hostname and runs only
  `e2e/tests/passkeys-settings/`, where the admin saves `localhost` in
  Settings, registers a passkey and signs in with it. The setup project registers the
  first admin with a passkey through Chromium's CDP virtual authenticator
  (`virtual-authenticator.ts`) and saves it for the other specs. The normal
  suite excludes them.
- A spec that turns the require-passkeys policy on must turn it off in
  `finally`: the policy is global.
- Password sign-ins in the shard share the 5-a-minute bucket; retry on 429 with
  `waitOutRateLimit` from `e2e/helpers.ts`.
