import { afterEach, beforeEach, expect, test } from "bun:test";
import { apiDelete, setAccessToken } from "@/lib/api.ts";
import {
  requestStepUp,
  STEP_UP_REQUIRED,
  type StepUpChallenge,
  type StepUpOutcome,
} from "@/lib/step-up.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: StepUpDialog } = await import("./StepUpDialog.tsx");
const { ConfirmDialog } = await import("@/components/ui/ConfirmDialog.tsx");

interface Call {
  method: string;
  url: string;
  body?: unknown;
}
let calls: Call[] = [];
/** Answers each request; the test replaces it per scenario. */
let respond: (call: Call) => Response | Promise<Response> = () => json(null);

/** A response the test releases later. */
function deferred(): {
  promise: Promise<Response>;
  resolve: (r: Response) => void;
} {
  let resolve!: (r: Response) => void;
  const promise = new Promise<Response>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

beforeEach(() => {
  calls = [];
  setAccessToken("t");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const call: Call = {
      method: init?.method ?? "GET",
      url: String(input),
      body: typeof init?.body === "string" ? JSON.parse(init.body) : undefined,
    };
    calls.push(call);
    return respond(call);
  }) as typeof globalThis.fetch;
});

afterEach(() => {
  globalThis.fetch = bunFetch;
  respond = () => json(null);
});

const passwordChallenge: StepUpChallenge = {
  methods: ["password"],
  windowSeconds: 600,
};
const oidcChallenge: StepUpChallenge = {
  methods: ["oidc"],
  windowSeconds: 600,
};

const error = (
  status: number,
  message: string,
  headers: Record<string, string> = {},
) =>
  new Response(JSON.stringify({ error: { code: status, message } }), {
    status,
    headers: { "Content-Type": "application/json", ...headers },
  });

const status = (active: boolean) =>
  json({
    active,
    remainingSeconds: active ? 600 : 0,
    methods: ["oidc"],
    windowSeconds: 600,
  });

/** Starts a confirmation and returns its outcome, still pending. */
async function ask(
  challenge: StepUpChallenge,
): Promise<{ outcome: Promise<StepUpOutcome> }> {
  let outcome!: Promise<StepUpOutcome>;
  await act(async () => {
    outcome = requestStepUp(challenge);
  });
  return { outcome };
}

/** Whether a promise has settled, without waiting for it. */
async function settled(p: Promise<unknown>): Promise<boolean> {
  let done = false;
  p.then(
    () => {
      done = true;
    },
    () => {
      done = true;
    },
  );
  await settle();
  return done;
}

function dialog() {
  return body().queryByRole("dialog", { name: "Confirm it's you" });
}

function typePassword(value: string) {
  fireEvent.input(body().getByLabelText("Password"), { target: { value } });
}

test("renders nothing until a confirmation is asked for", async () => {
  render(<StepUpDialog />);
  expect(dialog()).toBeNull();
  await ask(passwordChallenge);
  expect(dialog()).not.toBeNull();
  expect(body().getByText(/stay unlocked for 10 minutes/)).toBeTruthy();
});

test("the right password opens the window and closes the dialog", async () => {
  respond = () => status(true);
  render(<StepUpDialog />);
  const { outcome } = await ask(passwordChallenge);

  typePassword("hunter22");
  fireEvent.click(body().getByRole("button", { name: "Confirm" }));
  await settle();

  expect(await outcome).toBe("granted");
  expect(calls).toEqual([
    {
      method: "POST",
      url: "/api/v1/auth/stepup/password",
      body: { password: "hunter22" },
    },
  ]);
  expect(dialog()).toBeNull();
});

test("a wrong password says so and keeps the dialog open for another try", async () => {
  respond = () => error(403, "incorrect password");
  render(<StepUpDialog />);
  const { outcome } = await ask(passwordChallenge);

  typePassword("wrong");
  fireEvent.click(body().getByRole("button", { name: "Confirm" }));
  await settle();
  expect(body().getByRole("alert").textContent).toBe("Incorrect password.");
  expect(await settled(outcome)).toBe(false);

  respond = () => status(true);
  typePassword("right");
  fireEvent.click(body().getByRole("button", { name: "Confirm" }));
  await settle();
  expect(await outcome).toBe("granted");
});

test("too many attempts names the wait", async () => {
  respond = () => error(429, "too many attempts", { "Retry-After": "42" });
  render(<StepUpDialog />);
  await ask(passwordChallenge);
  typePassword("x");
  fireEvent.click(body().getByRole("button", { name: "Confirm" }));
  await settle();
  expect(body().getByRole("alert").textContent).toBe(
    "Too many attempts. Try again in 42 seconds.",
  );
});

