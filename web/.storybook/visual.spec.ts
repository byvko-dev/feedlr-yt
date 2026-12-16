import { expect, test } from "@playwright/test";
import { capture } from "./capture";

for (const story of [
  "foundation-controls--desktop",
  "foundation-feedback--desktop",
  "playback-player--podcast-keyboard-controls",
]) {
  test(`${story} reflows without overflow`, async ({ page }) => {
    await page.goto(`/iframe.html?id=${story}&viewMode=story`);
    await expect(page.locator("#storybook-root").getByRole("heading").first()).toBeVisible();
    await capture(page, story);
  });
}
