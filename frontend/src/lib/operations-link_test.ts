import { expect, test } from "bun:test";
import {
  eventScope,
  operationsHref,
  topologyScope,
} from "./operations-link.ts";

const pin = { clusterId: "remote", generation: "2026-12-23T00:00:00Z" };
const ref = {
  kind: "Deployment",
  apiVersion: "apps/v1",
  name: "web",
  namespace: "prod",
  uid: "uid-1",
  message: "private log",
  labels: { credential: "sensitive" },
};

test("event navigation pins the involved resource and excludes its evidence", () => {
  const href = operationsHref(pin, eventScope(ref));
  expect(href).toBe(
    "/ai/operations?clusterId=remote&generation=2026-12-23T00%3A00%3A00Z&namespace=prod&resource=deployments&name=web&uid=uid-1",
  );
  expect(eventScope({ ...ref, apiVersion: "other.example/v1" })).toBeNull();
  expect(eventScope({ ...ref, uid: "" })).toBeNull();
});

test("partial topology links preserve the name without inventing the uid", () => {
  expect(operationsHref(pin, topologyScope("Pod", "prod", "api"))).toEndWith(
    "&namespace=prod&resource=pods&name=api",
  );
  expect(topologyScope("Secret", "prod", "api")).toBeNull();
  expect(operationsHref(pin, topologyScope("Pod", "", "api"))).toBeNull();
});

test("local alerts stay local and unresolved registrations have no link", () => {
  const alert = { alert: "a-1", namespace: "prod" };
  expect(
    operationsHref(
      { clusterId: "local", generation: "local" },
      { alert: "a-1" },
    ),
  ).toBeNull();
  expect(operationsHref(pin, alert)).toBeNull();
  expect(
    operationsHref({ clusterId: "local", generation: "local" }, alert),
  ).toEndWith("&namespace=prod&alert=a-1");
  expect(operationsHref({ ...pin, generation: "unknown" }, {})).toBeNull();
});
