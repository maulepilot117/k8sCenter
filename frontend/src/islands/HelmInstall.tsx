import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ColorBadge } from "@/components/ui/ColorBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { ApiError, apiGet, apiPost } from "@/lib/api.ts";
import {
  type HelmChartDefaults,
  type HelmChartSource,
  type HelmInstallPreview,
  type HelmRepositoryOption,
  type HelmSearchResult,
  helmErrorMessage,
  helmReleaseHref,
} from "@/lib/helm-types.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import YamlEditor from "./YamlEditor.tsx";

const DEBOUNCE_MS = 400;

const KINDS = [
  ["artifacthub", "Artifact Hub"],
  ["repository", "Repository from Settings"],
  ["repo", "Public repository URL"],
  ["oci", "OCI registry"],
] as const;

const input =
  "w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary";
const label = "block text-xs text-text-muted mb-1";

function Field({
  id,
  text,
  children,
}: {
  id: string;
  text: string;
  children: React.ReactNode;
}) {
  return (
    <div className="mb-4">
      <label htmlFor={id} className={label}>
        {text}
      </label>
      {children}
    </div>
  );
}

export default function HelmInstall() {
  const [kind, setKind] = useState<HelmChartSource["kind"]>("artifacthub");
  const [query, setQuery] = useState("");
  const [results, setResults] = useState<HelmSearchResult[]>([]);
  const [searchError, setSearchError] = useState<string | null>(null);
  const [ahRef, setAhRef] = useState("");
  // null until the list answers.
  const [repos, setRepos] = useState<HelmRepositoryOption[] | null>(null);
  const [reposError, setReposError] = useState<string | null>(null);
  const [repoId, setRepoId] = useState("");
  const [url, setUrl] = useState("");
  const [chart, setChart] = useState("");
  const [versions, setVersions] = useState<string[] | null>(null);
  const [versionsError, setVersionsError] = useState<string | null>(null);
  const [version, setVersion] = useState("");
  const [about, setAbout] = useState<HelmChartDefaults | null>(null);
  const [text, setText] = useState("");
  const [namespaces] = useNamespaces();
  const [namespace, setNamespace] = useState(DEFAULT_NAMESPACE);
  const [name, setName] = useState<string | null>(null);
  const [preview, setPreview] = useState<HelmInstallPreview | null>(null);
  const [previewedKey, setPreviewedKey] = useState("");
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const seq = useRef(0);

  useAdoptSelectedNamespace(setNamespace);

  const source: HelmChartSource | null =
    kind === "artifacthub"
      ? ahRef
        ? { kind, ref: ahRef, chart: ahRef.split("/")[1] ?? "" }
        : null
      : (kind === "repository" ? repoId : url.trim()) && chart.trim()
        ? {
            kind,
            ref: kind === "repository" ? repoId : url.trim(),
            chart: chart.trim(),
          }
        : null;
  const sourceKey = source ? JSON.stringify(source) : "";
  // The release name follows the chart until the user types one.
  const releaseName = name ?? source?.chart ?? "";
  const inputs = {
    namespace,
    name: releaseName,
    source,
    version,
    values: text,
  };
  const inputsKey = JSON.stringify(inputs);

  useEffect(() => {
    let stale = false;
    apiGet<HelmRepositoryOption[]>("/v1/helm/repositories")
      .then(
        (res) => !stale && setRepos(Array.isArray(res.data) ? res.data : []),
      )
      .catch((err) => {
        // The other source kinds still work.
        if (!stale)
          setReposError(helmErrorMessage(err, "Could not load repositories"));
      });
    return () => {
      stale = true;
    };
  }, []);

  useEffect(() => {
    const q = query.trim();
    if (kind !== "artifacthub" || !q) {
      setResults([]);
      setSearchError(null);
      return;
    }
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
    }, DEBOUNCE_MS);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [kind, query]);

  // A new source lists its versions, newest first, and picks the newest.
  useEffect(() => {
    setVersions(null);
    setVersionsError(null);
    setVersion("");
    if (!sourceKey) return;
    let stale = false;
    const timer = setTimeout(() => {
      apiPost<{ versions: string[] }>("/v1/helm/charts/versions", {
        source: JSON.parse(sourceKey),
      })
        .then((res) => {
          if (stale) return;
          const list = res.data.versions ?? [];
          setVersions(list);
          setVersion(list[0] ?? "");
        })
        .catch((err) => {
          if (!stale) {
            setVersionsError(
              helmErrorMessage(err, "Failed to list chart versions"),
            );
          }
        });
    }, DEBOUNCE_MS);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [sourceKey]);

  // A new version starts the values over from the chart's own; nothing from
  // the previous chart survives, not its values and not its error.
  useEffect(() => {
    setAbout(null);
    setText("");
    setError(null);
    if (!sourceKey || !version) return;
    let stale = false;
    apiPost<HelmChartDefaults>("/v1/helm/charts/defaults", {
      source: JSON.parse(sourceKey),
      version,
    })
      .then((res) => {
        if (stale) return;
        setAbout(res.data);
        setText(res.data.values);
      })
      .catch(
        (err) =>
          !stale && setError(helmErrorMessage(err, "Failed to load the chart")),
      );
    return () => {
      stale = true;
    };
  }, [sourceKey, version]);

  const runPreview = async () => {
    const mine = ++seq.current;
    const key = inputsKey;
    setLoading(true);
    setError(null);
    try {
      const res = await apiPost<HelmInstallPreview>(
        "/v1/helm/install/preview",
        inputs,
      );
      if (mine !== seq.current) return;
      setPreview(res.data);
      setPreviewedKey(key);
    } catch (err) {
      if (mine === seq.current)
        setError(helmErrorMessage(err, "Failed to preview the install"));
    } finally {
      if (mine === seq.current) setLoading(false);
    }
  };

  const install = async () => {
    if (!preview) return;
    setBusy(true);
    setError(null);
    try {
      await apiPost("/v1/helm/install", {
        ...inputs,
        chartDigest: preview.chartDigest,
      });
      globalThis.location.assign(
        `${helmReleaseHref(namespace, releaseName)}?installing=1`,
      );
    } catch (err) {
      setError(helmErrorMessage(err, "Failed to start the install"));
      // The chart moved since the preview: only a new preview can install it.
      if (err instanceof ApiError && err.reason === "chart_changed") {
        setPreview(null);
      }
      setBusy(false);
    }
  };

  const ready = !!source && !!version && !!releaseName;
  const matches = !!preview && previewedKey === inputsKey;
  const nsOptions = namespaces.includes(namespace)
    ? namespaces
    : [namespace, ...namespaces];

  return (
    <div className="max-w-3xl">
      <div className="mb-4">
        <a href="/helm" className="text-sm text-brand hover:underline">
          Back to Helm releases
        </a>
      </div>
      <PageHeader title="Install chart" />

      <Field id="helm-install-kind" text="Source">
        <select
          id="helm-install-kind"
          value={kind}
          onChange={(e) =>
            setKind(e.currentTarget.value as HelmChartSource["kind"])
          }
          className={input}
        >
          {KINDS.map(([k, l]) => (
            <option key={k} value={k}>
              {l}
            </option>
          ))}
        </select>
      </Field>

      {kind === "artifacthub" && (
        <Field id="helm-install-search" text="Search Artifact Hub">
          <input
            id="helm-install-search"
            type="text"
            value={query}
            onChange={(e) => setQuery(e.currentTarget.value)}
            className={input}
          />
          {searchError && (
            <p className="mt-1 text-xs text-warning">{searchError}</p>
          )}
          <fieldset className="mt-1 max-h-48 overflow-y-auto">
            <legend className="sr-only">Artifact Hub results</legend>
            {results.map((r) => (
              <label
                key={r.ref}
                className="flex items-center gap-2 rounded-md px-2 py-1.5 text-sm text-text-primary hover:bg-hover cursor-pointer"
              >
                <input
                  type="radio"
                  name="helm-install-package"
                  checked={ahRef === r.ref}
                  onChange={() => setAhRef(r.ref)}
                />
                <span className="font-mono">{r.ref}</span>
                <span className="text-text-muted">
                  {r.repo.displayName} {r.version}
                </span>
                {r.repo.verified && (
                  <ColorBadge label="Verified" color="var(--success)" />
                )}
              </label>
            ))}
          </fieldset>
        </Field>
      )}

      {kind === "repository" && (
        <Field id="helm-install-repository" text="Repository">
          <select
            id="helm-install-repository"
            value={repoId}
            onChange={(e) => setRepoId(e.currentTarget.value)}
            className={input}
          >
            <option value="">
              {repos?.length
                ? "Choose a repository"
                : repos
                  ? "No repositories yet"
                  : reposError
                    ? "Repositories unavailable"
                    : "Loading repositories…"}
            </option>
            {repos?.map((r) => (
              <option key={r.id} value={String(r.id)}>
                {r.name} ({r.url})
              </option>
            ))}
          </select>
          {reposError && (
            <p className="mt-1 text-xs text-error">{reposError}</p>
          )}
        </Field>
      )}

      {(kind === "repo" || kind === "oci") && (
        <Field
          id="helm-install-url"
          text={kind === "repo" ? "Repository URL" : "OCI registry path"}
        >
          <input
            id="helm-install-url"
            type="text"
            value={url}
            placeholder={
              kind === "repo"
                ? "https://charts.example.com"
                : "oci://registry.example.com/charts"
            }
            onChange={(e) => setUrl(e.currentTarget.value)}
            className={input}
          />
        </Field>
      )}

      {kind !== "artifacthub" && (
        <Field id="helm-install-chart" text="Chart">
          <input
            id="helm-install-chart"
            type="text"
            value={chart}
            onChange={(e) => setChart(e.currentTarget.value)}
            className={input}
          />
        </Field>
      )}

      <Field id="helm-install-version" text="Version">
        <select
          id="helm-install-version"
          value={version}
          disabled={!versions?.length}
          onChange={(e) => setVersion(e.currentTarget.value)}
          className={input}
        >
          {!versions?.length && (
            <option value="">
              {!source
                ? "Choose a chart first"
                : versionsError || versions
                  ? "No versions to choose"
                  : "Loading versions…"}
            </option>
          )}
          {versions?.map((v) => (
            <option key={v} value={v}>
              {v}
            </option>
          ))}
        </select>
        {versionsError && (
          <p className="mt-1 text-xs text-error">{versionsError}</p>
        )}
        {versions?.length === 0 && (
          <p className="mt-1 text-xs text-text-muted">
            This source publishes no stable versions of the chart.
          </p>
        )}
        {about?.description && (
          <p className="mt-1 text-xs text-text-secondary">
            {about.description}
          </p>
        )}
      </Field>

      <div className="grid grid-cols-1 gap-x-6 sm:grid-cols-2">
        <Field id="helm-install-namespace" text="Namespace">
          <select
            id="helm-install-namespace"
            value={namespace}
            onChange={(e) => setNamespace(e.currentTarget.value)}
            className={input}
          >
            {nsOptions.map((ns) => (
              <option key={ns} value={ns}>
                {ns}
              </option>
            ))}
          </select>
        </Field>
        <Field id="helm-install-name" text="Release name">
          <input
            id="helm-install-name"
            type="text"
            value={releaseName}
            onChange={(e) => setName(e.currentTarget.value)}
            className={input}
          />
        </Field>
      </div>

      <h2 className="mb-1 text-sm font-medium text-text-primary">Values</h2>
      <p className="mb-2 text-xs text-text-muted">
        Starts as the chart's own values once a version is chosen.
      </p>
      <YamlEditor value={text} onChange={setText} height="300px" />

      <div className="mt-4 mb-6 flex gap-3">
        <Button
          variant="secondary"
          disabled={!ready || loading || busy}
          onClick={runPreview}
        >
          Preview
        </Button>
        <Button disabled={!matches || loading || busy} onClick={install}>
          Install
        </Button>
      </div>
      {preview && !matches && (
        <p className="mb-4 text-xs text-text-muted">
          The inputs changed since the preview; preview again to install.
        </p>
      )}

      {error && (
        <p className="mb-4 whitespace-pre-wrap break-words text-sm text-error">
          {error}
        </p>
      )}
      {loading && <p className="mb-4 text-sm text-text-muted">Loading…</p>}

      {preview && (
        <>
          {preview.notes && (
            <section className="mb-4">
              <h2 className="mb-1 text-sm font-medium text-text-primary">
                Notes
              </h2>
              <pre className="whitespace-pre-wrap rounded-md border border-border-primary bg-surface p-3 text-xs text-text-secondary">
                {preview.notes}
              </pre>
            </section>
          )}
          <section>
            <h2 className="mb-1 text-sm font-medium text-text-primary">
              Rendered manifests
            </h2>
            <p className="mb-2 text-xs text-text-muted">
              Secret values are masked.
              {preview.manifestTruncated && " The manifest is truncated."}
            </p>
            <pre className="max-h-[32rem] overflow-auto rounded-md border border-border-primary bg-surface p-3 font-mono text-xs text-text-primary">
              {preview.manifest}
            </pre>
          </section>
        </>
      )}
    </div>
  );
}
