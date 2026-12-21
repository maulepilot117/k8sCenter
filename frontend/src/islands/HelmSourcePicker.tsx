import { useEffect, useState } from "react";
import { ApiError, apiGet, apiPut } from "@/lib/api.ts";
import type {
  HelmSearchResult,
  HelmSourceCandidate,
  HelmTracking,
} from "@/lib/helm-types.ts";

const SEARCH_DEBOUNCE_MS = 400;

interface Choice {
  kind: "artifacthub" | "repo";
  ref: string;
}

interface Props {
  namespace: string;
  name: string;
  chart: string;
  candidates: HelmSourceCandidate[];
  onSaved: (tracking: HelmTracking) => void;
  onClose: () => void;
}

export default function HelmSourcePicker({
  namespace,
  name,
  chart,
  candidates,
  onSaved,
  onClose,
}: Props) {
  const [picked, setPicked] = useState<string | null>(null);
  const [url, setUrl] = useState("");
  const [query, setQuery] = useState(chart);
  const [results, setResults] = useState<HelmSearchResult[]>([]);
  const [searchError, setSearchError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const q = query.trim();
    if (!q) {
      setResults([]);
      setSearchError(null);
      return;
    }
    // Cleanup runs on every keystroke, so a response for an older query is
    // dropped whether it is still debounced or already in flight.
    let stale = false;
    const timer = setTimeout(() => {
      apiGet<HelmSearchResult[]>(
        `/v1/helm/artifacthub/search?chart=${encodeURIComponent(q)}`,
      )
        .then((res) => {
          if (stale) return;
          setResults(Array.isArray(res.data) ? res.data : []);
          setSearchError(null);
        })
        .catch((err) => {
          if (stale) return;
          setResults([]);
          setSearchError(
            err instanceof Error ? err.message : "Artifact Hub search failed",
          );
        });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [query]);

  const trimmedUrl = url.trim();
  const choice: Choice | null = trimmedUrl
    ? { kind: "repo", ref: trimmedUrl }
    : picked
      ? { kind: "artifacthub", ref: picked }
      : null;
  // Only the basic shape here; the server does the real SSRF check.
  const urlInvalid = trimmedUrl !== "" && !/^https?:\/\/\S+$/i.test(trimmedUrl);

  const save = async () => {
    if (!choice || urlInvalid) return;
    setSaving(true);
    setError(null);
    try {
      const res = await apiPut<HelmTracking>(
        `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/source`,
        choice,
      );
      onSaved(res.data);
    } catch (err) {
      setError(
        err instanceof ApiError || err instanceof Error
          ? err.message
          : "Failed to save the source",
      );
      setSaving(false);
    }
  };

  const radio = (ref: string, label: string, detail: string) => (
    <label
      key={ref}
      className="flex items-center gap-2 rounded-md px-2 py-1.5 text-sm text-text-primary hover:bg-hover cursor-pointer"
    >
      <input
        type="radio"
        name="helm-source"
        checked={!trimmedUrl && picked === ref}
        onChange={() => {
          setPicked(ref);
          setUrl("");
        }}
      />
      <span className="font-mono">{label}</span>
      <span className="text-text-muted">{detail}</span>
    </label>
  );

  return (
    <div
      className="glass-scrim fixed inset-0 z-50 flex items-center justify-center"
      onClick={onClose}
      onKeyDown={(e) => e.key === "Escape" && onClose()}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-label="Choose a chart source"
        className="glass-elevated w-full max-w-lg rounded-2xl p-6 max-h-[90vh] overflow-y-auto"
        onClick={(e) => e.stopPropagation()}
      >
        <h3 className="text-lg font-semibold text-text-primary mb-4">
          Choose a chart source
        </h3>

        {candidates.length > 0 && (
          <fieldset className="mb-4">
            <legend className="text-xs text-text-muted mb-1">
              Possible matches
            </legend>
            {candidates.map((c) =>
              radio(
                c.ref,
                c.ref,
                `${c.publisher}${c.verified ? " (verified)" : ""}`,
              ),
            )}
          </fieldset>
        )}

        <div className="mb-4">
          <label
            htmlFor="helm-ah-search"
            className="block text-xs text-text-muted mb-1"
          >
            Search Artifact Hub
          </label>
          <input
            id="helm-ah-search"
            type="text"
            value={query}
            onChange={(e) => setQuery(e.currentTarget.value)}
            className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
          />
          {searchError && (
            <p className="mt-1 text-xs" style={{ color: "var(--warning)" }}>
              {searchError}
            </p>
          )}
          <div className="mt-1 max-h-40 overflow-y-auto">
            {results.map((r) =>
              radio(
                r.ref,
                r.ref,
                `${r.repo.displayName}${r.repo.verified ? " (verified)" : ""} ${r.version}`,
              ),
            )}
          </div>
        </div>

        <div className="mb-4">
          <label
            htmlFor="helm-repo-url"
            className="block text-xs text-text-muted mb-1"
          >
            Repository URL
          </label>
          <input
            id="helm-repo-url"
            type="text"
            value={url}
            placeholder="https://charts.example.com"
            onChange={(e) => setUrl(e.currentTarget.value)}
            className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
          />
          {urlInvalid && (
            <p className="mt-1 text-xs" style={{ color: "var(--error)" }}>
              Enter an http:// or https:// URL.
            </p>
          )}
        </div>

        {error && (
          <p className="mb-3 text-sm" style={{ color: "var(--error)" }}>
            {error}
          </p>
        )}

        <div className="flex justify-end gap-3">
          <button
            type="button"
            onClick={onClose}
            className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
          >
            Cancel
          </button>
          <button
            type="button"
            disabled={!choice || urlInvalid || saving}
            onClick={save}
            className="cursor-pointer rounded-md px-4 py-2 text-sm font-medium disabled:opacity-50"
            style={{ background: "var(--accent)", color: "var(--bg-base)" }}
          >
            {saving ? "Saving..." : "Save"}
          </button>
        </div>
      </div>
    </div>
  );
}
