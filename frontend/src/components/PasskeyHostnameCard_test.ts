import { expect, test } from "bun:test";
import {
  browserLimit,
  type Confirmation,
  confirmationFor,
  confirmTitle,
  saveRequest,
  strandTitle,
  suggestion,
} from "./PasskeyHostnameCard.tsx";

test("browsers refuse passkeys on an IP address or over plain HTTP, except on localhost", () => {
  expect(browserLimit("10.0.0.5", "https:")).toBe("ip");
  expect(browserLimit("[fd00::1]", "https:")).toBe("ip");
  expect(browserLimit("k8s.example.com", "http:")).toBe("http");
  expect(browserLimit("k8s.example.com", "https:")).toBeNull();
  expect(browserLimit("localhost", "http:")).toBeNull();
  expect(browserLimit("app.localhost", "http:")).toBeNull();
});

test("the suggestion is this page's address, moved to https, and nothing for an IP", () => {
  expect(suggestion("k8s.example.com", "https:", "")).toEqual({
    rpId: "k8s.example.com",
    origins: "https://k8s.example.com",
  });
  expect(suggestion("k8s.example.com", "https:", "8443")).toEqual({
    rpId: "k8s.example.com",
    origins: "https://k8s.example.com:8443",
  });
  expect(suggestion("k8s.example.com", "http:", "8080")).toEqual({
    rpId: "k8s.example.com",
    origins: "https://k8s.example.com",
  });
  expect(suggestion("192.168.1.20", "http:", "30080")).toEqual({
    rpId: "",
    origins: "",
  });
});

test("the strand dialog says so when the admin's own passkeys stop working", () => {
  expect(strandTitle(true)).toBe("This change stops your own passkeys working");
  expect(strandTitle(false)).toBe("Change the passkey hostname");
});

test("each confirming 409 maps to the confirmation it asks for; others ask none", () => {
  expect(confirmationFor("passkeys_would_strand")).toBe("strand");
  expect(confirmationFor("passkey_origin_unlisted")).toBe("origin");
  expect(confirmationFor("passkey_hostname_preset")).toBeNull();
  expect(confirmationFor("toString")).toBeNull();
  expect(confirmationFor(undefined)).toBeNull();
});

test("a save sends the page's address and keeps confirmations already given", () => {
  const none = new Set<Confirmation>();
  expect(
    saveRequest(
      " k8s.example.com ",
      "https://k8s.example.com\nhttps://k8s.example.com:8443",
      "http://10.0.0.5:30080",
      none,
    ),
  ).toEqual({
    rpId: "k8s.example.com",
    origins: ["https://k8s.example.com", "https://k8s.example.com:8443"],
    pageOrigin: "http://10.0.0.5:30080",
    confirmStrand: false,
    confirmOrigin: false,
  });
  const both = saveRequest(
    "k8s.example.com",
    "https://k8s.example.com",
    "http://10.0.0.5:30080",
    new Set<Confirmation>(["origin", "strand"]),
  );
  expect(both.confirmOrigin).toBe(true);
  expect(both.confirmStrand).toBe(true);
});

test("the unlisted-address dialog has its own title", () => {
  expect(confirmTitle("origin", true)).toBe(
    "Passkeys will not work at this address",
  );
  expect(confirmTitle("strand", true)).toBe(strandTitle(true));
  expect(confirmTitle("strand", false)).toBe(strandTitle(false));
});