test("Cancel answers cancelled", async () => {
  render(<StepUpDialog />);
  const { outcome } = await ask(passwordChallenge);
  fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  expect(await outcome).toBe("cancelled");
  expect(dialog()).toBeNull();
});

test("Escape cancels this dialog without reaching the dialog underneath", async () => {
  let underneath = 0;
  const onUnderneath = (e: KeyboardEvent) => {
    if (e.key === "Escape") underneath++;
  };
  globalThis.addEventListener("keydown", onUnderneath);
  try {
    render(<StepUpDialog />);
    const { outcome } = await ask(passwordChallenge);
    act(() => {
      body()
        .getByLabelText("Password")
        .dispatchEvent(
          new KeyboardEvent("keydown", { key: "Escape", bubbles: true }),
        );
    });
    expect(await outcome).toBe("cancelled");
    expect(underneath).toBe(0);
  } finally {
    globalThis.removeEventListener("keydown", onUnderneath);
  }
});

test("a password answer that arrives after Cancel neither grants nor marks the next challenge", async () => {
  render(<StepUpDialog />);
  for (const late of [
    () => status(true),
    () => error(403, "incorrect password"),
  ]) {
    const pending = deferred();
    respond = () => pending.promise;
    const first = await ask(passwordChallenge);
    typePassword("hunter22");
    fireEvent.click(body().getByRole("button", { name: "Confirm" }));
    await settle();
    fireEvent.click(body().getByRole("button", { name: "Cancel" }));
    expect(await first.outcome).toBe("cancelled");

    const second = await ask(passwordChallenge);
    await act(async () => {
      pending.resolve(late());
    });
    await settle();
    expect(await settled(second.outcome)).toBe(false);
    expect(body().queryByRole("alert")).toBeNull();
    expect(
      (body().getByLabelText("Password") as HTMLInputElement).disabled,
    ).toBe(false);
    fireEvent.click(body().getByRole("button", { name: "Cancel" }));
    expect(await second.outcome).toBe("cancelled");
  }
});

test("a passkey-first challenge falls back to the password form until passkeys ship", async () => {
  render(<StepUpDialog />);
  await ask({ methods: ["passkey", "password"], windowSeconds: 600 });
  expect(body().getByLabelText("Password")).toBeTruthy();
});

// --- OIDC popup ---

interface FakePopup {
  closed: boolean;
  opener: unknown;
  location: { href: string };
  close: () => void;
}

let openCalls: Array<[string, string, string]> = [];
let originalOpen: typeof globalThis.open;

function stubOpen(popup: FakePopup | null) {
  openCalls = [];
  originalOpen = globalThis.open;
  globalThis.open = ((url: string, name: string, features: string) => {
    openCalls.push([url, name, features]);
    return popup;
  }) as typeof globalThis.open;
}

function fakePopup(): FakePopup {
  const p: FakePopup = {
    closed: false,
    opener: {},
    location: { href: "" },
    close: () => {
      p.closed = true;
    },
  };
  return p;
}

afterEach(() => {
  if (originalOpen) globalThis.open = originalOpen;
});

const started = () =>
  json({ authorizationUrl: "https://idp.example/authorize?x=1" });

test("OIDC: the popup goes to the IdP and success is learned only from the status poll", async () => {
  const popup = fakePopup();
  stubOpen(popup);
  let active = false;
  respond = (c) => (c.url.endsWith("/oidc/start") ? started() : status(active));
  render(<StepUpDialog pollMs={5} />);
  const { outcome } = await ask(oidcChallenge);

  fireEvent.click(body().getByRole("button", { name: "Sign in" }));
  await settle();
  expect(openCalls).toHaveLength(1);
  expect(popup.opener).toBeNull();
  expect(popup.location.href).toBe("https://idp.example/authorize?x=1");
  expect(calls[0]).toEqual({
    method: "POST",
    url: "/api/v1/auth/stepup/oidc/start",
    body: {},
  });

  // A message claiming success, from any window, changes nothing.
  act(() => {
    globalThis.dispatchEvent(
      new MessageEvent("message", { data: { stepUp: "done", active: true } }),
    );
  });
  expect(await settled(outcome)).toBe(false);
  expect(body().getByText(/Waiting for you to sign in/)).toBeTruthy();

  active = true;
  await settle();
  expect(await outcome).toBe("granted");
  expect(popup.closed).toBe(true);
  expect(dialog()).toBeNull();
});

test("OIDC: a popup closed before confirming offers to open sign-in again or cancel", async () => {
  const popup = fakePopup();
  stubOpen(popup);
  respond = (c) => (c.url.endsWith("/oidc/start") ? started() : status(false));
  render(<StepUpDialog pollMs={5} />);
  const { outcome } = await ask(oidcChallenge);

  fireEvent.click(body().getByRole("button", { name: "Sign in" }));
  await settle();
  popup.closed = true;
  await settle();

  expect(
    body().getByText(/closed before your identity was confirmed/),
  ).toBeTruthy();
  expect(
    body().getByRole("button", { name: "Open sign-in again" }),
  ).toBeTruthy();
  fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  expect(await outcome).toBe("cancelled");
});

