import { expect, test } from "bun:test";
import { render, settle, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { default: RadialGauge } = await import("./RadialGauge.tsx");

test("the ring fills the requested thickness, out to the frame's edge", async () => {
  const { container } = render(
    <RadialGauge
      percent={40}
      size={100}
      thickness={12}
      color="var(--success)"
      label="Health: 40%"
    />,
  );
  await settle();
  const [track, value] = container.querySelectorAll("circle");
  const radius = Number(track?.getAttribute("r"));
  const thickness = Number(track?.parentElement?.getAttribute("stroke-width"));
  expect(radius + thickness / 2).toBe(49);
  expect(radius - thickness / 2).toBe(37);
  expect(value?.getAttribute("stroke-dasharray")).toBe("40 100");
  expect(value?.getAttribute("transform")).toBe("rotate(-90 50 50)");
});

test("an empty gauge has no round end cap and a full one fills the ring", () => {
  for (const percent of [0, 100]) {
    const view = render(
      <RadialGauge
        percent={percent}
        size={80}
        thickness={6}
        color="red"
        label="Sync"
      />,
    );
    const circles = view.container.querySelectorAll("circle");
    expect(circles.length).toBe(percent === 0 ? 1 : 2);
    if (percent)
      expect(circles[1]?.getAttribute("stroke-dasharray")).toBe("100 100");
    view.unmount();
  }
});
