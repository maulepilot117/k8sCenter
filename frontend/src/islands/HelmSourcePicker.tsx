import { useEffect, useRef, useState } from "react";
import { apiGet, apiPut } from "@/lib/api.ts";
import {
  type HelmRepositoryOption,
  type HelmSearchResult,
  type HelmSourceCandidate,
  type HelmTracking,
  helmErrorMessage,
} from "@/lib/helm-types.ts";

const SEARCH_DEBOUNCE_MS = 400;

interface Choice {
  kind: "artifacthub" | "repo" | "repository" | "oci";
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
  const [tab, setTab] = useState<"hub" | "repository">("hub");
  const [repos, setRepos] = useState<HelmRepositoryOption[]>([]);
  const [repoError, setRepoError] = useState<string | null>(null);
  const [repoId, setRepoId] = useState<number | null>(null);
  const [oci, setOci] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const dialogRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  // Same pattern as ConfirmDialog: a document-level Escape, focus moved in on
  // open and handed back to whatever opened the dialog on close.
  useEffect(() => {
    const opener = document.activeElement as HTMLElement | null;
    searchRef.current?.focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCloseRef.current();
    };
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("keydown", onKey);
      opener?.focus();
    };
  }, []);

  const trapTab = (e: React.KeyboardEvent) => {
    if (e.key !== "Tab") return;
    const els = Array.from(
      dialogRef.current?.querySelectorAll<HTMLElement>(
        "input:not([disabled]), button:not([disabled])",
      ) ?? [],
    );
    if (els.length === 0) return;
    const first = els[0];
    const last = els[els.length - 1];
    if (e.shiftKey && document.activeElement === first) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && document.activeElement === last) {
      e.preventDefault();
      first.focus();
    }
  };

  useEffect(() => {
    let stale = false;
    apiGet<HelmRepositoryOption[]>("/v1/helm/repositories")
      .then((res) => {
        if (!stale) setRepos(Array.isArray(res.data) ? res.data : []);
      })
      .catch((err) => {
        if (!stale)
          setRepoError(helmErrorMessage(err, "Could not load repositories"));
      });
    return () => {
      stale = true;
    };
  }, []);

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
          setSearchError(helmErrorMessage(err, "Artifact Hub search failed"));
        });
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [query]);

  // A hit that is already a stored candidate would be a second radio for it.
  const searchResults = results.filter(
    (r) => !candidates.some((c) => c.ref === r.ref),
  );
  // A pick counts only while its radio is on screen: a new query can hide it.
  const shownPick =
    picked &&
    (candidates.some((c) => c.ref === picked) ||
      searchResults.some((r) => r.ref === picked))
      ? picked
      : null;
  const trimmedUrl = url.trim();
  const trimmedOci = oci.trim();
  // The last path segment must not carry a tag or digest; the server checks too.
  const ociInvalid =
    trimmedOci !== "" &&
    (!/^oci:\/\/[^\s/]+\/\S+$/i.test(trimmedOci) ||
      trimmedOci.includes("@") ||
      /:[^/]*$/.test(trimmedOci.replace(/^oci:\/\/[^/]*/i, "")));
  const hubChoice: Choice | null = trimmedUrl
    ? { kind: "repo", ref: trimmedUrl }
    : shownPick
      ? { kind: "artifacthub", ref: shownPick }
      : null;
  const repoChoice: Choice | null = trimmedOci
    ? { kind: "oci", ref: trimmedOci }
    : repoId !== null && repos.some((r) => r.id === repoId)
      ? { kind: "repository", ref: String(repoId) }
      : null;
  const choice = tab === "hub" ? hubChoice : repoChoice;
  // Only the basic shape here; the server does the real SSRF check.
  const urlInvalid = trimmedUrl !== "" && !/^https?:\/\/\S+$/i.test(trimmedUrl);

  const invalid = tab === "hub" ? urlInvalid : ociInvalid;

  const save = async () => {
    if (!choice || invalid) return;
    setSaving(true);
    setError(null);
    try {
      const res = await apiPut<HelmTracking>(
        `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/source`,
        choice,
      );
      onSaved(res.data);
    } catch (err) {
      setError(helmErrorMessage(err, "Failed to save the source"));
      setSaving(false);
    }
  };

  const radio = (
    ref: string,
    label: string,
    detail: string,
    verified: boolean,
  ) => (
    <label
      key={ref}
      className="flex items-center gap-2 rounded-md px-2 py-1.5 text-sm text-text-primary hover:bg-hover cursor-pointer"
    >
      <input
        type="radio"
        name="helm-source"
        checked={!trimmedUrl && shownPick === ref}
        onChange={() => {
          setPicked(ref);
          setUrl("");
        }}
      />
      <span className="font-mono">{label}</span>
      <span className="text-text-muted">{detail}</span>
      {verified && (
        <span className="rounded px-1.5 py-0.5 text-xs font-medium bg-success-dim text-success">
          Verified
        </span>
      )}
    </label>
  );

  return (
    <div
      className="glass-scrim fixed inset-0 z-50 flex items-center justify-center"
      onClick={onClose}
    >
      <div
        ref={dialogRef}
        onKeyDown={trapTab}
        role="dialog"
        aria-modal="true"
        aria-label="Choose a chart source"
        className="glass-elevated w-full max-w-lg rounded-2xl p-6 max-h-[90vh] overflow-y-auto"
        onClick={(e) => e.stopPropagation()}
      >
        <h3 className="text-lg font-semibold text-text-primary mb-4">
          Choose a chart source
        </h3>

        <div role="tablist" className="mb-4 flex gap-2">
          {(
            [
              ["hub", "Artifact Hub"],
              ["repository", "Repository"],
            ] as const
          ).map(([id, label]) => (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={tab === id}
              onClick={() => setTab(id)}
              className={`cursor-pointer rounded-md px-3 py-1.5 text-sm font-medium ${
                tab === id
                  ? "bg-accent text-(--bg-base)"
                  : "text-text-secondary hover:bg-hover"
              }`}
            >
              {label}
            </button>
          ))}
        </div>

        {tab === "hub" ? (
          <>
            {candidates.length > 0 && (
              <fieldset className="mb-4">
                <legend className="text-xs text-text-muted mb-1">
                  Possible matches
                </legend>
                {candidates.map((c) =>
                  radio(c.ref, c.ref, c.publisher, c.verified),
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
                ref={searchRef}
                type="text"
                value={query}
                onChange={(e) => setQuery(e.currentTarget.value)}
                className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
              />
              {searchError && (
                <p className="mt-1 text-xs text-warning">{searchError}</p>
              )}
              <fieldset className="mt-1 max-h-40 overflow-y-auto">
                <legend className="sr-only">Artifact Hub results</legend>
                {searchResults.map((r) =>
                  radio(
                    r.ref,
                    r.ref,
                    `${r.repo.displayName} ${r.version}`,
                    r.repo.verified,
                  ),
                )}
              </fieldset>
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
                <p className="mt-1 text-xs text-error">
                  Enter an http:// or https:// URL.
                </p>
              )}
              {/^http:\/\//i.test(trimmedUrl) && (
                <p className="mt-1 text-xs text-warning">
                  Plain HTTP repositories need egress on port 80, which the
                  default NetworkPolicy does not allow.
                </p>
              )}
            </div>
          </>
        ) : (
          <>
            <fieldset className="mb-4">
              <legend className="text-xs text-text-muted mb-1">
                Repositories added in Settings
              </legend>
              {repoError && <p className="text-xs text-warning">{repoError}</p>}
              {!repoError && repos.length === 0 && (
                <p className="text-xs text-text-muted">
                  No repositories yet. An admin adds them under Settings.
                </p>
              )}
              {repos.map((r) => (
                <label
                  key={r.id}
                  className="flex items-center gap-2 rounded-md px-2 py-1.5 text-sm text-text-primary hover:bg-hover cursor-pointer"
                >
                  <input
                    type="radio"
                    name="helm-repository"
                    checked={!trimmedOci && repoId === r.id}
                    onChange={() => {
                      setRepoId(r.id);
                      setOci("");
                    }}
                  />
                  <span className="font-mono">{r.name}</span>
                  <span className="text-text-muted">{r.url}</span>
                </label>
              ))}
            </fieldset>
            <div className="mb-4">
              <label
                htmlFor="helm-oci-ref"
                className="block text-xs text-text-muted mb-1"
              >
                OCI reference
              </label>
              <input
                id="helm-oci-ref"
                type="text"
                value={oci}
                placeholder="oci://registry.example.com/charts/name"
                onChange={(e) => setOci(e.currentTarget.value)}
                className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
              />
              {ociInvalid && (
                <p className="mt-1 text-xs text-error">
                  Enter oci://host/path/chart without a tag or digest.
                </p>
              )}
            </div>
          </>
        )}

        {error && <p className="mb-3 text-sm text-error">{error}</p>}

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
            disabled={!choice || invalid || saving}
            onClick={save}
            className="cursor-pointer rounded-md bg-accent px-4 py-2 text-sm font-medium text-(--bg-base) disabled:opacity-50"
          >
            {saving ? "Saving..." : "Save"}
          </button>
        </div>
      </div>
    </div>
  );
}