test("OIDC: the grant still completes after the popup handle reads closed", async () => {
  const popup = fakePopup();
  stubOpen(popup);
  let active = false;
  respond = (c) => (c.url.endsWith("/oidc/start") ? started() : status(active));
  render(<StepUpDialog pollMs={5} />);
  const { outcome } = await ask(oidcChallenge);

  fireEvent.click(body().getByRole("button", { name: "Sign in" }));
  await settle();
  // An IdP's Cross-Origin-Opener-Policy cuts the handle mid sign-in.
  popup.closed = true;
  await settle();
  expect(
    body().getByText(/closed before your identity was confirmed/),
  ).toBeTruthy();

  active = true;
  await settle();
  expect(await outcome).toBe("granted");
});

test("OIDC: a start that returns after Cancel leaves the next challenge idle", async () => {
  const popup = fakePopup();
  stubOpen(popup);
  const pending = deferred();
  respond = (c) =>
    c.url.endsWith("/oidc/start") ? pending.promise : status(false);
  render(<StepUpDialog pollMs={5} />);
  const first = await ask(oidcChallenge);
  fireEvent.click(body().getByRole("button", { name: "Sign in" }));
  await settle();
  fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  expect(await first.outcome).toBe("cancelled");

  const second = await ask(oidcChallenge);
  await act(async () => {
    pending.resolve(started());
  });
  await settle();
  expect(popup.location.href).toBe("");
  expect(popup.closed).toBe(true);
  expect(
    body().getByText(/Sign in to your identity provider again in a new window/),
  ).toBeTruthy();
  expect(await settled(second.outcome)).toBe(false);
});

test("OIDC: a blocked popup switches to a full redirect back to this page", async () => {
  stubOpen(null);
  respond = () => started();
  const assigned: string[] = [];
  const originalAssign = globalThis.location.assign;
  globalThis.location.assign = ((url: string | URL) => {
    assigned.push(String(url));
  }) as typeof globalThis.location.assign;
  try {
    render(<StepUpDialog pollMs={5} />);
    await ask(oidcChallenge);
    fireEvent.click(body().getByRole("button", { name: "Sign in" }));
    await settle();
    expect(body().getByText(/blocked the sign-in window/)).toBeTruthy();

    fireEvent.click(
      body().getByRole("button", { name: "Continue in this tab" }),
    );
    await settle();
    const here = globalThis.location.pathname + globalThis.location.search;
    expect(calls).toEqual([
      {
        method: "POST",
        url: "/api/v1/auth/stepup/oidc/start",
        body: { redirect: true, returnPath: here },
      },
    ]);
    expect(assigned).toEqual(["https://idp.example/authorize?x=1"]);
  } finally {
    globalThis.location.assign = originalAssign;
  }
});

// AE6: the confirmation the action came from stays mounted through the
// popup step-up, and the action completes after the retry.
test("AE6: a pending delete confirmation survives an OIDC step-up and completes", async () => {
  const popup = fakePopup();
  stubOpen(popup);
  let granted = false;
  respond = (c) => {
    if (c.url.endsWith("/oidc/start")) return started();
    if (c.url.endsWith("/auth/stepup")) return status(granted);
    if (c.method === "DELETE") {
      return granted
        ? new Response(null, { status: 204 })
        : new Response(
            JSON.stringify({
              error: {
                code: 428,
                message: "confirm your identity to continue",
                reason: STEP_UP_REQUIRED,
                extra: { methods: ["oidc"], windowSeconds: 600 },
              },
            }),
            { status: 428 },
          );
    }
    return json(null);
  };

  const deletion: { done?: Promise<void> } = {};
  render(
    <>
      <ConfirmDialog
        title="Delete user bob"
        confirmLabel="Delete"
        onConfirm={() => {
          deletion.done = apiDelete("/v1/users/bob");
        }}
        onCancel={() => {}}
      />
      <StepUpDialog pollMs={5} />
    </>,
  );

  fireEvent.click(body().getByRole("button", { name: "Delete" }));
  await settle();
  expect(dialog()).not.toBeNull();

  fireEvent.click(body().getByRole("button", { name: "Sign in" }));
  await settle();
  granted = true;
  await settle();

  expect(deletion.done).toBeDefined();
  await deletion.done;
  expect(dialog()).toBeNull();
  expect(body().getByRole("dialog", { name: "Delete user bob" })).toBeTruthy();
  expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(2);
});
