import { expect, test } from "bun:test";
import { act, body, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { OperationsLink } = await import("./OperationsLink.tsx");
const { useAuth } = await import("@/lib/auth.ts");
const { selectedClusterGeneration } = await import("@/src/lib/cluster.ts");

test("entry link follows AI access and withholds stale registrations", () => {
  const auth = useAuth();
  const previous = auth.user.value;
  const gen = selectedClusterGeneration.value;
  const account = {
    id: "u",
    username: "reader",
    roles: ["user"],
    provider: "local",
    kubernetesUsername: "reader",
    kubernetesGroups: [],
  };
  const view = render(
    <OperationsLink
      pin={{ clusterId: "local", generation: "local" }}
      scope={{ namespace: "prod", alert: "a-1" }}
    />,
  );
  const link = () => body().queryByRole("link", { name: "AI Operations" });
  try {
    act(() => {
      auth.user.value = { ...account, aiEnabled: false };
    });
    expect(link()).toBeNull();
    act(() => {
      auth.user.value = { ...account, aiEnabled: true };
    });
    expect(link()?.getAttribute("href")).toBe(
      "/ai/operations?clusterId=local&generation=local&namespace=prod&alert=a-1",
    );
    act(() => {
      selectedClusterGeneration.value = "changed";
    });
    expect(link()).toBeNull();
  } finally {
    view.unmount();
    auth.user.value = previous;
    selectedClusterGeneration.value = gen;
  }
});
