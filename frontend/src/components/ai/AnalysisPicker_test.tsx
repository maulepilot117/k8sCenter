import { expect, test } from "bun:test";
import { setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { analysisTargets } = await import("./AnalysisPicker.tsx");

test("analysis links require an exact, live, same-cluster resource identity", () => {
  const pin = { clusterId: "local", generation: "local" };
  const src = {
    clusterId: pin.clusterId,
    group: "apps",
    version: "v1",
    resource: "deployments",
    namespace: "dev",
    name: "web",
    uid: "uid1",
    note: "never copy this",
  };
  const inputs = [
    { ...src, clusterId: "other" },
    { ...src, group: "other" },
    { ...src, version: "v2" },
    { ...src, uid: undefined },
    { ...src, uid: "absent" },
    { ...src, name: "../secrets" },
    { ...src, resource: "secrets" },
    src,
    src,
  ];
  expect(analysisTargets(inputs, pin, "change-history")).toEqual([
    {
      ...pin,
      group: "apps",
      version: "v1",
      resource: "deployments",
      namespace: "dev",
      name: "web",
      uid: "uid1",
    },
  ]);
  expect(analysisTargets(inputs, pin, "findings")).toEqual([]);
  expect(analysisTargets(inputs, pin, "backup")).toEqual([]);
});
