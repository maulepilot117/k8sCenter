import { Input } from "@/components/ui/Input.tsx";
import { NamespaceSelect } from "@/components/ui/NamespaceSelect.tsx";
import { LE_PROD_ACME, LE_STAGING_ACME } from "@/lib/wizard-constants.ts";
import type { IssuerWizardForm } from "@/src/islands/IssuerWizard.tsx";

interface IssuerFormStepProps {
  scope: "namespaced" | "cluster";
  form: IssuerWizardForm;
  errors: Record<string, string>;
  namespaces: string[];
  onUpdate: (field: string, value: unknown) => void;
  onUpdateAcme: (field: string, value: unknown) => void;
}

export function IssuerFormStep({
  scope,
  form,
  errors,
  namespaces,
  onUpdate,
  onUpdateAcme,
}: IssuerFormStepProps) {
  return (
    <div className="space-y-5">
      <div className="grid grid-cols-2 gap-4">
        <Input
          id="issuer-name"
          label="Name"
          required
          value={form.name}
          onChange={(e) =>
            onUpdate("name", (e.currentTarget as HTMLInputElement).value)
          }
          placeholder={scope === "cluster" ? "letsencrypt-prod" : "my-issuer"}
          error={errors.name}
        />

        {scope === "namespaced" && (
          <NamespaceSelect
            value={form.namespace}
            namespaces={namespaces}
            error={errors.namespace}
            onChange={(ns) => onUpdate("namespace", ns)}
          />
        )}
      </div>

      {form.type === "selfSigned" && (
        <div className="rounded-md border border-border-primary bg-surface p-4 text-sm text-text-muted">
          Self-signed issuers have no additional configuration. Each certificate
          is signed with its own private key.
        </div>
      )}

      {form.type === "acme" && (
        <div className="space-y-4">
          <div>
            <div className="mb-2 flex flex-wrap gap-2">
              <button
                type="button"
                aria-pressed={form.acme.server === LE_STAGING_ACME}
                className={`rounded-md border px-3 py-1.5 text-xs font-medium ${
                  form.acme.server === LE_STAGING_ACME
                    ? "border-brand bg-brand/10 text-text-primary"
                    : "border-border-primary text-text-secondary hover:border-text-muted"
                }`}
                onClick={() => onUpdateAcme("server", LE_STAGING_ACME)}
              >
                Let's Encrypt Staging
              </button>
              <button
                type="button"
                aria-pressed={form.acme.server === LE_PROD_ACME}
                className={`rounded-md border px-3 py-1.5 text-xs font-medium ${
                  form.acme.server === LE_PROD_ACME
                    ? "border-brand bg-brand/10 text-text-primary"
                    : "border-border-primary text-text-secondary hover:border-text-muted"
                }`}
                onClick={() => onUpdateAcme("server", LE_PROD_ACME)}
              >
                Let's Encrypt Production
              </button>
            </div>
            <Input
              id="acme-server"
              label="ACME server"
              required
              value={form.acme.server}
              onChange={(e) =>
                onUpdateAcme(
                  "server",
                  (e.currentTarget as HTMLInputElement).value,
                )
              }
              placeholder="https://acme-v02.api.letsencrypt.org/directory"
              description="Must be an HTTPS URL. Private and loopback addresses are rejected."
              error={errors["acme.server"]}
            />
          </div>

          <div className="grid grid-cols-2 gap-4">
            <Input
              id="acme-email"
              label="Contact email"
              required
              type="email"
              value={form.acme.email}
              onChange={(e) =>
                onUpdateAcme(
                  "email",
                  (e.currentTarget as HTMLInputElement).value,
                )
              }
              placeholder="admin@example.com"
              error={errors["acme.email"]}
            />
            <Input
              id="acme-key-secret"
              label="Account private key secret"
              required
              value={form.acme.privateKeySecretRefName}
              onChange={(e) =>
                onUpdateAcme(
                  "privateKeySecretRefName",
                  (e.currentTarget as HTMLInputElement).value,
                )
              }
              placeholder="letsencrypt-account"
              description="Name of the Secret cert-manager will create to hold the account key."
              error={errors["acme.privateKeySecretRefName"]}
            />
          </div>

          <Input
            id="acme-ingress-class"
            label="HTTP01 ingress class"
            value={form.acme.ingressClassName}
            onChange={(e) =>
              onUpdateAcme(
                "ingressClassName",
                (e.currentTarget as HTMLInputElement).value,
              )
            }
            placeholder="nginx"
            description="Ingress class used for HTTP01 challenges. Leave blank to use the default class."
          />
        </div>
      )}
    </div>
  );
}
