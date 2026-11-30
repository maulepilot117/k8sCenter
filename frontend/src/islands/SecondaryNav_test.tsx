import { afterAll, beforeEach, expect, test } from "bun:test";
import { body, render, settle, setupDom } from "@/src/test-utils/render.tsx";

/**
 * The Backup group lists Velero and Rubrik on the same pages, so the nav has
 * no Rubrik entry and never asks for the Rubrik status. (The status store's
 * own behaviour is covered in src/lib/rubrik-status_test.ts.)
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: SecondaryNav } = await import("./SecondaryNav.tsx");
const { DOMAIN_SECTIONS, flattenGroups } = await import("@/lib/constants.ts");

const BACKUP_PAGES = [
  "/backup/overview",
  "/backup/backups",
  "/backup/restores",
  "/backup/schedules",
  "/backup/assurance",
];

let urls: string[] = [];

beforeEach(() => {
  urls = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    urls.push(String(input));
    // Pins and anything else the chrome asks for: an empty list.
    return new Response(JSON.stringify({ data: [] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof globalThis.fetch;
});

afterAll(() => {
  globalThis.fetch = bunFetch;
});

const hrefs = () =>
  body()
    .queryAllByRole("link")
    .map((a: HTMLElement) => a.getAttribute("href"));

test("the Backup nav links its pages, with no Rubrik entry and no status read", async () => {
  const { unmount } = render(<SecondaryNav currentPath="/backup/backups" />);
  await settle();
  expect(hrefs()).toEqual(BACKUP_PAGES);
  body().getByText(`${BACKUP_PAGES.length} items`);
  expect(urls.some((u) => u.includes("/rubrik/"))).toBe(false);
  unmount();
});

test("flattenGroups lists every entry of a section in order", () => {
  const backup = DOMAIN_SECTIONS.find((s) => s.id === "backup");
  if (!backup) throw new Error("no backup section");
  expect(flattenGroups(backup).map((it) => it.href)).toEqual(BACKUP_PAGES);
  for (const section of DOMAIN_SECTIONS) {
    expect(flattenGroups(section)).toEqual(
      (section.groups ?? []).flatMap((g) => g.items),
    );
  }
});
