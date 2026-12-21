import { useState } from "react";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ApiError, apiPost } from "@/lib/api.ts";
import { helmErrorMessage } from "@/lib/helm-types.ts";
import { showToast } from "@/src/lib/toast-store.ts";

interface Props {
  namespace: string;
  name: string;
  /** The revision on screen; the server refuses if the release moved. */
  revision: number;
  onClose: () => void;
  onStarted: () => void;
  /** A 409 means the release moved or is busy; the page should reload it. */
  onConflict?: () => void;
}

export default function HelmUninstall({
  namespace,
  name,
  revision,
  onClose,
  onStarted,
  onConflict,
}: Props) {
  const [busy, setBusy] = useState(false);

  const confirm = async () => {
    setBusy(true);
    try {
      await apiPost(
        `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/uninstall`,
        { expectRevision: revision },
      );
      onStarted();
    } catch (err) {
      showToast(
        helmErrorMessage(err, "Failed to start the uninstall"),
        "error",
      );
      if (err instanceof ApiError && err.status === 409) onConflict?.();
      onClose();
    }
  };

  return (
    <ConfirmDialog
      title={`Uninstall ${name}`}
      message="CustomResourceDefinitions and PersistentVolumeClaims usually survive an uninstall; remove them separately if you no longer need them."
      confirmLabel="Uninstall"
      danger
      typeToConfirm={name}
      loading={busy}
      onConfirm={confirm}
      onCancel={() => !busy && onClose()}
    />
  );
}
