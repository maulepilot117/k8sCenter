import {
  DOMAIN_SECTIONS,
  flattenGroups,
  SETTINGS_SECTION,
} from "@/lib/constants.ts";
import type { SearchItem } from "@/lib/fuzzy-search.ts";
import { aiSectionForRole } from "@/lib/nav.ts";

export function buildSearchIndex(
  admin = false,
  aiEnabled = false,
): SearchItem[] {
  const items: SearchItem[] = [];

  // Navigation items from DOMAIN_SECTIONS
  for (const section of DOMAIN_SECTIONS) {
    items.push({
      id: `nav-${section.id}`,
      type: "navigation",
      label: section.label,
      detail: section.href,
      href: section.href,
      icon: section.icon,
    });
    for (const tab of flattenGroups(section)) {
      items.push({
        id: `nav-${section.id}-${tab.label}`,
        type: "navigation",
        label: tab.label,
        detail: `${section.label} > ${tab.label}`,
        href: tab.href,
        icon: section.icon,
      });
    }
  }

  const ai = aiSectionForRole(admin, aiEnabled);
  if (ai) {
    for (const tab of flattenGroups(ai)) {
      items.push({
        id: `nav-ai-${tab.label}`,
        type: "navigation",
        label:
          tab.label === "AI Settings"
            ? tab.label
            : `AI ${tab.label.replace(/^My /, "")}`,
        detail: `AI > ${tab.label}`,
        href: tab.href,
        icon: ai.icon,
      });
    }
  }

  // Settings section
  for (const tab of flattenGroups(SETTINGS_SECTION)) {
    items.push({
      id: `nav-settings-${tab.label}`,
      type: "navigation",
      label: tab.label,
      detail: `Settings > ${tab.label}`,
      href: tab.href,
      icon: "settings",
    });
  }

  // Resource items derived from DOMAIN_SECTIONS groups
  for (const section of DOMAIN_SECTIONS) {
    for (const tab of flattenGroups(section)) {
      if (tab.kind) {
        items.push({
          id: `res-${tab.label}`,
          type: "resource",
          label: tab.label,
          detail: tab.href,
          href: tab.href,
        });
      }
    }
  }
  // Quick actions
  const actions = [
    {
      label: "Create Deployment",
      href: "/workloads/deployments?action=create",
    },
    {
      label: "Create StatefulSet",
      href: "/workloads/statefulsets?action=create",
    },
    {
      label: "Create DaemonSet",
      href: "/workloads/daemonsets?action=create",
    },
    { label: "Create Job", href: "/workloads/jobs?action=create" },
    { label: "Create CronJob", href: "/workloads/cronjobs?action=create" },
    { label: "Create Service", href: "/networking/services?action=create" },
    { label: "Apply YAML", href: "/tools/yaml-apply" },
    { label: "Create ConfigMap", href: "/config/configmaps?action=create" },
    { label: "Create Secret", href: "/config/secrets?action=create" },
    { label: "Create Ingress", href: "/networking/ingresses?action=create" },
    {
      label: "Create NetworkPolicy",
      href: "/networking/networkpolicies?action=create",
    },
    { label: "Create HPA", href: "/scaling/hpas?action=create" },
    { label: "Create PDB", href: "/scaling/pdbs?action=create" },
    { label: "Create Namespace", href: "/cluster/namespaces/new" },
    { label: "Investigate resource", href: "/observability/investigate" },
    { label: "Create RoleBinding", href: "/rbac/rolebindings/new" },
    {
      label: "Create ClusterRoleBinding",
      href: "/rbac/clusterrolebindings/new",
    },
    { label: "Create policy", href: "/security/create-policy" },
    { label: "Create user", href: "/settings/users/new" },
    { label: "View policies", href: "/security/policies" },
    { label: "View violations", href: "/security/violations" },
    { label: "View GitOps applications", href: "/gitops/applications" },
    { label: "View ApplicationSets", href: "/gitops/applicationsets" },
    { label: "View GitOps notifications", href: "/gitops/notifications" },
    { label: "View vulnerabilities", href: "/security/vulnerabilities" },
    { label: "View certificates", href: "/security/certificates" },
    {
      label: "View expiring certificates",
      href: "/security/certificates?status=expiring",
    },
    {
      label: "Create Certificate",
      href: "/security/certificates?action=create",
    },
    {
      label: "Create Issuer",
      href: "/security/certificates/issuers/new",
    },
    {
      label: "Create ClusterIssuer",
      href: "/security/certificates/cluster-issuers/new",
    },
    { label: "Create PVC", href: "/storage/pvcs?action=create" },
    { label: "Create StorageClass", href: "/tools/storageclass-wizard" },
    { label: "Create VolumeSnapshot", href: "/storage/snapshots/new" },
    { label: "Schedule snapshot", href: "/storage/snapshots/schedule" },
    {
      label: "External Secrets dashboard",
      href: "/external-secrets/dashboard",
    },
    {
      label: "View ExternalSecrets",
      href: "/external-secrets/external-secrets",
    },
    {
      label: "Create ExternalSecret",
      href: "/external-secrets/external-secrets?action=create",
    },
    {
      label: "View SecretStores",
      href: "/external-secrets/stores",
    },
    {
      label: "Create SecretStore",
      href: "/external-secrets/stores?action=create",
    },
    {
      label: "View ClusterSecretStores",
      href: "/external-secrets/cluster-stores",
    },
    {
      label: "Create ClusterSecretStore",
      href: "/external-secrets/cluster-stores?action=create",
    },
    {
      label: "View ExternalSecrets chain",
      href: "/external-secrets/chain",
    },
    { label: "View Gateway API", href: "/networking/gateway-api" },
    { label: "View service mesh", href: "/networking/mesh" },
    { label: "View mesh routing", href: "/networking/mesh/routing" },
    { label: "View mTLS posture", href: "/networking/mesh/mtls" },
    { label: "View notifications", href: "/notifications" },
    { label: "Notification channels", href: "/admin/notifications/channels" },
    { label: "Notification rules", href: "/admin/notifications/rules" },
    { label: "View namespace limits", href: "/config/namespace-limits" },
    {
      label: "Create namespace limits",
      href: "/config/namespace-limits/new",
    },
    { label: "Create Backup", href: "/backup/backups?action=create" },
    { label: "Create Restore", href: "/backup/restores?action=create" },
    { label: "Create Schedule", href: "/backup/schedules?action=create" },
  ];
  for (const a of actions) {
    items.push({
      id: `action-${a.label}`,
      type: "action",
      label: a.label,
      detail: a.href,
      href: a.href,
    });
  }

  return items;
}
