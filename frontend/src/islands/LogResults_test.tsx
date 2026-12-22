import { test } from "bun:test";
import { body, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { default: LogResults } = await import("./LogResults.tsx");

test("the stream's own level label wins over a guess from the text", () => {
  render(
    <LogResults
      loading={false}
      limit={1000}
      lines={[
        {
          timestamp: "1797897600000000000",
          line: "exit status 1",
          labels: { level: "error" },
        },
        {
          timestamp: "1797897601000000000",
          line: "no error found",
          labels: { level: "info" },
        },
      ]}
    />,
  );
  body().getByText("Error");
  body().getByText("Info");
});
