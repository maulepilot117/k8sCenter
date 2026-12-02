/**
 * Ported verbatim from the early-return check in `frontend/routes/_layout.tsx`:
 * login, setup, and the OIDC callback flow under `/auth/*` render full-screen,
 * without the three-column chrome (icon rail, secondary nav, top bar).
 * `/enroll` (redeeming a passkey enrollment link) joined them later.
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
    pathname.startsWith("/auth/")
  );
}
