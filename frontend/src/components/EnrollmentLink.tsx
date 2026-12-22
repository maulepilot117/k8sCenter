import { useId } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { EnrollmentLinkIssued } from "@/lib/user-types.ts";
import { showToast } from "@/src/lib/toast-store.ts";

/**
 * A one-time enrollment link for an admin to hand to its user (passkey
 * plan F2). The server never shows a link twice, so this is the only place
 * the admin sees it; issuing another replaces it.
 */
export function EnrollmentLink({
  link,
  username,
}: {
  link: EnrollmentLinkIssued;
  username: string;
}) {
  const id = useId();
  const expires = new Date(link.expiresAt);
  const copy = () => {
    const clipboard = globalThis.navigator?.clipboard;
    if (!clipboard) {
      showToast(
        "Copying is not available here; select the link instead",
        "error",
      );
      return;
    }
    clipboard.writeText(link.url).then(
      () => showToast("Enrollment link copied", "success"),
      () => showToast("Could not copy the link; select it instead", "error"),
    );
  };

  return (
    <div className="space-y-2">
      <label
        htmlFor={id}
        className="block text-sm font-medium text-text-secondary"
      >
        Enrollment link for {username}
      </label>
      <div className="flex gap-2">
        <input
          id={id}
          type="text"
          readOnly
          value={link.url}
          onFocus={(e) => e.currentTarget.select()}
          className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 font-mono text-xs text-text-primary focus:border-brand focus:outline-none focus:ring-1 focus:ring-brand"
        />
        <Button type="button" variant="secondary" size="sm" onClick={copy}>
          Copy
        </Button>
      </div>
      <p className="text-xs text-text-muted">
        It works once
        {Number.isNaN(expires.getTime())
          ? ""
          : ` and expires ${expires.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}`}
        . Anyone with it can add a passkey to this account, so send it over a
        channel you trust. It is not shown again; issuing a new link replaces
        it.
      </p>
    </div>
  );
}
