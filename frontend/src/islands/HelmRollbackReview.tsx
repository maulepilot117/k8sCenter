import { useEffect, useState } from "react";
import { ApiError, apiPost } from "@/lib/api.ts";
import {
  type HelmRollbackPreview,
  type HelmWriteAccepted,
  helmErrorMessage,
} from "@/lib/helm-types.ts";
import {
  DiffSection,
  HelmReviewDialog,
} from "@/src/components/HelmReviewDialog.tsx";

interface Props {
  namespace: string;
  name: string;
  /** The release's current revision. */
  revision: number;
  /** The revision to roll back to. */
  target: number;
  onClose: () => void;
  /** Called with the revision being replaced, to poll past. */
  onStarted: (replaced: number) => void;
  /** A 409 means the release moved; the page should reload it. */
  onConflict?: () => void;
}

export default function HelmRollbackReview({
  namespace,
  name,
  revision,
  target,
  onClose,
  onStarted,
  onConflict,
}: Props) {
  const [preview, setPreview] = useState<HelmRollbackPreview | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const base = `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;

  // biome-ignore lint/correctness/useExhaustiveDependencies: previewed once per target
  useEffect(() => {
    let stale = false;
    apiPost<HelmRollbackPreview>(`${base}/rollback/preview`, {
      revision: target,
    })
      .then((res) => !stale && setPreview(res.data))
      .catch((err) => {
        if (stale) return;
        setError(helmErrorMessage(err, "Failed to preview the rollback"));
        if (err instanceof ApiError && err.status === 409) onConflict?.();
      });
    return () => {
      stale = true;
    };
  }, [base, target]);

  const confirm = async () => {
    if (!preview) return;
    setBusy(true);
    setError(null);
    try {
      const res = await apiPost<HelmWriteAccepted>(`${base}/rollback`, {
        revision: target,
        expectRevision: preview.fromRevision,
      });
      onStarted(res.data?.revision ?? revision);
    } catch (err) {
      setError(helmErrorMessage(err, "Failed to start the rollback"));
      if (err instanceof ApiError && err.status === 409) onConflict?.();
      setBusy(false);
    }
  };

  return (
    <HelmReviewDialog
      title={`Roll back ${name}`}
      confirmLabel={`Roll back to revision ${target}`}
      confirmDisabled={!preview || busy}
      error={error}
      onConfirm={confirm}
      onClose={() => !busy && onClose()}
    >
      {preview ? (
        <>
          <p className="mb-3 text-sm text-text-secondary">
            Revision {preview.fromRevision} ({preview.fromVersion}) to revision{" "}
            {preview.toRevision} ({preview.toVersion}). Secret values are masked
            in the manifest diff.
          </p>
          <DiffSection
            title="Values"
            diff={preview.valuesDiff}
            truncated={preview.valuesDiffTruncated}
          />
          <DiffSection
            title="Rendered manifests"
            diff={preview.manifestDiff}
            truncated={preview.manifestDiffTruncated}
          />
        </>
      ) : (
        !error && <p className="mb-4 text-sm text-text-muted">Loading...</p>
      )}
    </HelmReviewDialog>
  );
}
