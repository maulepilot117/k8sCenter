import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  CLUSTER_SCOPED_KINDS,
  DOMAIN_SECTIONS,
  getActiveDomain,
  PINNABLE_KINDS,
  RESOURCE_API_KINDS,
  RESOURCE_DETAIL_PATHS,
  VERSIONED_KINDS,
  versionedListPath,
} from "./constants.ts";
import { resourceHref } from "./k8s-links.ts";
import { RESOURCE_COLUMNS } from "./resource-columns.ts";

/** The kinds the backend registers in adapter_versioned.go, read from source. */
function backendVersionedKinds(): Record<
  string,
  { kind: string; clusterScoped: boolean }
> {
  const src = readFileSync(
    join(
      import.meta.dir,
      "../../backend/internal/k8s/resources/adapter_versioned.go",
    ),
    "utf8",
  );
  const out: Record<string, { kind: string; clusterScoped: boolean }> = {};
  for (const m of src.matchAll(
    /\{kind: "([a-z]+)", kindName: "([A-Za-z]+)"[^}\n]*\}/g,
  )) {
    out[m[1]] = {
      kind: m[2],
      clusterScoped: m[0].includes("clusterScoped: true"),
    };
  }
  return out;
}

test("VERSIONED_KINDS matches the backend's versioned adapters", () => {
  const backend = backendVersionedKinds();
  expect(Object.keys(backend).length).toBe(13);
  expect(
    Object.fromEntries(
      Object.entries(VERSIONED_KINDS).map(([k, v]) => [
        k,
        { kind: v.kind, clusterScoped: v.clusterScoped },
      ]),
    ),
  ).toEqual(backend);
});

test("every versioned kind is wired into the tables, nav and links", () => {
  const navHrefs = DOMAIN_SECTIONS.flatMap((s) =>
    (s.groups ?? []).flatMap((g) => g.items.map((i) => i.href)),
  );
  for (const [kind, spec] of Object.entries(VERSIONED_KINDS)) {
    expect(RESOURCE_COLUMNS[kind]?.length ?? 0).toBeGreaterThan(1);
    expect(RESOURCE_API_KINDS[kind]).toBe(spec.kind);
    expect(RESOURCE_DETAIL_PATHS[kind]).toBe(versionedListPath(kind));
    expect(PINNABLE_KINDS.has(kind)).toBe(true);
    expect(CLUSTER_SCOPED_KINDS.has(kind)).toBe(spec.clusterScoped);
    expect(navHrefs.filter((h) => h === versionedListPath(kind))).toHaveLength(
      1,
    );
  }
});

test("detail pages belong to the section that lists their kind", () => {
  expect(getActiveDomain("/resources/resourceclaims/team/gpu")).toBe(
    "workloads",
  );
  expect(getActiveDomain("/resources/volumeattributesclasses/fast")).toBe(
    "storage",
  );
  expect(getActiveDomain("/resources/mutatingadmissionpolicies/p")).toBe(
    "security",
  );
  expect(getActiveDomain("/resources/storageversionmigrations/m")).toBe(
    "tools",
  );
});

test("references to a versioned kind link to its detail page", () => {
  expect(resourceHref("DeviceClass", undefined, "gpu")).toBe(
    "/resources/deviceclasses/gpu",
  );
  expect(resourceHref("ResourceClaim", "team", "gpu")).toBe(
    "/resources/resourceclaims/team/gpu",
  );
});
