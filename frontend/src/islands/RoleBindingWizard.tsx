import { useCallback, useEffect, useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import type { LocalUser } from "@/lib/user-types.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface SubjectRow {
  kind: "User" | "Group" | "ServiceAccount";
  name: string;
  namespace: string;
}

interface BindingFormState {
  name: string;
  namespace: string;
  roleRefKind: "Role" | "ClusterRole";
  roleRefName: string;
  subjects: SubjectRow[];
}

interface RoleItem {
  metadata: { name: string; namespace?: string };
}

/** What the role list leaves out: a failed request, or entries past the cap. */
interface RoleListNote {
  error?: string;
  truncated?: boolean;
}

const loadError = (err: unknown) =>
  err instanceof Error ? err.message : "request failed";

interface RoleBindingWizardProps {
  clusterScoped: boolean;
  onClose?: () => void;
}

const MAX_SUBJECTS = 50;

const STEPS: WizardStep[] = [
  { label: "Basics", sub: "Name and namespace" },
  { label: "Role", sub: "Role reference" },
  { label: "Subjects", sub: "Users, groups and service accounts" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(clusterScoped: boolean): BindingFormState {
  return {
    name: "",
    namespace: clusterScoped ? "" : DEFAULT_NAMESPACE,
    roleRefKind: "ClusterRole",
    roleRefName: "",
    subjects: [{ kind: "User", name: "", namespace: "" }],
  };
}

export default function RoleBindingWizard({
  clusterScoped,
  onClose,
}: RoleBindingWizardProps) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<BindingFormState>(() =>
    initialState(clusterScoped),
  );
  useAdoptSelectedNamespace(
    (namespace) => setForm((prev) => ({ ...prev, namespace })),
    !clusterScoped,
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const formRef = useLatest(form);
  const isClient = useIsClient();

  // Data for dropdowns
  const [namespaceList] = useNamespaces();
  const [roles, setRoles] = useState<RoleItem[]>([]);
  const [clusterRoles, setClusterRoles] = useState<RoleItem[]>([]);
  const [rolesNote, setRolesNote] = useState<RoleListNote>({});
  const [clusterRolesNote, setClusterRolesNote] = useState<RoleListNote>({});
  const [localUsers, setLocalUsers] = useState<LocalUser[]>([]);
  const [localUsersNote, setLocalUsersNote] = useState("Loading local users…");
  const localUsersFetched = useRef(false);
  const [showUserPicker, setShowUserPicker] = useState<number | null>(null);
  const subjectKeys = useRowKeys(form.subjects.length);

  // Review step state
  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  // Fetch roles when namespace changes (for namespaced bindings)
  const formNamespace = form.namespace;
  useEffect(() => {
    if (!isClient) return;
    if (!clusterScoped && formNamespace) {
      let cancelled = false;
      setRoles([]);
      setRolesNote({});
      apiGet<RoleItem[]>(`/v1/resources/roles/${formNamespace}?limit=500`)
        .then((resp) => {
          if (!cancelled) {
            setRoles(Array.isArray(resp.data) ? resp.data : []);
            setRolesNote({ truncated: Boolean(resp.metadata?.continue) });
          }
        })
        .catch((err) => {
          if (!cancelled) setRolesNote({ error: loadError(err) });
        });
      return () => {
        cancelled = true;
      };
    }
  }, [isClient, clusterScoped, formNamespace]);

  // Fetch cluster roles
  useEffect(() => {
    if (!isClient) return;
    apiGet<RoleItem[]>("/v1/resources/clusterroles?limit=500")
      .then((resp) => {
        setClusterRoles(Array.isArray(resp.data) ? resp.data : []);
        setClusterRolesNote({ truncated: Boolean(resp.metadata?.continue) });
      })
      .catch((err) => {
        setClusterRolesNote({ error: loadError(err) });
      });
  }, [isClient]);

  useDirtyGuard(dirty);

  const patchForm = useCallback((patch: Partial<BindingFormState>) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, ...patch }));
  }, []);

  const updateField = useCallback(
    (field: string, value: unknown) => {
      patchForm({ [field]: value });
    },
    [patchForm],
  );

  const updateSubject = (idx: number, patch: Partial<SubjectRow>) => {
    setDirty(true);
    setForm((prev) => {
      const subjects = [...prev.subjects];
      subjects[idx] = { ...subjects[idx], ...patch };
      return { ...prev, subjects };
    });
  };

  const addSubject = () => {
    setDirty(true);
    setForm((prev) =>
      prev.subjects.length >= MAX_SUBJECTS
        ? prev
        : {
            ...prev,
            subjects: [
              ...prev.subjects,
              { kind: "User", name: "", namespace: "" },
            ],
          },
    );
  };

  const removeSubject = (idx: number) => {
    setDirty(true);
    setShowUserPicker(null);
    setForm((prev) => ({
      ...prev,
      subjects: prev.subjects.filter((_, i) => i !== idx),
    }));
  };

  const validateStep = (step: number): boolean => {
    const f = formRef.current;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
        errs.name =
          "Must be lowercase alphanumeric with hyphens, 1-63 characters";
      }
      if (!clusterScoped && !f.namespace) {
        errs.namespace = "Required";
      }
    }

    if (step === 1) {
      if (!f.roleRefName) {
        errs.roleRefName = "A role must be selected";
      }
    }

    if (step === 2) {
      const validSubjects = f.subjects.filter((s) => s.name);
      if (validSubjects.length === 0) {
        errs.subjects = "At least one subject is required";
      }
      f.subjects.forEach((s, i) => {
        if (!s.name) {
          errs[`subjects[${i}].name`] = "Name is required";
        }
        if (s.kind === "ServiceAccount" && !s.namespace) {
          errs[`subjects[${i}].namespace`] =
            "Namespace is required for ServiceAccount";
        }
      });
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const goNext = async () => {
    if (!validateStep(currentStep)) return;

    if (currentStep === 2) {
      // Moving to Review — fetch preview
      setCurrentStep(3);
      await fetchPreview();
    } else {
      setCurrentStep((prev) => prev + 1);
    }
  };

  const goBack = () => {
    if (currentStep > 0) {
      setCurrentStep((prev) => prev - 1);
    }
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = formRef.current;
    const payload = {
      name: f.name,
      namespace: clusterScoped ? undefined : f.namespace,
      clusterScope: clusterScoped,
      roleRef: {
        kind: f.roleRefKind,
        name: f.roleRefName,
      },
      subjects: f.subjects
        .filter((s) => s.name)
        .map((s) => ({
          kind: s.kind,
          name: s.name,
          namespace: s.kind === "ServiceAccount" ? s.namespace : undefined,
        })),
    };

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/rolebinding/preview",
        payload,
      );
      if (gen !== previewGen.current) return;
      setPreviewYaml(resp.data.yaml);
    } catch (err) {
      if (gen !== previewGen.current) return;
      setPreviewError(
        err instanceof Error ? err.message : "Failed to generate preview",
      );
    } finally {
      if (gen === previewGen.current) setPreviewLoading(false);
    }
  };

  const fetchLocalUsers = async () => {
    if (localUsersFetched.current) return;
    localUsersFetched.current = true;
    try {
      const resp = await apiGet<LocalUser[]>("/v1/users");
      const users = Array.isArray(resp.data) ? resp.data : [];
      setLocalUsers(users);
      setLocalUsersNote(users.length > 0 ? "" : "No local users.");
    } catch (err) {
      // Retry on the next click.
      localUsersFetched.current = false;
      setLocalUsersNote(`Could not load local users: ${loadError(err)}`);
    }
  };

  const roleNote = form.roleRefKind === "Role" ? rolesNote : clusterRolesNote;

  const basePath = clusterScoped
    ? "/rbac/clusterrolebindings"
    : "/rbac/rolebindings";

  return (
    <WizardShell
      title={`Create ${clusterScoped ? "ClusterRoleBinding" : "RoleBinding"}`}
      subtitle={
        clusterScoped ? "Cluster-wide access" : `Namespace ${form.namespace}`
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={async () => {
        if (currentStep === 3) {
          close();
        } else {
          await goNext();
        }
      }}
      nextLabel={currentStep === 3 ? "Close" : "Continue"}
    >
      {/* Step 1: Basics */}
      {currentStep === 0 && (
        <div className="max-w-2xl space-y-4">
          <Input
            id="binding-name"
            label="Name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="e.g. my-binding"
            error={errors.name}
          />

          {!clusterScoped && (
            <Select
              id="binding-namespace"
              label="Namespace"
              required
              value={form.namespace}
              onChange={(e) =>
                // A Role belongs to one namespace, so the pick does not carry.
                patchForm({
                  namespace: e.currentTarget.value,
                  ...(form.roleRefKind === "Role" && { roleRefName: "" }),
                })
              }
              options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
              error={errors.namespace}
            />
          )}
        </div>
      )}

      {/* Step 2: Role Reference */}
      {currentStep === 1 && (
        <div className="max-w-2xl space-y-4">
          {!clusterScoped && (
            <Select
              id="binding-role-kind"
              label="Role type"
              value={form.roleRefKind}
              onChange={(e) => {
                patchForm({
                  roleRefKind: e.currentTarget
                    .value as BindingFormState["roleRefKind"],
                  roleRefName: "",
                });
              }}
              options={[
                { value: "ClusterRole", label: "ClusterRole" },
                { value: "Role", label: "Role (namespace-scoped)" },
              ]}
            />
          )}

          <Select
            id="binding-role"
            label={form.roleRefKind === "Role" ? "Role" : "ClusterRole"}
            required
            value={form.roleRefName}
            onChange={(e) => updateField("roleRefName", e.currentTarget.value)}
            error={errors.roleRefName}
            description={
              roleNote.truncated
                ? "Only the first 500 are listed. Use the YAML editor for a role that is missing."
                : undefined
            }
          >
            <option value="">Select a role…</option>
            {(form.roleRefKind === "Role" ? roles : clusterRoles).map((r) => (
              <option key={r.metadata.name} value={r.metadata.name}>
                {r.metadata.name}
              </option>
            ))}
          </Select>
          {roleNote.error && (
            <p role="alert" className="text-sm text-danger">
              Could not load roles: {roleNote.error}
            </p>
          )}
        </div>
      )}

      {/* Step 3: Subjects */}
      {currentStep === 2 && (
        <div className="max-w-2xl space-y-3">
          {errors.subjects && (
            <p className="text-sm text-danger">{errors.subjects}</p>
          )}

          <div className="overflow-x-auto">
            {" "}
            <table className="w-full min-w-[480px] table-fixed text-sm">
              <thead>
                <tr className="border-b border-border-primary text-left text-xs text-text-muted">
                  <th className="w-40 py-2 pr-2 font-medium">Kind</th>
                  <th className="py-2 pr-2 font-medium">Name</th>
                  <th className="w-40 py-2 pr-2 font-medium">Namespace</th>
                  <th className="w-8 py-2">
                    <span className="sr-only">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle">
                {form.subjects.map((subject, idx) => (
                  <tr key={subjectKeys.keyAt(idx)} className="align-top">
                    <td className="py-2 pr-2">
                      <Select
                        aria-label={`Kind of subject ${idx + 1}`}
                        value={subject.kind}
                        onChange={(e) =>
                          updateSubject(idx, {
                            kind: e.currentTarget.value as SubjectRow["kind"],
                          })
                        }
                        options={["User", "Group", "ServiceAccount"].map(
                          (k) => ({
                            value: k,
                            label: k,
                          }),
                        )}
                      />
                    </td>
                    <td className="py-2 pr-2">
                      <Input
                        id={`subject-${idx}-name`}
                        aria-label={`Name of subject ${idx + 1}`}
                        value={subject.name}
                        title={subject.name}
                        onChange={(e) =>
                          updateSubject(idx, { name: e.currentTarget.value })
                        }
                        placeholder="Subject name"
                        error={errors[`subjects[${idx}].name`]}
                      />
                      {subject.kind === "User" && (
                        <button
                          type="button"
                          onClick={async () => {
                            setShowUserPicker((prev) =>
                              prev === idx ? null : idx,
                            );
                            await fetchLocalUsers();
                          }}
                          className="mt-1 text-xs text-brand hover:underline"
                          aria-expanded={showUserPicker === idx}
                          title="Select from local users"
                        >
                          Local users
                        </button>
                      )}
                      {showUserPicker === idx && (
                        <div className="mt-1 rounded-md border border-border-primary bg-surface">
                          {localUsersNote && (
                            <p className="px-3 py-1 text-xs text-text-muted">
                              {localUsersNote}
                            </p>
                          )}
                          {localUsers.map((u) => (
                            <button
                              key={u.id}
                              type="button"
                              onClick={() => {
                                updateSubject(idx, { name: u.k8sUsername });
                                setShowUserPicker(null);
                              }}
                              className="block w-full px-3 py-1 text-left text-sm hover:bg-hover"
                            >
                              {u.k8sUsername}{" "}
                              <span className="text-xs text-text-muted">
                                ({u.username})
                              </span>
                            </button>
                          ))}
                        </div>
                      )}
                    </td>
                    <td className="py-2 pr-2">
                      {subject.kind === "ServiceAccount" ? (
                        <Input
                          id={`subject-${idx}-namespace`}
                          aria-label={`Namespace of subject ${idx + 1}`}
                          value={subject.namespace}
                          title={subject.namespace}
                          onChange={(e) =>
                            updateSubject(idx, {
                              namespace: e.currentTarget.value,
                            })
                          }
                          placeholder="Namespace"
                          error={errors[`subjects[${idx}].namespace`]}
                        />
                      ) : (
                        <span className="inline-block py-2 text-text-muted">
                          —
                        </span>
                      )}
                    </td>
                    <td className="py-2 text-right">
                      {form.subjects.length > 1 && (
                        <RemoveButton
                          onClick={() => {
                            subjectKeys.removeAt(idx);
                            removeSubject(idx);
                          }}
                          title={`Remove subject ${idx + 1}`}
                          className="mt-1"
                        />
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>

          <AddButton
            disabled={form.subjects.length >= MAX_SUBJECTS}
            onClick={addSubject}
          >
            Add subject
          </AddButton>
        </div>
      )}

      {/* Step 4: Review */}
      {currentStep === 3 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath={basePath}
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
