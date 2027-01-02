import { afterEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { setStepUpHandler } from "@/lib/step-up.ts";
import {
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const original = globalThis.fetch;
setupDom({ browser: true });
const { default: AccessEditor } = await import("./AccessEditor.tsx");
afterEach(() => {
  globalThis.fetch = original;
  setStepUpHandler(null);
  setAccessToken(null);
});

async function openForm(
  passkeys: boolean | null,
  create: (attempt: number) => Response,
) {
  setAccessToken("admin-session");
  const writes: RequestInit[] = [];
  globalThis.fetch = (async (input: string, opts: RequestInit) => {
    if (opts.method === "POST") {
      expect(input).toBe("/api/v1/users");
      writes.push(opts);
      return create(writes.length);
    }
    if (input === "/api/v1/users")
      return passkeys === null
        ? new Response(null, { status: 503 })
        : Response.json({
            data: [],
            metadata: { passkeysAvailable: passkeys },
          });
    return Response.json({
      data: { items: [], total: 0, revision: 2, installationId: "test" },
    });
  }) as unknown as typeof globalThis.fetch;
  render(<AccessEditor page="Directory" />);
  await settle();
  fireEvent.click(body().getByText("Create local user"));
  await settle();
  if (passkeys !== null)
    fireEvent.input(body().getByLabelText("Username"), {
      target: { value: "sam" },
    });
  return writes;
}

const challenge = () =>
  Response.json(
    {
      error: {
        code: 428,
        reason: "step_up_required",
        message: "Confirm your identity",
        extra: { methods: ["password"], windowSeconds: 600 },
      },
    },
    { status: 428 },
  );
async function submit() {
  fireEvent.click(body().getByText("Create account"));
  await settle();
}

test("Directory creates a member after step-up and waits for first sign-in", async () => {
  let confirmations = 0;
  setStepUpHandler(async () => {
    confirmations++;
    return "granted";
  });
  const writes = await openForm(false, (n) =>
    n === 1
      ? challenge()
      : Response.json({ data: { id: "local-id" } }, { status: 201 }),
  );
  for (const label of ["Password", "Confirm password"])
    fireEvent.input(body().getByLabelText(label), {
      target: { value: "test-password" },
    });
  await submit();
  expect(confirmations).toBe(1);
  expect(writes).toHaveLength(2);
  for (const request of writes) {
    expect(JSON.parse(String(request.body))).toEqual({
      username: "sam",
      password: "test-password",
    });
    expect(new Headers(request.headers).has("X-Cluster-ID")).toBe(false);
  }
  expect(body().getByRole("status").textContent).toContain("first sign-in");
  expect(body().queryByLabelText("Password")).toBeNull();
  expect(body().queryByText("Make administrator")).toBeNull();
});

test("passkey enrollment creates a passwordless member and shows the link once", async () => {
  const enrollmentLink = {
    url: "https://example.test/enroll#one-time",
    expiresAt: "2030-01-01T00:00:00Z",
  };
  const writes = await openForm(true, () =>
    Response.json({ data: { enrollmentLink } }, { status: 201 }),
  );
  expect(body().queryByLabelText("Password")).toBeNull();
  await submit();
  expect(writes).toHaveLength(1);
  expect(JSON.parse(String(writes[0].body))).toEqual({ username: "sam" });
  expect(body().getByDisplayValue(enrollmentLink.url)).toBeTruthy();
  fireEvent.click(body().getByText("Done"));
  expect(body().queryByDisplayValue(enrollmentLink.url)).toBeNull();
});

test("a session change during step-up prevents the create retry", async () => {
  setStepUpHandler(async () => {
    setAccessToken("different-session");
    return "granted";
  });
  const writes = await openForm(true, challenge);
  await submit();
  expect(writes).toHaveLength(1);
  expect(body().getByRole("alert").textContent).toContain("session changed");
});

test("unavailable sign-in settings block creation", async () => {
  const writes = await openForm(null, challenge);
  expect(body().getByRole("alert").textContent).toContain("sign-in settings");
  await submit();
  expect(writes).toHaveLength(0);
});

test("failed link copy shows feedback and leaves the link selectable", async () => {
  const { default: ToastProvider } = await import("./ToastProvider.tsx");
  const { toasts } = await import("@/src/lib/toast-store.ts");
  const url = "https://example.test/enroll#copy";
  await openForm(true, () =>
    Response.json({
      data: { enrollmentLink: { url, expiresAt: "2030-01-01T00:00:00Z" } },
    }),
  );
  await submit();
  const view = render(<ToastProvider />);
  const clipboard = Object.getOwnPropertyDescriptor(navigator, "clipboard");
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: {
      writeText: async () => {
        throw new Error("blocked");
      },
    },
  });
  try {
    fireEvent.click(body().getByText("Copy"));
    await settle();
    expect(body().getByText(/Could not copy the link/)).toBeTruthy();
    expect(body().getByDisplayValue(url)).toBeTruthy();
  } finally {
    view.unmount();
    toasts.value = [];
    if (clipboard) Object.defineProperty(navigator, "clipboard", clipboard);
    else Reflect.deleteProperty(navigator, "clipboard");
  }
});

