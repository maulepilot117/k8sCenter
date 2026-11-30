/** New restore: where to restore from (the Restores page).
 *
 * A Velero restore starts from a backup in the Velero restore wizard. A
 * Rubrik restore starts from one of a namespace's snapshots, in the Rubrik
 * namespace panel's snapshot list, which holds the restore dialog. So this
 * only asks which provider and, for Rubrik, which namespace, then hands over.
 *
 * The Rubrik namespaces offered are those the server says the user may
 * restore into (the namespace row's canRestore flag, which already folds in
 * the writes setting and the user's grants); the restore re-checks them.
 */

import { useId, useState } from "react";
import { Modal } from "@/components/rubrik/RubrikWriteDialogs.tsx";
import { Button } from "@/components/ui/Button.tsx";

export type RestoreSource =
  | { provider: "velero" }
  | { provider: "rubrik"; namespace: string };

export function RestoreSourceDialog({
  veleroAvailable,
  rubrikNamespaces,
  onChoose,
  onClose,
}: {
  /** Velero is installed and its backups can be read here. */
  veleroAvailable: boolean;
  /** The namespaces a Rubrik snapshot may be restored for. */
  rubrikNamespaces: string[];
  onChoose: (source: RestoreSource) => void;
  onClose: () => void;
}) {
  const name = useId();
  const rubrikAvailable = rubrikNamespaces.length > 0;
  const [provider, setProvider] = useState<"velero" | "rubrik">(
    veleroAvailable ? "velero" : "rubrik",
  );
  const [namespace, setNamespace] = useState(rubrikNamespaces[0] ?? "");

  const ready =
    provider === "velero"
      ? veleroAvailable
      : rubrikAvailable && rubrikNamespaces.includes(namespace);

  return (
    <Modal
      title="New restore"
      onClose={onClose}
      footer={
        <>
          <Button type="button" variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="primary"
            disabled={!ready}
            onClick={() =>
              onChoose(
                provider === "velero"
                  ? { provider: "velero" }
                  : { provider: "rubrik", namespace },
              )
            }
          >
            Continue
          </Button>
        </>
      }
    >
      <fieldset className="m-0 flex flex-col gap-2 border-0 p-0">
        <legend className="mb-1 text-sm font-medium text-text-primary">
          Restore from
        </legend>
        <label className="flex items-start gap-2 text-sm text-text-primary">
          <input
            type="radio"
            name={name}
            value="velero"
            checked={provider === "velero"}
            disabled={!veleroAvailable}
            onChange={() => setProvider("velero")}
          />
          <span>
            A Velero backup
            {!veleroAvailable && (
              <span className="block text-xs text-text-muted">
                Velero is not installed here, or you may not list its backups.
              </span>
            )}
          </span>
        </label>
        <label className="flex items-start gap-2 text-sm text-text-primary">
          <input
            type="radio"
            name={name}
            value="rubrik"
            checked={provider === "rubrik"}
            disabled={!rubrikAvailable}
            onChange={() => setProvider("rubrik")}
          />
          <span>A Rubrik snapshot</span>
        </label>
      </fieldset>
      {provider === "rubrik" && rubrikAvailable && (
        <label className="flex flex-col gap-1 text-sm text-text-primary">
          Namespace
          <select
            className="rounded-md border border-border-subtle bg-surface px-2 py-1.5 text-sm text-text-primary"
            value={namespace}
            onChange={(e) => setNamespace(e.currentTarget.value)}
          >
            {rubrikNamespaces.map((ns) => (
              <option key={ns} value={ns}>
                {ns}
              </option>
            ))}
          </select>
          <span className="text-xs text-text-muted">
            The next step lists the namespace's snapshots; pick one to restore.
          </span>
        </label>
      )}
    </Modal>
  );
}
