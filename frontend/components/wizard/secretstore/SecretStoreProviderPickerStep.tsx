import type { SecretStoreProvider } from "@/lib/eso-types.ts";
import {
  isTemplateOnlyProvider,
  READY_SECRET_STORE_PROVIDERS,
} from "@/lib/eso-types.ts";

interface SecretStoreProviderPickerStepProps {
  selected: SecretStoreProvider | "";
  onSelect: (p: SecretStoreProvider) => void;
}

interface ProviderEntry {
  id: SecretStoreProvider;
  title: string;
  description: string;
}

const PROVIDERS: ProviderEntry[] = [
  {
    id: "vault",
    title: "HashiCorp Vault",
    description:
      "On-prem or cloud Vault, KV v1 or v2. Token, Kubernetes, AppRole, JWT or certificate auth.",
  },
  {
    id: "aws",
    title: "AWS Secrets Manager",
    description:
      "Region-scoped. An IAM role through a service account (IRSA), or static keys.",
  },
  {
    id: "awsps",
    title: "AWS Parameter Store",
    description:
      "Region-scoped parameters. An IAM role through a service account (IRSA), or static keys.",
  },
  {
    id: "azurekv",
    title: "Azure Key Vault",
    description:
      "Vault URL. Managed identity, service principal or workload identity.",
  },
  {
    id: "gcpsm",
    title: "GCP Secret Manager",
    description:
      "Project ID. Workload identity, a service account key or default credentials.",
  },
  {
    id: "kubernetes",
    title: "Kubernetes (cross-namespace)",
    description:
      "Secrets from another namespace or cluster. ServiceAccount, bearer token or client certificate.",
  },
  {
    id: "akeyless",
    title: "Akeyless",
    description:
      "Kubernetes auth, or an access ID with a key, password or token.",
  },
  {
    id: "doppler",
    title: "Doppler",
    description: "Project and config. Service token or OIDC.",
  },
  {
    id: "onepassword",
    title: "1Password Connect",
    description:
      "Connect server URL and token. Vaults are searched in priority order.",
  },
  {
    id: "bitwardensecretsmanager",
    title: "Bitwarden Secrets Manager",
    description:
      "Machine account access token. Needs ESO's Bitwarden SDK server.",
  },
  {
    id: "conjur",
    title: "CyberArk Conjur",
    description: "API key or JWT.",
  },
  {
    id: "infisical",
    title: "Infisical",
    description: "Universal Auth machine identity. Project and environment.",
  },
  {
    id: "pulumi",
    title: "Pulumi ESC",
    description: "Access token. Organization, project and environment.",
  },
  {
    id: "passbolt",
    title: "Passbolt",
    description: "GPG private key and passphrase.",
  },
  {
    id: "keepersecurity",
    title: "Keeper Secrets Manager",
    description: "Secrets Manager config (base64). One shared folder.",
  },
  {
    id: "onboardbase",
    title: "Onboardbase",
    description: "API key and passcode. Project and environment.",
  },
  {
    id: "oracle",
    title: "Oracle Cloud Vault",
    description: "Workload or instance principal, or an API key.",
  },
  {
    id: "alibaba",
    title: "Alibaba Cloud KMS",
    description: "AccessKey ID and secret. Region-scoped.",
  },
  {
    id: "webhook",
    title: "Generic webhook",
    description: "Any HTTP endpoint that returns JSON.",
  },
];

export function SecretStoreProviderPickerStep({
  selected,
  onSelect,
}: SecretStoreProviderPickerStepProps) {
  return (
    <div className="space-y-4">
      <p className="text-sm text-text-muted">
        Select where the secrets are stored. Providers marked Template open a
        YAML template for a namespaced SecretStore, which you edit and apply.
      </p>
      <div className="grid gap-3 sm:grid-cols-2">
        {PROVIDERS.map((p) => {
          const active = selected === p.id;
          const ready = READY_SECRET_STORE_PROVIDERS.has(p.id);
          const templateOnly = isTemplateOnlyProvider(p.id);
          // Tri-state:
          //   ready        → click triggers wizard onSelect (current behavior)
          //   templateOnly → click navigates to the template editor
          //   neither      → defensive disabled state; should not occur after
          //                  Phase K but kept so a future split-PR doesn't
          //                  silently render a dead button.
          const clickable = ready || templateOnly;
          const handleClick = () => {
            if (ready) {
              onSelect(p.id);
              return;
            }
            if (templateOnly) {
              globalThis.location.href = `/external-secrets/stores/new-from-template?template=${p.id}`;
            }
          };
          return (
            <button
              key={p.id}
              type="button"
              onClick={handleClick}
              disabled={!clickable}
              aria-pressed={active}
              aria-disabled={!clickable || undefined}
              className={`text-left rounded-lg border p-4 transition-colors ${
                active
                  ? "border-brand bg-brand/5"
                  : clickable
                    ? "border-border-primary bg-surface hover:border-brand/50"
                    : "border-border-primary bg-surface opacity-60 cursor-not-allowed"
              }`}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="font-medium text-text-primary">{p.title}</span>
                {active ? (
                  <span className="text-xs font-medium text-brand whitespace-nowrap">
                    Selected
                  </span>
                ) : templateOnly ? (
                  <span className="text-xs font-medium text-text-muted whitespace-nowrap">
                    Template
                  </span>
                ) : !ready ? (
                  <span className="text-xs font-medium text-text-muted whitespace-nowrap">
                    Coming soon
                  </span>
                ) : null}
              </div>
              <p className="mt-2 text-sm text-text-muted">{p.description}</p>
            </button>
          );
        })}
      </div>
    </div>
  );
}
