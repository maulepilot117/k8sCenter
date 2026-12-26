import { expect, test } from "bun:test";
import { body, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { deadlineNotice, InvestigationClock, timeLeft } = await import(
  "./InvestigationClock.tsx"
);

test("the countdown uses the absolute deadline and rounds partial seconds up", () => {
  const deadline = Date.parse("2026-01-01T00:10:00Z");
  expect(timeLeft(deadline, deadline - 600000)).toBe("10:00");
  expect(timeLeft(deadline, deadline - 59001)).toBe("1:00");
  expect(timeLeft(deadline, deadline - 1)).toBe("0:01");
  expect(timeLeft(deadline, deadline + 10000)).toBe("0:00");
});

test("the active clock pauses through approval, estimates on resume, then uses authoritative detail", () => {
  const now = Date.now();
  const props = {
    deadline: now + 300000,
    approval: true,
    followUp: false,
    timing: { timingV2: true, pausedSeconds: 45 },
  };
  const { rerender } = render(<InvestigationClock {...props} />);
  expect(
    body().getByRole("timer", { name: "Approval window remaining" })
      .textContent,
  ).toBe("5:00 left");
  body().getByText("Active time paused · 0:45 left");
  expect(body().queryByText(/Time keeps running/)).toBeNull();
  rerender(
    <InvestigationClock {...props} approval={false} resumedAt={now - 5000} />,
  );
  expect(
    body().getByRole("timer", { name: "Estimated active time remaining" })
      .textContent,
  ).toBe("0:40 left");
  rerender(
    <InvestigationClock
      {...props}
      approval={false}
      timing={{
        timingV2: true,
        activeDeadline: new Date(now + 12000).toISOString(),
      }}
    />,
  );
  expect(
    body().getByRole("timer", { name: "Active time remaining" }).textContent,
  ).toBe("0:12 left");
  rerender(<InvestigationClock {...props} approval={false} followUp />);
  body().getByText("Active time paused · 0:45 left");
  body().getByRole("timer", { name: "Authorization remaining" });
  rerender(
    <InvestigationClock
      {...props}
      approval={false}
      followUp
      idleExpiry={new Date(now + 15000).toISOString()}
    />,
  );
  expect(
    body().getByRole("timer", { name: "15-minute idle window remaining" })
      .textContent,
  ).toBe("0:15 left");
  body().getByText("Active time paused · 0:45 left");
  rerender(
    <InvestigationClock
      {...props}
      approval={false}
      idleExpiry={new Date(now + 900000).toISOString()}
    />,
  );
  body().getByRole("timer", { name: "Authorization remaining" });
});

test("unlimited active time still shows authorization expiry, while old approvals use a single clock", () => {
  const props = {
    deadline: Date.now() + 60000,
    approval: false,
    followUp: false,
  };
  const { rerender } = render(
    <InvestigationClock {...props} timing={{ timingV2: true }} />,
  );
  body().getByRole("timer", { name: "Authorization remaining" });
  body().getByText("No active time limit");
  rerender(<InvestigationClock {...props} approval timing={{}} />);
  body().getByRole("timer", { name: "Investigation time remaining" });
  body().getByText(/Time keeps running during approval/);
});

test("a paused active deadline cannot close approval, and a resumed clock cannot outlast authorization", () => {
  const now = Date.now();
  const props = {
    deadline: now + 20000,
    approval: true,
    followUp: false,
    timing: {
      timingV2: true,
      activeDeadline: new Date(now - 1000).toISOString(),
      pausedSeconds: 90,
    },
  };
  const { rerender } = render(<InvestigationClock {...props} />);
  body().getByRole("timer", { name: "Approval window remaining" });
  body().getByText("Active time paused · 1:30 left");
  expect(body().queryByText(/model may not have time/)).toBeNull();
  rerender(<InvestigationClock {...props} approval={false} resumedAt={now} />);
  expect(
    body().getByRole("timer", { name: "Authorization remaining" }).textContent,
  ).toBe("0:20 left");
  rerender(
    <InvestigationClock {...props} approval={false} resumedAt={now - 91000} />,
  );
  body().getByText(
    /Estimated active time elapsed.*Waiting for the final status/,
  );
});

test("only confirmed active timeouts blame active time, retaining uncertain delivery warnings", () => {
  expect(deadlineNotice("expired", false, true, "active_timeout")).toContain(
    "Active time limit",
  );
  expect(deadlineNotice("uncertain", true, true, "active_timeout")).toMatch(
    /Active time limit.*Check usage/,
  );
  expect(deadlineNotice("uncertain", true, true)).toMatch(
    /authorization expired.*Check usage/,
  );
  expect(deadlineNotice("paused", true, true)).toContain(
    "authorization expired",
  );
  expect(deadlineNotice("complete", true, true)).toBeUndefined();
});

test("deadline messages preserve delivery uncertainty and never reinterpret final results", () => {
  expect(deadlineNotice("uncertain", false)).toBeUndefined();
  expect(deadlineNotice("uncertain", true)).toContain("Check usage");
  expect(deadlineNotice("expired", false)).toContain("expired");
  expect(deadlineNotice("expired", true)).toContain("time limit");
  expect(deadlineNotice("paused", true)).toContain("time limit");
  expect(deadlineNotice("awaiting_consent", true)).toContain(
    "Check the latest thread and usage",
  );
  for (const state of ["complete", "denied", "quota", "canceled"]) {
    expect(deadlineNotice(state, true)).toBeUndefined();
  }
});
