import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

// Bun's own fetch, captured before happy-dom replaces it.
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: CertificateWizard } = await import("./CertificateWizard.tsx");
const { default: IssuerWizard } = await import("./IssuerWizard.tsx");
const { default: PolicyWizard } = await import("./PolicyWizard.tsx");

afterAll(() => {
  globalThis.fetch = bunFetch;
});

interface Call {
  path: string;
  body: Record<string, unknown> | null;
}

let calls: Call[] = [];
let policyStatus: Record<string, unknown> = {
  detected: "kyverno",
  lastChecked: "",
};

const json = (data: unknown) =>
  new Response(JSON.stringify({ data }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  calls = [];
  policyStatus = { detected: "kyverno", lastChecked: "" };
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input).replace(/^.*\/api/, "");
    const raw = init?.body;
    calls.push({
      path,
      body: typeof raw === "string" ? JSON.parse(raw) : null,
    });
    if (path === "/v1/certificates/issuers") {
      return json([
        {
          uid: "u1",
          name: "my-issuer",
          namespace: "default",
          scope: "Namespaced",
          type: "SelfSigned",
        },
      ]);
    }
    if (path === "/v1/certificates/clusterissuers") return json([]);
    if (path === "/v1/policies/status") return json(policyStatus);
    if (path === "/v1/resources/namespaces") return json([]);
    if (path.endsWith("/preview")) return json({ yaml: "kind: Preview\n" });
    return json({});
  }) as unknown as typeof fetch;
});

afterEach(() => {
  globalThis.fetch = bunFetch;
});

const previewCall = () => calls.find((c) => c.path.endsWith("/preview"));

/** The active entry in the step rail. */
function currentStep(): string {
  return document.querySelector('[aria-current="step"]')?.textContent ?? "";
}

function type(el: HTMLElement, value: string) {
  fireEvent.input(el, { target: { value } });
}

function pick(el: HTMLElement, value: string) {
  fireEvent.change(el, { target: { value } });
}

async function press(name: string | RegExp) {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name }));
  });
}

// ─── CertificateWizard ───────────────────────────────────────────────────

async function fillCertificate(name: string) {
  type(body().getByLabelText("Name"), name);
  type(body().getByLabelText("DNS names"), "app.example.com, www.example.com");
  await waitFor(() =>
    expect(body().getByLabelText("Issuer") as HTMLSelectElement).toHaveProperty(
      "disabled",
      false,
    ),
  );
  pick(body().getByLabelText("Issuer"), "Issuer:my-issuer");
}

test("certificate: filled configure step advances to review and posts the typed values", async () => {
  render(<CertificateWizard onClose={() => {}} />);
  await fillCertificate("web-cert");
  expect(currentStep()).toContain("Configure");

  await press("Continue");

  await waitFor(() => expect(currentStep()).toContain("Review"));
  await waitFor(() => expect(previewCall()).toBeTruthy());
  const sent = previewCall();
  expect(sent?.path).toBe("/v1/wizards/certificate/preview");
  expect(sent?.body?.name).toBe("web-cert");
  expect(sent?.body?.dnsNames).toEqual(["app.example.com", "www.example.com"]);
  expect(sent?.body?.issuerRef).toMatchObject({ name: "my-issuer" });
});

test("certificate: secret name follows the name until the user diverges it", async () => {
  render(<CertificateWizard onClose={() => {}} />);
  await fillCertificate("web-cert");
  expect((body().getByLabelText("Secret name") as HTMLInputElement).value).toBe(
    "web-cert-tls",
  );
  type(body().getByLabelText("Secret name"), "custom-secret");
  type(body().getByLabelText("Name"), "other-cert");
  expect((body().getByLabelText("Secret name") as HTMLInputElement).value).toBe(
    "custom-secret",
  );

  await press("Continue");
  await waitFor(() => expect(previewCall()).toBeTruthy());
  expect(previewCall()?.body?.secretName).toBe("custom-secret");
});

