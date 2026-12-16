import { expect, type Page, test } from "@playwright/test";

export async function capture(page: Page, name: string) {
  await page.evaluate(async () => {
    const images = Array.from(document.images);
    for (const image of images) {
      image.loading = "eager";
    }
    await Promise.all(images.map((image) => image.decode()));
  });
  await expect
    .poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth))
    .toBeLessThanOrEqual(0);
  if (test.info().project.use.hasTouch) {
    const smallFields = await page
      .locator('input:not([type="range"]):visible, textarea:visible, select:visible')
      .evaluateAll((fields) =>
        fields
          .map((field) => ({ tag: field.localName, size: getComputedStyle(field).fontSize }))
          .filter(({ size }) => Number.parseFloat(size) < 16),
      );
    expect(smallFields, "iOS zooms into fields smaller than 16px on focus").toEqual([]);
  }
  await page.screenshot({
    path: test.info().outputPath(`${name}.png`),
    fullPage: true,
    animations: "disabled",
  });
}
