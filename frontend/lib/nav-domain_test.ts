import { expect, test } from "bun:test";
import {
  DOMAIN_SECTIONS,
  getActiveDomain,
  SETTINGS_SECTION,
} from "./constants.ts";

// The Security domain's routes are spread across three URL prefixes:
// /rbac (Access Control + the landing page), /admin (webhooks), and
// /security (Posture). getActiveDomain must resolve all of them to the
// "security" domain so SecondaryNav renders the menu instead of an empty rail.

test("getActiveDomain: /rbac/overview (security landing) -> security", () => {
  expect(getActiveDomain("/rbac/overview")).toBe("security");
});

test("getActiveDomain: /rbac index -> security", () => {
  expect(getActiveDomain("/rbac")).toBe("security");
});

test("getActiveDomain: /rbac/roles -> security", () => {
  expect(getActiveDomain("/rbac/roles")).toBe("security");
});

test("getActiveDomain: /admin/validatingwebhooks -> security", () => {
  expect(getActiveDomain("/admin/validatingwebhooks")).toBe("security");
});

test("getActiveDomain: /security/policies -> security", () => {
  expect(getActiveDomain("/security/policies")).toBe("security");
});

// Regression guards for sibling domains that must NOT be swallowed.
test("getActiveDomain: /workloads/pods -> workloads", () => {
  expect(getActiveDomain("/workloads/pods")).toBe("workloads");
});

test("getActiveDomain: / -> overview", () => {
  expect(getActiveDomain("/")).toBe("overview");
});

// The change receipts live outside /tools but are listed in its nav group, so
// a receipt page keeps the Tools menu open rather than an empty rail.
test("getActiveDomain: /changes and a receipt -> tools", () => {
  expect(getActiveDomain("/changes")).toBe("tools");
  expect(getActiveDomain("/changes/6f1d3c52-4b1e-4f0a-9c53-0d7a2b8e1f64")).toBe(
    "tools",
  );
});

// A path that merely starts with the same letters is not the receipts page.
test("getActiveDomain: /changesets is not claimed by the receipts entry", () => {
  expect(getActiveDomain("/changesets")).toBeNull();
});

// Storage lists two pages under /cluster. The /cluster rule sends the
// cluster pages no section lists to Overview, but it must not take these
// two: Overview has no menu, so the Storage menu would empty on them.
test("getActiveDomain: Storage's /cluster pages and a PV detail -> storage", () => {
  expect(getActiveDomain("/cluster/pvs")).toBe("storage");
  expect(getActiveDomain("/cluster/pvs/pv-data-0")).toBe("storage");
  expect(getActiveDomain("/cluster/storageclasses")).toBe("storage");
});

test("getActiveDomain: /cluster pages no section lists -> overview", () => {
  expect(getActiveDomain("/cluster/namespaces")).toBe("overview");
});

// Nodes has its own rail entry, so the list and a node detail light it up.
test("getActiveDomain: /cluster/nodes and a node detail -> nodes", () => {
  expect(getActiveDomain("/cluster/nodes")).toBe("nodes");
  expect(getActiveDomain("/cluster/nodes/worker-1")).toBe("nodes");
  expect(getActiveDomain("/cluster/nodesx")).toBe("overview");
});

// Every menu entry must keep its own menu open, wherever its URL lives.
test("getActiveDomain: every nav item resolves to the section that lists it", () => {
  for (const section of [...DOMAIN_SECTIONS, SETTINGS_SECTION]) {
    for (const group of section.groups ?? []) {
      for (const item of group.items) {
        expect({ href: item.href, domain: getActiveDomain(item.href) }).toEqual(
          { href: item.href, domain: section.id },
        );
      }
    }
  }
});
