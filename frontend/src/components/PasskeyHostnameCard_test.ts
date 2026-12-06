import { expect, test } from "bun:test";
import {
  browserLimit,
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
