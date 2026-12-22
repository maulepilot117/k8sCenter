import { useCallback, useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { apiDelete, apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { type HelmRepository, helmErrorMessage } from "@/lib/helm-types.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const BASE = "/v1/settings/helm-repositories";
const INPUT_CLASS = `${FORM_CONTROL_CLASS} font-mono`;
const LABEL_CLASS = "block text-sm font-medium text-text-secondary";

const kindOf = (url: string) =>
  url.trim().toLowerCase().startsWith("oci://") ? "oci" : "http";

interface FormProps {
  repo: HelmRepository | null;
  onDone: (saved: boolean) => void;
}

function RepositoryForm({ repo, onDone }: FormProps) {
  const [name, setName] = useState(repo?.name ?? "");
  const [url, setUrl] = useState(repo?.url ?? "");
  const [username, setUsername] = useState(repo?.username ?? "");
  const [password, setPassword] = useState("");
  const [clear, setClear] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const valid = name.trim() !== "" && url.trim() !== "";

  const save = async () => {
    setSaving(true);
    setError(null);
    const payload: Record<string, unknown> = {
      name: name.trim(),
      kind: kindOf(url),
      url: url.trim(),
      username: username.trim(),
    };
    // Omitted keeps the stored password; "" clears it.
    if (clear) payload.password = "";
    else if (password !== "") payload.password = password;
    try {
      if (repo) await apiPut(`${BASE}/${repo.id}`, payload);
      else await apiPost(BASE, payload);
      showToast("Repository saved", "success");
      onDone(true);
    } catch (err) {
      setError(helmErrorMessage(err, "Failed to save the repository"));
      setSaving(false);
    }
  };

  return (
    <div className="flex flex-col gap-3 rounded-lg border border-border-subtle p-4">
      <div>
        <label htmlFor="helm-repo-name" className={LABEL_CLASS}>
          Name
        </label>
        <input
          id="helm-repo-name"
          type="text"
          className={INPUT_CLASS}
          value={name}
          onChange={(e) => setName(e.currentTarget.value)}
        />
      </div>
      <div>
        <label htmlFor="helm-repo-url-field" className={LABEL_CLASS}>
          URL
        </label>
        <input
          id="helm-repo-url-field"
          type="text"
          className={INPUT_CLASS}
          value={url}
          placeholder="https://charts.example.com or oci://registry.example.com/charts"
          onChange={(e) => setUrl(e.currentTarget.value)}
        />
        <p className="mt-1 text-xs text-text-muted">
          Kind: <span data-testid="helm-repo-kind">{kindOf(url)}</span>
        </p>
      </div>
      <div>
        <label htmlFor="helm-repo-username" className={LABEL_CLASS}>
          Username
        </label>
        <input
          id="helm-repo-username"
          type="text"
          autoComplete="off"
          className={INPUT_CLASS}
          value={username}
          onChange={(e) => setUsername(e.currentTarget.value)}
        />
      </div>
      <div>
        <label htmlFor="helm-repo-password" className={LABEL_CLASS}>
          Password
        </label>
        <input
          id="helm-repo-password"
          type="password"
          autoComplete="new-password"
          className={INPUT_CLASS}
          value={password}
          disabled={clear}
          placeholder={repo?.hasPassword ? "Unchanged" : ""}
          onChange={(e) => setPassword(e.currentTarget.value)}
        />
        {repo?.hasPassword && (
          <label className="mt-2 flex items-center gap-2 text-sm text-text-secondary">
            <input
              type="checkbox"
              checked={clear}
              onChange={(e) => setClear(e.currentTarget.checked)}
            />
            Clear password
          </label>
        )}
      </div>
      {error && <Alert variant="error">{error}</Alert>}
      {!valid && (
        <p className="m-0 text-xs text-text-muted">
          Enter a name and URL to save.
        </p>
      )}
      <div className="flex gap-2">
        <Button
          type="button"
          variant="primary"
          size="sm"
          disabled={!valid || saving}
          onClick={() => void save()}
        >
          Save
        </Button>
        <Button
          type="button"
          variant="secondary"
          size="sm"
          onClick={() => onDone(false)}
        >
          Cancel
        </Button>
      </div>
    </div>
  );
}

export default function HelmRepositorySettings() {
  const isClient = useIsClient();
  const auth = useAuth();
  const user = useSignalValue(auth.user);
  const isAdmin = !!user?.roles?.includes("admin");
  const [repos, setRepos] = useState<HelmRepository[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  // undefined: no form; null: add form; a repository: edit form.
  const [editing, setEditing] = useState<HelmRepository | null | undefined>();
  const [deleting, setDeleting] = useState<HelmRepository | null>(null);
  const [deleteBusy, setDeleteBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await apiGet<HelmRepository[] | null>(BASE);
      setRepos(Array.isArray(res.data) ? res.data : []);
      setLoadError(null);
    } catch (err) {
      setLoadError(helmErrorMessage(err, "Could not load repositories"));
    }
  }, []);

  useEffect(() => {
    if (isClient && isAdmin) void load();
  }, [isClient, isAdmin, load]);

  const confirmDelete = async () => {
    if (!deleting) return;
    setDeleteBusy(true);
    try {
      await apiDelete(`${BASE}/${deleting.id}`);
      showToast("Repository deleted", "success");
      setDeleting(null);
      await load();
    } catch (err) {
      showToast(
        helmErrorMessage(err, "Failed to delete the repository"),
        "error",
      );
      setDeleting(null);
    } finally {
      setDeleteBusy(false);
    }
  };

  let content: React.ReactNode;
  if (!isClient || !user) {
    content = <p className="text-sm text-text-muted">Loading…</p>;
  } else if (!isAdmin) {
    content = (
      <Alert variant="info">
        Only admins can see and change Helm chart repositories.
      </Alert>
    );
  } else {
    content = (
      <>
        {loadError && <Alert variant="error">{loadError}</Alert>}
        {repos && repos.length === 0 && (
          <p className="text-sm text-text-muted">
            No repositories yet. Add one to link releases to a private or OCI
            chart source.
          </p>
        )}
        {repos && repos.length > 0 && (
          <div className="overflow-x-auto">
            {" "}
            <table className="w-full min-w-[480px] text-left text-sm text-text-primary">
              <thead className="text-xs text-text-muted [&_th]:font-medium">
                <tr>
                  <th className="py-1 pr-3">Name</th>
                  <th className="py-1 pr-3">Kind</th>
                  <th className="py-1 pr-3">URL</th>
                  <th className="py-1 pr-3">Credentials</th>
                  <th className="py-1" />
                </tr>
              </thead>
              <tbody>
                {repos.map((r) => (
                  <tr key={r.id} className="border-t border-border-subtle">
                    <td className="py-2 pr-3 font-mono">{r.name}</td>
                    <td className="py-2 pr-3">{r.kind}</td>
                    <td className="py-2 pr-3 font-mono">{r.url}</td>
                    <td className="py-2 pr-3">
                      {r.hasPassword ? "Set" : "None"}
                    </td>
                    <td className="flex gap-2 py-2">
                      <Button
                        type="button"
                        variant="secondary"
                        size="sm"
                        aria-label={`Edit ${r.name}`}
                        onClick={() => setEditing(r)}
                      >
                        Edit
                      </Button>
                      <Button
                        type="button"
                        variant="danger"
                        size="sm"
                        aria-label={`Delete ${r.name}`}
                        onClick={() => setDeleting(r)}
                      >
                        Delete
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {editing === undefined ? (
          <div>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => setEditing(null)}
            >
              Add repository
            </Button>
          </div>
        ) : (
          <RepositoryForm
            key={editing?.id ?? "new"}
            repo={editing}
            onDone={(saved) => {
              setEditing(undefined);
              if (saved) void load();
            }}
          />
        )}
        {deleting && (
          <ConfirmDialog
            title={`Delete ${deleting.name}?`}
            message={`Removes the repository ${deleting.name} (${deleting.url}) and its stored credentials from k8sCenter. Releases linked to it will be matched again.`}
            confirmLabel="Delete"
            danger
            loading={deleteBusy}
            onConfirm={() => void confirmDelete()}
            onCancel={() => setDeleting(null)}
          />
        )}
      </>
    );
  }

  return (
    <section
      id="helm-repositories"
      className="rounded-xl border border-border-subtle bg-surface p-5 flex flex-col gap-3"
    >
      <h2 className="m-0 text-sm font-medium text-text-primary">
        Helm chart repositories
      </h2>
      {content}
    </section>
  );
}
