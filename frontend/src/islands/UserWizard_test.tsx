import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { toasts } from "@/src/lib/toast-store.ts";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

/**
 * While passkeys are available (passkey plan R10, F2) a new user has no
 * password: the form asks for none, sends none, and shows the one-time
 * enrollment link the server returns, with a copy button. When passkeys are
 * unavailable, or the check fails, the form asks for a password as before
 * (AE4). The password path itself is covered by wizards-user-velero_test.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: UserWizard } = await import("./UserWizard.tsx");

const LINK = "https://k8s.example.com/enroll#one-time-token";
const EXPIRES = "2026-12-04T12:00:00Z";

let providers: "available" | "unavailable" | "failing" = "available";
let posted: Record<string, unknown> | null = null;
let copied: string | null = null;

function json(payload: unknown, status = 200): Response {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

beforeEach(() => {
  providers = "available";
  posted = null;
  copied = null;
  toasts.value = [];
  setAccessToken("t");
  Object.defineProperty(globalThis.navigator, "clipboard", {
    configurable: true,
    value: {
      writeText: async (text: string) => {
        copied = text;
      },
    },
  });
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith("/v1/auth/providers")) {
      if (providers === "failing") {
        return json({ error: { code: 500, message: "down" } }, 500);
      }
      return json({
        data: [],
        metadata: { passkeysAvailable: providers === "available" },
      });
    }
    if (url.endsWith("/v1/users") && init?.method === "POST") {
      posted = JSON.parse(String(init.body));
      return json(
        {
          data: {
            id: "u9",
            username: "jane.doe",
            k8sGroups: posted?.password
              ? ["system:authenticated"]
              : ["k8scenter:users"],
            ...(posted?.password
              ? {}
              : { enrollmentLink: { url: LINK, expiresAt: EXPIRES } }),
          },
        },
        201,
      );
    }
    return json({ data: {} });
  }) as typeof fetch;
});

afterEach(() => {
  setAccessToken(null);
});

afterAll(() => {
  globalThis.fetch = bunFetch;
});

function type(el: HTMLElement, value: string) {
  fireEvent.input(el, { target: { value } });
}

async function next(label: RegExp = /^Continue/) {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: label }));
  });
}

test("with passkeys available the form asks for no password and shows the enrollment link", async () => {
  render(<UserWizard onClose={() => {}} />);
  await waitFor(() => body().getByText(/sign in with a passkey/));
  expect(body().queryByPlaceholderText("Minimum 8 characters")).toBeNull();
  expect(body().queryByPlaceholderText("Re-enter password")).toBeNull();
  body().getByText("Username and role");

  type(body().getByPlaceholderText("e.g. john.doe"), "jane.doe");
  await next();
  await waitFor(() => body().getByText("Summary"));
  body().getByText(/Server default/);
  await next(/^Create user/);

  await waitFor(() => body().getByText("User created"));
  expect(posted).not.toBeNull();
  expect(posted && "password" in posted).toBe(false);
  expect(posted?.username).toBe("jane.doe");
  expect(posted && "k8sGroups" in posted).toBe(false);
  body().getByText("k8scenter:users");
  expect(
    body()
      .getByRole("link", { name: "Create namespace RoleBinding" })
      .getAttribute("href"),
  ).toBe("/rbac/rolebindings/new");
  expect(document.body.textContent).not.toContain("ClusterRoleBinding");
  const shown = body().getByLabelText(
    "Enrollment link for jane.doe",
  ) as HTMLInputElement;
  expect(shown.value).toBe(LINK);
  expect(shown.readOnly).toBe(true);
  body().getByText(/It works once and expires/);

  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Copy" }));
  });
  await waitFor(() => expect(copied).toBe(LINK));
  expect(toasts.value.map((t) => t.message)).toContain(
    "Enrollment link copied",
  );
});

for (const state of ["unavailable", "failing"] as const) {
  test(`with passkeys ${state === "unavailable" ? "unavailable" : "unknown (the check failed)"} the form asks for a password`, async () => {
    providers = state;
    render(<UserWizard onClose={() => {}} />);
    // Let the providers check settle before judging the form.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 10));
    });
    expect(body().queryByText(/sign in with a passkey/)).toBeNull();
    body().getByText("Username and password");

    type(body().getByPlaceholderText("e.g. john.doe"), "jane.doe");
    await next();
    body().getByText("Must be 8-128 characters");

    type(body().getByPlaceholderText("Minimum 8 characters"), "Sup3r-secret");
    type(body().getByPlaceholderText("Re-enter password"), "Sup3r-secret");
    await next();
    await waitFor(() => body().getByText("Summary"));
    await next(/^Create user/);
    await waitFor(() => body().getByText("User created"));
    expect(posted?.password).toBe("Sup3r-secret");
    body().getByText(/Helm chart blocks impersonation/);
    expect(body().queryByLabelText("Enrollment link for jane.doe")).toBeNull();
  });
}
