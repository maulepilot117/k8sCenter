import type { Page } from "@playwright/test";

// The overview is a separate authorization decision from the shell's role.
export async function mockAIOverview(page: Page, admin = true) {
  await page.route("**/api/v1/ai/operations", (route) =>
    route.fulfill({
      json: {
        data: {
          clusterId: "local",
          generation: "local",
          admin,
          monitoring: false,
          paused: false,
          backlog: 0,
          dropped: 0,
          submittedWrites: [],
        },
      },
    }),
  );
}
