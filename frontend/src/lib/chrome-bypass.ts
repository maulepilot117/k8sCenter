/**
 * Ported verbatim from the early-return check in `frontend/routes/_layout.tsx`:
 * login, setup, and the OIDC callback flow under `/auth/*` render full-screen,
 * without the three-column chrome (icon rail, secondary nav, top bar).
 * `/enroll` (redeeming a passkey enrollment link) and `/passkey-required` (an
 * enroll-only session's enrollment page) joined them later.
 *
 * Astro has no automatic folder-scoped layout the way Fresh's `_layout.tsx`
 * is implicitly applied to every route beneath it, so `ChromeLayout.astro`
 * calls this explicitly instead of relying on file placement.
 */
export function shouldBypassChrome(pathname: string): boolean {
  return (
    pathname === "/login" ||
    pathname === "/setup" ||
    // Redeeming an enrollment link: the holder is not signed in yet.
    pathname === "/enroll" ||
    // An enroll-only session's one page (the require-passkeys policy): the
    // chrome's islands would be refused and send it back here in a loop.
    pathname === "/passkey-required" ||
    // Public: app store reviewers and visitors read it signed out, and the
    // chrome's islands would send them to the sign-in page.
    pathname === "/privacy" ||
    pathname.startsWith("/auth/")
  );
}
