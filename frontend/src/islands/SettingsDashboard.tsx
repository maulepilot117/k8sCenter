import PageHeader from "@/components/ui/PageHeader.tsx";
import AuditLogViewer from "@/src/islands/AuditLogViewer.tsx";
import AuthSettings from "@/src/islands/AuthSettings.tsx";
import ClusterManager from "@/src/islands/ClusterManager.tsx";
import SettingsPage from "@/src/islands/SettingsPage.tsx";
import UserManager from "@/src/islands/UserManager.tsx";

function resolvePage(currentPath: string) {
  switch (currentPath.replace(/\/$/, "")) {
    case "/settings/clusters":
      return {
        title: "Clusters",
        description:
          "Clusters registered with k8sCenter and how it reaches them.",
        content: <ClusterManager />,
      };
    case "/settings/users":
      return {
        title: "Users",
        description: "User accounts, how they sign in and their passkeys.",
        content: <UserManager />,
      };
    case "/settings/auth":
      return {
        title: "Authentication",
        description: "Sign-in providers, passkeys and client address proxies.",
        content: <AuthSettings />,
      };
    case "/settings/audit":
      return {
        title: "Audit log",
        description: "Recorded sign-ins, changes and sensitive actions.",
        content: <AuditLogViewer />,
      };
    default:
      return {
        title: "General settings",
        description: "Rubrik and Helm chart repositories.",
        content: <SettingsPage />,
      };
  }
}

export default function SettingsDashboard({
  currentPath,
}: {
  currentPath: string;
}) {
  const { title, description, content } = resolvePage(currentPath);
  return (
    <div>
      <PageHeader title={title} description={description} />
      {content}
    </div>
  );
}
