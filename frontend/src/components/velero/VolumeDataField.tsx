import { useCallback, useEffect, useRef, useState } from "react";
import { apiGet } from "@/lib/api.ts";
import type { VeleroStatus } from "@/lib/velero-types.ts";
import { WIZARD_INPUT_CLASS } from "@/lib/wizard-constants.ts";
import { useLatest } from "@/src/lib/use-latest.ts";

/**
 * How a Velero backup saves the data inside persistent volumes.
 *
 * - `fs-backup`: node-agent copies the files (spec.defaultVolumesToFsBackup).
 *   Works on any storage, but only for volumes a running pod mounts.
 * - `snapshot`: the volume provider takes a snapshot (spec.snapshotVolumes).
 *   Needs a VolumeSnapshotLocation or CSI snapshot support; without one,
 *   Velero skips every volume and reports no warning.
 * - `none`: only Kubernetes objects are saved.
 */
export type VolumeDataMethod = "fs-backup" | "snapshot" | "none";

/** The two Backup spec fields a method sets. Both are always sent. */
export function volumeDataFields(method: VolumeDataMethod): {
  snapshotVolumes: boolean;
  defaultVolumesToFsBackup: boolean;
} {
  return {
    snapshotVolumes: method === "snapshot",
    defaultVolumesToFsBackup: method === "fs-backup",
  };
}

/**
 * The method this cluster can actually use. A running node-agent wins, since
 * it works on any storage. Snapshots only when a snapshot location exists and
 * node-agent is not known to run. Otherwise file-system backup, and the field
 * warns when node-agent is missing, unknown, or the status could not be read.
 */
export function defaultVolumeDataMethod(
  status: VeleroStatus | null,
): VolumeDataMethod {
  if (status?.nodeAgent === true) return "fs-backup";
  if (status && status.vslCount > 0) return "snapshot";
  return "fs-backup";
}

/**
 * Why the chosen method may save no volume data here, or null. An unknown is
 * said out loud: a backup that silently holds no volume data is the failure
 * this field exists to prevent, so "cannot check" is never shown as "fine".
 */
export function volumeDataWarning(
  method: VolumeDataMethod,
  status: VeleroStatus | null,
  statusFailed = false,
): string | null {
  if (method === "none") return null;
  if (statusFailed) {
    return "Could not read Velero's status, so k8sCenter cannot check that this method will save volume data on this cluster.";
  }
  if (!status?.detected) return null;
  if (method === "fs-backup") {
    if (status.nodeAgent === false) {
      return "Velero's node-agent is not running on this cluster, so file-system backup has nothing to copy volume data with. Install or start node-agent, or choose snapshots if a snapshot location exists.";
    }
    if (status.nodeAgent === undefined) {
      return "k8sCenter cannot tell whether Velero's node-agent is running on this cluster. File-system backup needs it: without it, the backup holds no volume data.";
    }
  }
  if (method === "snapshot" && status.vslCount === 0) {
    return "This cluster has no volume snapshot location. Unless CSI snapshots are set up for Velero, it will skip every volume without a warning, and the backup will hold no volume data.";
  }
  return null;
}

const HELP: Record<VolumeDataMethod, string> = {
  "fs-backup":
    "Velero's node-agent copies the files of every volume a running pod mounts. Works on any storage, including NFS.",
  snapshot:
    "The storage provider snapshots each volume. Needs a volume snapshot location or CSI snapshot support.",
  none: "Only Kubernetes objects are saved. Restores will come back with empty volumes.",
};

/**
 * Reads /v1/velero/status once and adopts the method the cluster supports,
 * unless the choice is already settled. Call `touch` when the user picks a
 * method and before generating a preview: after either, a late status never
 * changes the method, so the form always matches the YAML the user reviewed.
 */
export function useVolumeDataDefault(adopt: (m: VolumeDataMethod) => void): {
  status: VeleroStatus | null;
  statusFailed: boolean;
  touch: () => void;
} {
  const [status, setStatus] = useState<VeleroStatus | null>(null);
  const [statusFailed, setStatusFailed] = useState(false);
  const touched = useRef(false);
  const adoptRef = useLatest(adopt);

  useEffect(() => {
    let live = true;
    apiGet<VeleroStatus>("/v1/velero/status")
      .then((resp) => {
        if (!live || !resp.data) return;
        setStatus(resp.data);
        if (!touched.current) {
          adoptRef.current(defaultVolumeDataMethod(resp.data));
        }
      })
      .catch(() => {
        if (live) setStatusFailed(true);
      });
    return () => {
      live = false;
    };
  }, []);

  const touch = useCallback(() => {
    touched.current = true;
  }, []);

  return { status, statusFailed, touch };
}

interface Props {
  id: string;
  value: VolumeDataMethod;
  status: VeleroStatus | null;
  /** The status request failed, so nothing about the cluster is known. */
  statusFailed?: boolean;
  onChange: (method: VolumeDataMethod) => void;
}

/** The "Volume data" choice shared by the backup and schedule wizards. */
export function VolumeDataField({
  id,
  value,
  status,
  statusFailed = false,
  onChange,
}: Props) {
  const warning = volumeDataWarning(value, status, statusFailed);
  return (
    <div>
      <label
        className="block text-sm font-medium text-text-primary mb-1"
        htmlFor={id}
      >
        Volume data
      </label>
      <select
        id={id}
        value={value}
        onChange={(e) => onChange(e.currentTarget.value as VolumeDataMethod)}
        className={WIZARD_INPUT_CLASS}
      >
        <option value="fs-backup">File-system backup (node-agent)</option>
        <option value="snapshot">Volume snapshots</option>
        <option value="none">Don't back up volume data</option>
      </select>
      <p className="text-xs text-text-muted mt-1">{HELP[value]}</p>
      {warning && (
        <p className="text-xs text-warning mt-1" role="alert">
          {warning}
        </p>
      )}
    </div>
  );
}