test("certificate: Continue with an empty name shows the error and stays put", async () => {
  render(<CertificateWizard onClose={() => {}} />);
  await press("Continue");

  expect(
    body().getByText(/Must be a valid DNS label \(lowercase/),
  ).toBeTruthy();
  expect(currentStep()).toContain("Configure");
  expect(previewCall()).toBeUndefined();
});

// ─── IssuerWizard ────────────────────────────────────────────────────────

test("issuer: choosing a type and filling the name reaches review and posts the typed name", async () => {
  render(<IssuerWizard scope="namespaced" onClose={() => {}} />);
  await press(/^Self-signed/);
  await press("Continue");
  type(body().getByLabelText("Name"), "my-selfsigned");
  await press("Continue");

  await waitFor(() => expect(currentStep()).toContain("Review"));
  await waitFor(() => expect(previewCall()).toBeTruthy());
  const sent = previewCall();
  expect(sent?.path).toBe("/v1/wizards/issuer/preview");
  expect(sent?.body?.name).toBe("my-selfsigned");
  expect(sent?.body?.type).toBe("selfSigned");
});

test("issuer: Continue on the type step without a type shows the error", async () => {
  render(<IssuerWizard scope="namespaced" onClose={() => {}} />);
  await press("Continue");

  expect(body().getByText("Select an issuer type")).toBeTruthy();
  expect(currentStep()).toContain("Type");
});

test("issuer: Continue with an empty name shows the error and does not advance", async () => {
  render(<IssuerWizard scope="cluster" onClose={() => {}} />);
  await press(/^Self-signed/);
  await press("Continue");
  await press("Continue");

  expect(body().getByText("Must be a valid DNS label")).toBeTruthy();
  expect(currentStep()).toContain("Configure");
  expect(previewCall()).toBeUndefined();
});

test("issuer: the ACME type shows its own fields, validates the email, and posts to the cluster endpoint", async () => {
  render(<IssuerWizard scope="cluster" onClose={() => {}} />);
  await press(/^ACME/);
  await press("Continue");
  expect(body().getByLabelText("ACME server")).toBeTruthy();

  type(body().getByLabelText("Name"), "le-staging");
  expect(
    (body().getByLabelText("Account private key secret") as HTMLInputElement)
      .value,
  ).toBe("le-staging-account");

  await press("Continue");
  expect(body().getByText("A valid email is required")).toBeTruthy();
  expect(currentStep()).toContain("Configure");

  type(body().getByLabelText("Contact email"), "ops@example.com");
  await press("Continue");
  await waitFor(() => expect(previewCall()).toBeTruthy());
  const sent = previewCall();
  expect(sent?.path).toBe("/v1/wizards/cluster-issuer/preview");
  expect(sent?.body?.acme).toMatchObject({ email: "ops@example.com" });
});

// ─── PolicyWizard ────────────────────────────────────────────────────────

async function mountPolicy() {
  render(<PolicyWizard onClose={() => {}} />);
  await waitFor(() =>
    expect(calls.some((c) => c.path === "/v1/policies/status")).toBe(true),
  );
  await act(async () => {});
}

const beforeUnload = () => {
  const ev = new Event("beforeunload", { cancelable: true });
  globalThis.dispatchEvent(ev);
  return ev.defaultPrevented;
};

test("policy: choosing a template and continuing reaches configure, then review posts the typed values", async () => {
  await mountPolicy();
  fireEvent.click(body().getByText("Disallow Privileged Containers"));
  await press("Continue");

  expect(body().getByText("Policy name")).toBeTruthy();
  expect(body().getByText(/needs Kyverno 1\.17 or newer/)).toBeTruthy();
  const nameInput = body().getByPlaceholderText("disallow-privileged");
  type(nameInput, "my-policy");
  await press("Continue");

  await waitFor(() => expect(previewCall()).toBeTruthy());
  const sent = previewCall();
  expect(sent?.path).toBe("/v1/wizards/policy/preview");
  expect(sent?.body?.name).toBe("my-policy");
  expect(sent?.body?.templateId).toBe("disallow-privileged");
  expect(sent?.body?.engine).toBe("kyverno");
  expect(sent?.body?.action).toBe("Enforce");
});

test("policy: Continue without a template does not advance", async () => {
  await mountPolicy();
  await press("Continue");

  expect(body().getByText("Choose a policy template.")).toBeTruthy();
  expect(body().queryByText("Policy name")).toBeNull();
});

test("policy: a blank policy name shows the error and does not advance", async () => {
  await mountPolicy();
  fireEvent.click(body().getByText("Disallow Privileged Containers"));
  await press("Continue");
  type(body().getByPlaceholderText("disallow-privileged"), "");
  await press("Continue");

  expect(body().getByText(/Must be lowercase alphanumeric/)).toBeTruthy();
  expect(previewCall()).toBeUndefined();
});

test("policy: a required list parameter with only a blank row is rejected", async () => {
  await mountPolicy();
  fireEvent.click(body().getByText("Restrict Image Registries"));
  await press("Continue");
  await press("Add value");
  await press("Continue");

  expect(body().getByText("Allowed registries is required")).toBeTruthy();
  expect(previewCall()).toBeUndefined();
});

test("policy: typing marks the wizard dirty for the beforeunload guard", async () => {
  await mountPolicy();
  expect(beforeUnload()).toBe(false);

  fireEvent.click(body().getByText("Disallow Privileged Containers"));
  await act(async () => {});
  expect(beforeUnload()).toBe(true);
});

test("policy: with no engine detected the wizard shows the install notice instead of the steps", async () => {
  policyStatus = { detected: "", lastChecked: "" };
  render(<PolicyWizard onClose={() => {}} />);

  await waitFor(() =>
    expect(body().getByText("No policy engine detected")).toBeTruthy(),
  );
  expect(body().queryByText("Choose a policy template.")).toBeNull();
});

test("policy: a blank excluded namespace row blocks Next", async () => {
  await mountPolicy();
  fireEvent.click(body().getByText("Disallow Privileged Containers"));
  await press("Continue");
  await press("Add namespace");
  await press("Continue");

  expect(body().getByText("Fill or remove every row")).toBeTruthy();
  expect(previewCall()).toBeUndefined();
});

test("policy: a failed engine status check is reported", async () => {
  const answer = globalThis.fetch;
  globalThis.fetch = (async (input: unknown, init?: RequestInit) =>
    String(input).includes("/v1/policies/status")
      ? new Response(JSON.stringify({ error: { message: "nope" } }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        })
      : answer(input as string, init)) as typeof fetch;
  render(<PolicyWizard onClose={() => {}} />);

  await waitFor(() =>
    expect(document.body.textContent).toContain(
      "Could not check which policy engine is installed",
    ),
  );
  globalThis.fetch = answer;
});
