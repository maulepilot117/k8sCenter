import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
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

const { default: AlertSettings } = await import("./AlertSettings.tsx");

interface Call {
  method: string;
  url: string;
  body?: Record<string, unknown>;
}
let calls: Call[] = [];
let failPut: string | null = null;
let failTest: string | null = null;
let failGet: string | null = null;

const stored = () => ({
  enabled: true,
  webhookToken: "whk-123",
  retentionDays: 14,
  rateLimit: 60,
  smtp: {
    host: "mail.local",
    port: 25,
    username: "bob",
    password: "****",
    from: "a@b.c",
    tlsInsecure: true,
  },
});

const failure = (message: string) =>
  new Response(JSON.stringify({ error: { code: 500, message } }), {
    status: 500,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  calls = [];
  failPut = failTest = failGet = null;
  setAccessToken("t");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    calls.push({
      method,
      url,
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    });
    if (url.endsWith("/alerts/test")) {
      return failTest ? failure(failTest) : json({});
    }
    if (method === "PUT") return failPut ? failure(failPut) : json({});
    if (failGet) return failure(failGet);
    return json(stored());
  }) as unknown as typeof globalThis.fetch;
});
afterEach(() => {
  globalThis.fetch = bunFetch;
});
afterAll(() => {
  globalThis.fetch = bunFetch;
});

function type(el: Element, value: string) {
  fireEvent.input(el, { target: { value } });
}
function inputFor(label: string): HTMLInputElement {
  return body().getByLabelText(label) as HTMLInputElement;
}
function button(name: string) {
  return body().getByRole("button", { name }) as HTMLButtonElement;
}
async function renderLoaded() {
  render(<AlertSettings />);
  await settle();
}
async function click(el: Element) {
  await act(async () => {
    fireEvent.click(el);
  });
  await settle();
}

test("the form shows the stored settings and the webhook token", async () => {
  await renderLoaded();
  expect(calls[0].method).toBe("GET");
  expect(calls[0].url).toContain("/v1/alerts/settings");
  expect(inputFor("SMTP host").value).toBe("mail.local");
  expect(inputFor("Port").value).toBe("25");
  expect(inputFor("Username").value).toBe("bob");
  expect(inputFor("From address").value).toBe("a@b.c");
  expect(inputFor("Rate limit (emails/hour)").value).toBe("60");
  expect(inputFor("Retention (days)").value).toBe("14");
  // Read from the environment at startup, so not editable here.
  expect(inputFor("Rate limit (emails/hour)").disabled).toBe(true);
  expect(inputFor("Retention (days)").disabled).toBe(true);
  const enabled = body().getByLabelText(/Enable alerting/) as HTMLInputElement;
  expect(enabled.checked).toBe(true);
  const tls = body().getByLabelText(
    /Skip TLS verification/,
  ) as HTMLInputElement;
  expect(tls.checked).toBe(true);
  expect(inputFor("Password").placeholder).toBe(
    "Leave empty to keep the current one",
  );
  expect(inputFor("Password").value).toBe("");
  body().getByText("whk-123");
});

test("a failed load shows the error", async () => {
  failGet = "boom";
  await renderLoaded();
  body().getByText("API error 500: boom");
  // Saving the defaults would erase the stored SMTP settings.
  expect(body().queryByRole("button", { name: "Save settings" })).toBeNull();
});

test("save sends the typed values, reports success, clears the password and reloads", async () => {
  await renderLoaded();
  type(inputFor("SMTP host"), "smtp.example.com");
  type(inputFor("Port"), "2525");
  type(inputFor("Username"), "alice");
  type(inputFor("Password"), "hunter2");
  type(inputFor("From address"), "x@y.z");
  fireEvent.click(body().getByLabelText(/Enable alerting/));
  fireEvent.click(body().getByLabelText(/Skip TLS verification/));
  await click(button("Save settings"));
  const put = calls.find((c) => c.method === "PUT");
  expect(put?.body).toEqual({
    enabled: false,
    smtp: {
      host: "smtp.example.com",
      port: 2525,
      username: "alice",
      password: "hunter2",
      from: "x@y.z",
      tlsInsecure: false,
    },
  });
  body().getByText("Settings saved");
  expect(calls.filter((c) => c.method === "GET")).toHaveLength(2);
  expect(inputFor("Password").value).toBe("");
  expect(inputFor("SMTP host").value).toBe("mail.local");
});

test("an unparseable port falls back to the default", async () => {
  await renderLoaded();
  type(inputFor("Port"), "");
  await click(button("Save settings"));
  const put = calls.find((c) => c.method === "PUT");
  expect(put?.body).toMatchObject({
    smtp: { port: 587 },
  });
});

test("a failed save shows the error and re-enables the button", async () => {
  failPut = "nope";
  await renderLoaded();
  await click(button("Save settings"));
  body().getByText("API error 500: nope");
  expect(body().queryByText("Settings saved")).toBeNull();
  expect(button("Save settings").disabled).toBe(false);
});

test("the test email request reports success or failure", async () => {
  await renderLoaded();
  await click(button("Send test email"));
  expect(
    calls.some((c) => c.method === "POST" && c.url.endsWith("/alerts/test")),
  ).toBe(true);
  body().getByText("Test email queued");

  failTest = "smtp down";
  await click(button("Send test email"));
  body().getByText("API error 500: smtp down");
  expect(body().queryByText("Test email queued")).toBeNull();
});

test("saving disables the save button while the request is in flight", async () => {
  await renderLoaded();
  let release: (r: Response) => void = () => {};
  const inner = globalThis.fetch;
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    if (init?.method === "PUT") {
      return new Promise<Response>((r) => {
        release = r;
      });
    }
    return inner(input, init);
  }) as typeof globalThis.fetch;
  await act(async () => {
    fireEvent.click(button("Save settings"));
  });
  expect(button("Saving…").disabled).toBe(true);
  await act(async () => {
    release(json({}));
  });
  await settle();
  button("Save settings");
});
