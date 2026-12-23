import { expect, type Page, test } from "@playwright/test";

async function ready(page: Page, kind: "video" | "podcast", story: string) {
  await page.goto(`/iframe.html?id=${story}&viewMode=story`);
  const media = page.locator(kind === "video" ? "video" : "audio");
  await expect
    .poll(() => media.evaluate((element: HTMLMediaElement) => element.readyState))
    .toBeGreaterThanOrEqual(2);
  await media.evaluate((element: HTMLMediaElement) => element.pause());
  await page.evaluate(() => {
    document.documentElement.dataset.escapeDocument = "original";
  });
  return media;
}

for (const kind of ["video", "podcast"] as const) {
  test(`Escape returns the native ${kind} route through the SPA and stops media`, async ({
    page,
  }, info) => {
    const viewport = info.project.name === "phone" ? "mobile" : "desktop";
    const media = await ready(page, kind, `playback-screens--${kind}-${viewport}`);
    const retained = await media.elementHandle();
    await page.keyboard.press("Escape");
    await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
    await expect(page.locator("html")).toHaveAttribute("data-escape-document", "original");
    await expect(page.locator("audio,video")).toHaveCount(0);
    await expect
      .poll(() =>
        retained?.evaluate((element: HTMLMediaElement) => element.paused && !element.isConnected),
      )
      .toBe(true);
    await expect(page).toHaveTitle("Your feed · Feedlr");
  });
}

test("Escape replaces a direct player entry and retains the return search", async ({ page }) => {
  await ready(page, "podcast", "playback-screens--podcast-return-to-history");
  await page.keyboard.press("Escape");
  const route = page.getByRole("status", { name: "Preview route" });
  await expect(page).toHaveTitle("Recently played · Feedlr");
  await expect(page.locator(".media-grid")).toBeVisible();
  await expect(route).toContainText("source=podcasts");
  await expect(route).toContainText("page=2");
  await page.getByRole("button", { name: "Back in preview" }).click();
  await expect(page).toHaveTitle("Recently played · Feedlr");
  await expect(page.locator(".media-grid")).toBeVisible();
  await expect(page.locator("audio")).toHaveCount(0);
});

test("only an open player panel blocks the video shortcut", async ({ page }) => {
  await ready(page, "video", "playback-screens--video-desktop");
  await page.getByRole("button", { name: "More settings" }).click();
  const input = page.getByRole("textbox", { name: "YouTube link" });
  await page.keyboard.press("Control+k");
  await expect(input).toHaveCount(0);
  await page.keyboard.press("Escape");
  await page.keyboard.press("Control+k");
  await expect(input).toBeVisible();
});

test("opening another video by shortcut keeps the original return page", async ({ page }) => {
  await ready(page, "podcast", "playback-screens--podcast-return-to-history");
  await page.keyboard.press("Control+k");
  await page.getByRole("textbox", { name: "YouTube link" }).fill("abcdefghijk");
  await page.getByRole("button", { name: "Open video" }).click();
  await expect(page.getByRole("status", { name: "Preview route" })).toContainText(
    "/video/abcdefghijk",
  );
  await page.getByRole("link", { name: "Close player" }).click();
  await expect(page).toHaveTitle("Recently played · Feedlr");
  await expect(page.getByRole("status", { name: "Preview route" })).toContainText(
    "source=podcasts",
  );
});

test("Close player and Escape restore the scrolled feed", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 740 });
  await ready(page, "video", "playback-screens--video-mobile");
  const close = page.getByRole("link", { name: "Close player" });
  await close.click();
  const card = page.locator('[data-media-id="preview-4"] .media-artwork-link').first();
  await card.evaluate((element) => element.scrollIntoView({ block: "center" }));
  const before = await page.evaluate(() => scrollY);
  expect(before).toBeGreaterThan(500);
  for (const action of ["close", "escape"]) {
    await card.click();
    await expect(close).toBeVisible();
    await expect.poll(() => page.evaluate(() => scrollY)).toBe(0);
    if (action === "close") {
      await close.click();
    } else {
      await page.keyboard.press("Escape");
    }
    await expect(card).toBeInViewport();
    await expect.poll(() => page.evaluate(() => scrollY)).toBe(before);
  }
});

test("two close requests before unmount go back only one page", async ({ page }) => {
  await ready(page, "podcast", "playback-screens--podcast-return-to-history");
  await page.keyboard.press("Escape");
  await expect(page).toHaveTitle("Recently played · Feedlr");
  await page.locator('nav a[href="/app"]').click();
  await expect(page).toHaveTitle("Your feed · Feedlr");
  await page.locator(".media-artwork-link").first().click();
  // Don't retain the skeleton's detached link across the player mount.
  await expect(page.getByRole("button", { name: "Player actions" })).toBeVisible();
  await page.getByRole("link", { name: "Close player" }).evaluate((link: HTMLElement) => {
    document.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
    link.click();
  });
  await expect(page.getByRole("status", { name: "Preview route" })).toHaveText("/app");
  await expect(page.locator("html")).toHaveAttribute("data-escape-document", "original");
  await expect(page).toHaveTitle("Your feed · Feedlr");
});