test("link issuance failure after creation can be recovered without a second create", async () => {
  const writes: string[] = [];
  setAccessToken("admin-session");
  let enrolled = false;
  setStepUpHandler(async () => {
    if (writes.length === 4) enrolled = true;
    return "granted";
  });
  const url = "https://example.test/enroll#replacement";
  globalThis.fetch = (async (input: string, opts: RequestInit) => {
    if (opts.method === "POST") {
      writes.push(input);
      if (input === "/api/v1/users")
        return Response.json(
          { error: { message: "Account created but link failed" } },
          { status: 500 },
        );
      if (writes.length === 2 || writes.length === 4) return challenge();
      if (enrolled)
        return Response.json(
          {
            error: {
              code: 409,
              message:
                "This account is no longer awaiting enrollment. Reopen pending enrollments.",
            },
          },
          { status: 409 },
        );
      return Response.json({
        data: { url, expiresAt: "2030-01-01T00:00:00Z" },
      });
    }
    if (input === "/api/v1/users")
      return Response.json({
        data: [
          { id: "active", username: "active", signInMethod: "passkey" },
          { id: "password", username: "password", signInMethod: "password" },
          { id: "unknown", username: "unknown" },
          ...(writes.length
            ? [
                {
                  id: "u1",
                  username: "sam",
                  signInMethod: enrolled ? "passkey" : "awaiting_enrollment",
                },
              ]
            : []),
        ],
        metadata: { passkeysAvailable: true },
      });
    return Response.json({
      data: { items: [], total: 0, revision: 2, installationId: "test" },
    });
  }) as unknown as typeof globalThis.fetch;
  render(<AccessEditor page="Directory" />);
  await settle();
  fireEvent.click(body().getByText("Create local user"));
  await settle();
  fireEvent.input(body().getByLabelText("Username"), {
    target: { value: "sam" },
  });
  await submit();
  expect(body().getByRole("alert").textContent).toContain("link failed");
  fireEvent.click(body().getByText("Check pending enrollments"));
  await settle();
  const select = () => {
    const users = body().getByLabelText(
      "Awaiting enrollment",
    ) as HTMLSelectElement;
    expect(Array.from(users.options, (option) => option.value)).toEqual([
      "",
      "u1",
    ]);
    fireEvent.change(users, { target: { value: "u1" } });
    fireEvent.click(body().getByText("Issue new link"));
  };
  select();
  await settle();
  expect(writes).toEqual([
    "/api/v1/users",
    "/api/v1/users/u1/enrollment-link?pendingOnly=1",
    "/api/v1/users/u1/enrollment-link?pendingOnly=1",
  ]);
  expect(body().getByDisplayValue(url)).toBeTruthy();
  fireEvent.click(body().getByText("Done"));
  fireEvent.click(body().getByText("Pending enrollments"));
  await settle();
  enrolled = true;
  select();
  await settle();
  expect(body().getByRole("alert").textContent).toContain(
    "Enrollment or session changed",
  );
  expect(writes).toHaveLength(3);
  // The enrollment can also finish after the list read, during step-up.
  enrolled = false;
  select();
  await settle();
  expect(writes.slice(3)).toEqual([
    "/api/v1/users/u1/enrollment-link?pendingOnly=1",
    "/api/v1/users/u1/enrollment-link?pendingOnly=1",
  ]);
  expect(body().getByRole("alert").textContent).toContain("no longer awaiting");
  expect(body().queryByDisplayValue(url)).toBeNull();
});
