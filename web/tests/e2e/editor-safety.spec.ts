import { expect, test, type Page } from "@playwright/test";
import { apiAs, signIn, unique } from "./helpers";

// Desktop only (see playwright.config.ts): these cover the editor's safety nets.

const openPost = async (page: Page, slug: string) => {
  await page.goto(`/posts/${slug}`);
  await expect(page.getByLabel("Post body in Markdown")).toBeVisible();
};

const backupKey = (slug: string) => `burzblog:unsaved:${slug}`;

test("the recovered copy stays intact while the banner is up", async ({
  page,
  request,
}) => {
  const api = await apiAs(request);
  const slug = `recover-${unique()}`;
  const created = await api.createPost(slug, "Recover", "server text\n", true);
  await signIn(page);
  // Seed from the posts list: leaving an open editor would clear a clean backup.
  const stored = JSON.stringify({
    draft: {
      slug,
      title: "Recover",
      description: "",
      body: "kept in the browser\n",
      coverUrl: "",
      coverAlt: "",
      extra: "",
      tags: [],
      author: "",
      seoTitle: "",
      seoDescription: "",
      canonicalUrl: "",
      featured: false,
      publishedOn: null,
      updatedOn: null,
    },
    version: created.version,
    at: Date.now(),
  });
  await page.evaluate(
    ([key, value]) => localStorage.setItem(key!, value!),
    [backupKey(slug), stored],
  );
  await page.goto(`/posts/${slug}`);
  const banner = page.getByRole("alert").filter({ hasText: "still in this browser" });
  await expect(banner).toBeVisible();

  // Nothing can be typed over the offer, so it cannot be overwritten or lost.
  await expect(page.locator(".write-column")).toHaveJSProperty("inert", true);
  await page.waitForTimeout(900);
  expect(await page.evaluate((key) => localStorage.getItem(key), backupKey(slug))).toBe(
    stored,
  );

  // Choosing unlocks the editor, and new typing is backed up again.
  await banner.getByRole("button", { name: "Bring them back" }).click();
  const body = page.getByLabel("Post body in Markdown");
  await expect(body).toHaveValue("kept in the browser\n");
  await expect(page.locator(".write-column")).toHaveJSProperty("inert", false);
  await body.fill("typed after restoring\n");
  await expect
    .poll(() => page.evaluate((key) => localStorage.getItem(key), backupKey(slug)))
    .toContain("typed after restoring");
});

test("Use theirs asks first and Compare lists changed settings", async ({
  page,
  request,
}) => {
  const api = await apiAs(request);
  const slug = `clash-${unique()}`;
  const created = await api.createPost(slug, "Shared title", "one\n", true);
  const theirs = await request.put(`/api/posts/${slug}`, {
    headers: api.headers,
    data: {
      version: created.version,
      slug,
      title: "Their title",
      body: "one\n",
      tags: ["theirs"],
    },
  });
  expect(theirs.status()).toBe(200);

  await signIn(page);
  // Open on the older version so this tab clashes with the terminal's save.
  await page.route(`**/api/posts/${slug}`, (route) =>
    route.request().method() === "GET"
      ? route.fulfill({
          json: { ...created, slug, title: "Shared title", body: "one\n", tags: [] },
        })
      : route.fallback(),
  );
  await openPost(page, slug);
  await page.unroute(`**/api/posts/${slug}`);
  const body = page.getByLabel("Post body in Markdown");
  await body.fill("my words\n");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  const conflict = page.getByRole("alert").filter({ hasText: "saved a newer version" });
  await expect(conflict).toBeVisible();

  await conflict.getByRole("button", { name: "Compare" }).click();
  const settings = conflict.getByRole("region", { name: "Setting differences" });
  await expect(settings).toContainText("Title");
  await expect(settings).toContainText("Their title");
  await expect(settings).toContainText("Tags");
  await expect(settings).toContainText("theirs");

  // Cancelling keeps the writer's text.
  await conflict.getByRole("button", { name: "Use theirs" }).click();
  const confirm = page.getByRole("dialog", { name: "Use their version?" });
  await expect(confirm).toBeVisible();
  await confirm.getByRole("button", { name: "Cancel" }).click();
  await expect(confirm).toHaveCount(0);
  await expect(body).toHaveValue("my words\n");
  await expect(conflict).toBeVisible();

  await conflict.getByRole("button", { name: "Use theirs" }).click();
  await confirm.getByRole("button", { name: "Use theirs" }).click();
  await expect(conflict).toHaveCount(0);
  await expect(body).toHaveValue("one\n");
});

test("a draft too long for keepalive is backed up before the page goes", async ({
  page,
  request,
}) => {
  const api = await apiAs(request);
  const slug = `long-${unique()}`;
  await api.createPost(slug, "Long", "short\n", true);
  await signIn(page);
  await openPost(page, slug);

  const long = `${"a".repeat(65_000)}the last edit\n`;
  // Block the save so only the browser copy can hold the text.
  await page.route(`**/api/posts/${slug}`, (route) =>
    route.request().method() === "PUT" ? route.abort() : route.fallback(),
  );
  await page.getByLabel("Post body in Markdown").fill(long);
  // Closing the tab fires pagehide before the 600 ms backup timer would.
  const backup = await page.evaluate((key) => {
    window.dispatchEvent(new Event("pagehide"));
    return localStorage.getItem(key);
  }, backupKey(slug));
  expect(backup).not.toBeNull();
  expect(JSON.parse(backup!).draft.body).toBe(long);
  expect(long.length).toBeGreaterThan(60_000);

  await page.unroute(`**/api/posts/${slug}`);
  // The browser asks before leaving a page with unsaved writing.
  page.once("dialog", (dialog) => void dialog.accept());
  await page.reload();
  await expect(
    page.getByRole("alert").filter({ hasText: "still in this browser" }),
  ).toBeVisible();
});