test("Escape rejects an external return destination", async ({ page }) => {
  const requests: string[] = [];
  page.on("request", (request) => requests.push(request.url()));
  await ready(page, "video", "playback-screens--unsafe-return");
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
  await expect(page.getByRole("status", { name: "Preview route" })).toHaveText("/app");
  expect(requests.some((url) => url.includes("untrusted.example"))).toBe(false);
});

test("menus and playlist dialogs consume Escape before the podcast route", async ({
  page,
}, info) => {
  const viewport = info.project.name === "phone" ? "mobile" : "desktop";
  await ready(page, "podcast", `playback-screens--podcast-${viewport}`);
  const actions = page.getByRole("button", { name: "Player actions" });
  await actions.click();
  await expect(page.getByRole("menu")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("menu")).toHaveCount(0);
  await expect(actions).toBeFocused();
  await expect(page.locator(".playback-podcast")).toBeVisible();
  await actions.click();
  await page.getByRole("menuitem", { name: "Add to playlist" }).click();
  const dialog = page.getByRole("dialog", { name: "Add to playlist" });
  await expect(dialog.locator(".ui-dialog-panel")).toBeVisible();
  await dialog.getByRole("button", { name: "Close dialog" }).focus();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(page.locator(".playback-podcast")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
});

test("native settings and quality menus consume Escape before closing video", async ({
  page,
}, info) => {
  const viewport = info.project.name === "phone" ? "mobile" : "desktop";
  await ready(page, "video", `playback-screens--video-${viewport}`);
  const settings = page.getByRole("button", { name: "More settings" });
  const panel = page.locator('.feedlr-panel[role="dialog"]');
  await settings.click();
  await expect(panel).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(panel).toBeHidden();
  await expect(page.locator(".playback-video")).toBeVisible();
  await settings.click();
  await panel.getByRole("button", { name: /Quality/ }).click();
  await expect(panel.getByText(/360p/)).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(panel).toBeHidden();
  await expect(page.locator(".playback-video")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
});

test("a native menu closing before the route key handler still owns its Escape", async ({
  page,
}, info) => {
  const viewport = info.project.name === "phone" ? "mobile" : "desktop";
  await ready(page, "video", `playback-screens--video-${viewport}`);
  await page.getByRole("button", { name: "More settings" }).click();
  const panel = page.locator(".feedlr-panel");
  await expect(panel).toBeVisible();
  await panel.evaluate((element) => {
    document.addEventListener(
      "keydown",
      (event) => {
        if (event.key === "Escape") {
          element.setAttribute("hidden", "");
        }
      },
      { capture: true, once: true },
    );
  });
  await page.keyboard.press("Escape");
  await expect(panel).toBeHidden();
  await expect(page.locator(".playback-video")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
});

test("fullscreen keeps the player on the first Escape", async ({ page }, info) => {
  const viewport = info.project.name === "phone" ? "mobile" : "desktop";
  await ready(page, "video", `playback-screens--video-${viewport}`);
  await page.getByRole("button", { name: "Full screen", exact: true }).click();
  await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(true);
  await page.keyboard.press("Escape");
  await expect(page.locator(".playback-video")).toBeVisible();
  // Chromium's automated key delivery can omit the browser's fullscreen shortcut.
  // The route must remain open either way; finish the native exit when necessary.
  await page.evaluate(async () => {
    if (document.fullscreenElement) {
      await document.exitFullscreen();
    }
  });
  await expect.poll(() => page.evaluate(() => !!document.fullscreenElement)).toBe(false);
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
});

test("prevented, composing, repeated and editing Escape events do not leave the player", async ({
  page,
}, info) => {
  const viewport = info.project.name === "phone" ? "mobile" : "desktop";
  await ready(page, "podcast", `playback-screens--podcast-${viewport}`);
  await page.evaluate(() => {
    const prevent = (event: KeyboardEvent) => event.preventDefault();
    window.addEventListener("keydown", prevent, { capture: true, once: true });
    document.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
    document.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, repeat: true }),
    );
    document.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, isComposing: true }),
    );
    const editing = document.createElement("input");
    editing.id = "escape-editing-fixture";
    document.querySelector(".playback-podcast")?.append(editing);
    editing.focus();
  });
  await page.keyboard.press("Escape");
  await expect(page.locator(".playback-podcast")).toBeVisible();
  await page.locator("#escape-editing-fixture").evaluate((element) => element.remove());
  await page.keyboard.press("Escape");
  await expect(page.getByRole("heading", { level: 2, name: "New releases" })).toBeVisible();
});
