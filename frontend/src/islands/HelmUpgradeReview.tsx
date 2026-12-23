import { useEffect, useRef, useState } from "react";
import { ApiError, apiGet, apiPost, errorExtra } from "@/lib/api.ts";
import {
  type HelmUpgradePreview,
  type HelmUpgradeVersions,
  type HelmWriteAccepted,
  helmErrorMessage,
} from "@/lib/helm-types.ts";
import {
  DiffSection,
  HelmReviewDialog,
} from "@/src/components/HelmReviewDialog.tsx";
import YamlEditor from "./YamlEditor.tsx";

interface Props {
  namespace: string;
  name: string;
  /** The release's current revision. */
  revision: number;
  currentVersion: string;
  onClose: () => void;
  /** Called with the revision being replaced and the target version. */
  onStarted: (replaced: number, version: string) => void;
  /** A 409 means the release moved; the page should reload it. */
  onConflict?: () => void;
}

export default function HelmUpgradeReview({
  namespace,
  name,
  revision,
  currentVersion,
  onClose,
  onStarted,
  onConflict,
}: Props) {
  const [versions, setVersions] = useState<string[] | null>(null);
  const [version, setVersion] = useState("");
  const [lastPreview, setLastPreview] = useState<HelmUpgradePreview | null>(
    null,
  );
  const [text, setText] = useState("");
  const [previewedText, setPreviewedText] = useState("");
  const [editable, setEditable] = useState(false);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const seq = useRef(0);
  // Set once the user edits: from then on the text is sent as typed.
  const touched = useRef(false);
  const base = `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;

  const fail = (err: unknown, fallback: string) => {
    setError(helmErrorMessage(err, fallback));
    if (err instanceof ApiError && err.status === 409) onConflict?.();
  };

  // biome-ignore lint/correctness/useExhaustiveDependencies: loaded once per release
  useEffect(() => {
    let stale = false;
    apiGet<HelmUpgradeVersions>(`${base}/versions`)
      .then((res) => {
        if (stale) return;
        const list = res.data.versions ?? [];
        setVersions(list);
        setVersion(list[0] ?? "");
      })
      .catch((err) => !stale && fail(err, "Failed to list chart versions"));
    return () => {
      stale = true;
    };
  }, [base]);

  // `values` undefined keeps the release's current values (a new version);
  // a string previews exactly that text.
  const run = async (values?: string) => {
    const mine = ++seq.current;
    setLoading(true);
    setError(null);
    try {
      const res = await apiPost<HelmUpgradePreview>(
        `${base}/upgrade/preview`,
        values === undefined ? { version } : { version, values },
      );
      if (mine !== seq.current) return;
      // Kept under the version asked for: the chart may write it "v1.2.3".
      setLastPreview({ ...res.data, toVersion: version });
      if (values === undefined) setText(res.data.values);
      setPreviewedText(values ?? res.data.values);
      setEditable(true);
    } catch (err) {
      if (mine !== seq.current) return;
      // The version's last good preview and the edited text stay on screen.
      fail(err, "Failed to preview the upgrade");
      // A chart that refused sends the current values, so they can be changed.
      const current =
        err instanceof ApiError ? errorExtra(err, "values") : undefined;
      if (values === undefined && current !== undefined) {
        setLastPreview(null); // it was made with other values than the text now shown
        setText(current);
        setPreviewedText(current);
        setEditable(true);
      }
    } finally {
      if (mine === seq.current) setLoading(false);
    }
  };

  // biome-ignore lint/correctness/useExhaustiveDependencies: a new version re-previews with the release's own values
  useEffect(() => {
    // An edit is previewed as typed, so choosing a version never discards it.
    if (version) run(touched.current ? text : undefined);
    return () => {
      seq.current++;
    };
  }, [version]);

  // Another version's preview is neither shown nor confirmed.
  const preview = lastPreview?.toVersion === version ? lastPreview : null;
  const edited = text !== previewedText;

  const confirm = async () => {
    if (!preview) return;
    setBusy(true);
    setError(null);
    try {
      const res = await apiPost<HelmWriteAccepted>(`${base}/upgrade`, {
        version,
        values: text,
        expectRevision: preview.revision,
        chartDigest: preview.chartDigest,
      });
      onStarted(res.data?.revision ?? revision, version);
    } catch (err) {
      fail(err, "Failed to start the upgrade");
      setBusy(false);
    }
  };

  return (
    <HelmReviewDialog
      title={`Upgrade ${name}`}
      confirmLabel={`Upgrade to ${version}`}
      confirmDisabled={!preview || edited || loading || busy}
      error={error}
      onConfirm={confirm}
      onClose={() => !busy && onClose()}
    >
      {versions?.length === 0 && (
        <p className="mb-4 text-sm text-text-muted">
          The source publishes no stable versions of this chart.
        </p>
      )}
      {versions && versions.length > 0 && (
        <div className="mb-4">
          <label
            htmlFor="helm-upgrade-version"
            className="block text-xs text-text-muted mb-1"
          >
            Version (now {currentVersion})
          </label>
          <select
            id="helm-upgrade-version"
            value={version}
            onChange={(e) => setVersion(e.currentTarget.value)}
            className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
          >
            {versions.map((v) => (
              <option key={v} value={v}>
                {v}
              </option>
            ))}
          </select>
        </div>
      )}
      {loading && <p className="mb-3 text-sm text-text-muted">Loading…</p>}
      {editable && (
        <>
          <h4 className="mb-1 text-sm font-medium text-text-primary">
            Edit values
          </h4>
          <YamlEditor
            value={text}
            onChange={(v) => {
              touched.current = true;
              setText(v);
            }}
            height="220px"
          />
          <button
            type="button"
            disabled={!edited || loading}
            onClick={() => run(text)}
            className="mt-2 mb-4 rounded-md border border-border-primary px-3 py-1.5 text-sm font-medium text-text-secondary hover:bg-hover disabled:opacity-50"
          >
            Preview again
          </button>
        </>
      )}
      {preview && (
        <>
          {preview.changelog && (
            <section className="mb-4">
              <h4 className="mb-1 text-sm font-medium text-text-primary">
                Changelog
              </h4>
              <p className="whitespace-pre-wrap text-sm text-text-secondary">
                {preview.changelog}
              </p>
              {/^https?:\/\//i.test(preview.home) && (
                <a
                  href={preview.home}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="text-sm text-brand hover:underline"
                >
                  Chart home page
                </a>
              )}
            </section>
          )}
          <p className="mb-2 text-xs text-text-muted">
            Secret values are masked in the manifest diff.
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
      )}
    </HelmReviewDialog>
  );
}
