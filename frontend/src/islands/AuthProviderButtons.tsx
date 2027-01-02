import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { api } from "@/lib/api.ts";
import type { ProviderInfo } from "@/lib/k8s-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import LoginForm from "./LoginForm.tsx";

/**
 * Renders SSO buttons for configured OIDC providers and a provider selector
 * for credential-based providers (local + LDAP).
 *
 * Fetches the provider list from /api/v1/auth/providers on mount.
 * Keep the local form mounted while provider discovery is pending or unavailable.
 */
export default function AuthProviderButtons({
  includeLoginForm = false,
}: {
  includeLoginForm?: boolean;
}) {
  const [providers, setProviders] = useState<ProviderInfo[]>([]);
  const [loading, setLoading] = useState(true);
  const isClient = useIsClient();

  useEffect(() => {
    if (!IS_BROWSER) return;

    api<ProviderInfo[]>("/v1/auth/providers", { method: "GET" })
      .then((res) => {
        setProviders(res.data);
      })
      .catch(() => {
        // Silently fail — local login form is always available
      })
      .finally(() => {
        setLoading(false);
      });
  }, []);

  const form = includeLoginForm ? <LoginForm providers={providers} /> : null;
  if (loading || !isClient) return form;

  const oidcProviders = providers.filter((p) => p.type === "oidc");

  // Don't render anything if there are no OIDC providers
  if (oidcProviders.length === 0) return form;

  return (
    <>
      {form}
      <div className="mt-5">
        {/* Divider */}
        <div className="my-4 flex items-center gap-2 text-xs text-text-muted">
          <div className="flex-1 border-t border-border-primary" />
          <span>or continue with</span>
          <div className="flex-1 border-t border-border-primary" />
        </div>

        {/* OIDC provider buttons */}
        <div className="space-y-2">
          {oidcProviders.map((provider) => (
            <a key={provider.id} href={provider.loginURL} className="block">
              <Button
                type="button"
                variant="secondary"
                size="lg"
                className="w-full"
              >
                Sign in with {provider.displayName}
              </Button>
            </a>
          ))}
        </div>
      </div>
    </>
  );
}
