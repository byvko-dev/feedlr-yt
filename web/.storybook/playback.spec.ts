import { expect, test } from "@playwright/test";

for (const kind of ["video", "podcast"] as const) {
  for (const size of ["default", "narrow", "landscape"] as const) {
    test(`${kind} screen keeps compact chrome and usable controls at ${size}`, async ({
      page,
    }, testInfo) => {
      if (size !== "default" && testInfo.project.name !== "phone") {
        test.skip();
      }
      if (size === "narrow") {
        await page.setViewportSize({ width: 320, height: 740 });
      } else if (size === "landscape") {
        await page.setViewportSize({ width: 844, height: 390 });
      }
      const viewport = testInfo.project.name === "phone" ? "mobile" : "desktop";
      await page.goto(`/iframe.html?id=playback-screens--${kind}-${viewport}&viewMode=story`);
      await expect(page.locator(".playback-toolbar")).toBeVisible();
      const media = page.locator(kind === "video" ? "video" : "audio");
      await expect
        .poll(() => media.evaluate((element: HTMLMediaElement) => element.readyState))
        .toBeGreaterThanOrEqual(2);
      await media.evaluate((element: HTMLMediaElement) => element.pause());
      const geometry = await page.evaluate(() => {
        const toolbar = document.querySelector(".playback-toolbar");
        const identity = document.querySelector(".playback-identity");
        const trigger = document.querySelector(".playback-menu-trigger");
        if (!toolbar || !identity || !trigger) {
          throw new Error("The playback header is incomplete");
        }
        return {
          header: toolbar.getBoundingClientRect().toJSON(),
          identity: identity.getBoundingClientRect().toJSON(),
          trigger: trigger.getBoundingClientRect().toJSON(),
          width: window.innerWidth,
          height: window.innerHeight,
          scrollWidth: document.documentElement.scrollWidth,
          scrollHeight: document.documentElement.scrollHeight,
          background: getComputedStyle(toolbar).background,
        };
      });
      expect(geometry.header.x).toBe(0);
      expect(geometry.header.y).toBe(0);
      expect(geometry.header.width).toBe(geometry.width);
      expect(geometry.header.height).toBeLessThanOrEqual(68);
      expect(geometry.background).toContain(kind === "video" ? "linear-gradient" : "rgb(0, 0, 0)");
      expect(
        Math.abs(
          geometry.identity.y +
            geometry.identity.height / 2 -
            geometry.trigger.y -
            geometry.trigger.height / 2,
        ),
      ).toBeLessThan(2);
      expect(geometry.scrollWidth).toBeLessThanOrEqual(geometry.width);
      await expect(page.getByRole("button", { name: "Player actions" })).toHaveCount(1);
      await expect(page.locator(".playback-toolbar .ui-badge")).toHaveCount(0);
      await expect(page.locator(".playback-toolbar button")).toHaveCount(1);
      if (kind === "video") {
        const stage = await page.locator(".playback-video-stage").boundingBox();
        expect(stage?.x).toBe(0);
        expect(stage?.y).toBe(0);
        expect(stage?.width).toBe(geometry.width);
        expect(stage?.height).toBe(geometry.height);
        expect(await media.boundingBox()).toEqual(stage);
        await expect(media).toHaveCSS("object-fit", "contain");
        expect(geometry.scrollHeight).toBeLessThanOrEqual(geometry.height);
        await expect(page.locator(".feedlr-controls")).toHaveCount(1);
        if (viewport === "mobile") {
          if (size !== "landscape") {
            const row = await page.locator(".fp-row").boundingBox();
            expect(row && row.y + row.height).toBe(geometry.height - 16);
            await expect(media).toHaveCSS("padding-bottom", "0px");
          }
          const forward = page.getByRole("button", { name: "Forward 10 seconds" });
          await expect(forward).toBeInViewport();
          const position = () => media.evaluate((v: HTMLVideoElement) => v.currentTime);
          const before = await position();
          await forward.tap();
          await expect.poll(position).toBeCloseTo(before + 10, 1);
          if (size === "landscape") {
            await page.touchscreen.tap(120, 150);
            await expect(page.locator(".fp-idle")).toBeVisible();
            // A second tap over the hidden Play button must still seek.
            await page.touchscreen.tap(427, 195);
            await page.touchscreen.tap(427, 195);
            await expect.poll(position).toBeCloseTo(before + 20, 1);
            await expect(media).toHaveJSProperty("paused", true);
          }
          await expect(page.locator(".fp-preview")).toBeHidden();
          await expect(page.getByRole("slider", { name: "Volume" })).toBeHidden();
        } else {
          await expect(page.getByRole("slider", { name: "Volume" })).toBeInViewport();
          await expect(page.getByRole("button", { name: /mute/i })).toHaveCount(0);
        }
        await expect(page.getByRole("button", { name: "More settings" })).toBeInViewport();
      } else {
        const controls = await page.locator(".playback-podcast-controls").boundingBox();
        const notes = await page.locator(".playback-notes").boundingBox();
        expect(controls?.y).toBeLessThan(notes?.y ?? 0);
        if (size !== "landscape") {
          const play = await page.getByRole("button", { name: "Play episode" }).boundingBox();
          expect((play?.y ?? 0) + (play?.height ?? 0)).toBeLessThan(geometry.height);
        }
        const skips = await page
          .locator(".playback-transport .ui-icon-button svg")
          .evaluateAll((icons) =>
            icons.map((icon) => {
              const glyph = icon.getBoundingClientRect();
              const count = icon.querySelector("text")?.getBoundingClientRect();
              if (!count) {
                throw new Error("The skip counter is missing");
              }
              return {
                glyphX: glyph.x + glyph.width / 2,
                countX: count.x + count.width / 2,
                glyphY: glyph.y + glyph.height / 2,
                countY: count.y + count.height / 2,
              };
            }),
          );
        for (const skip of skips) {
          expect(Math.abs(skip.glyphX - skip.countX)).toBeLessThan(1);
          expect(Math.abs(skip.glyphY - skip.countY)).toBeLessThan(3);
        }
      }
      await page.evaluate(async () =>
        Promise.all(
          Array.from(document.images)
            .filter((image) => image.currentSrc && getComputedStyle(image).visibility === "visible")
            .map((image) => image.decode()),
        ),
      );
      await page.screenshot({
        path: testInfo.outputPath(`${kind}-${viewport}-${size}.png`),
        fullPage: true,
        animations: "disabled",
      });
    });
  }
}

test("mounting YouTube leaves the player in place and clears the toolbar", async ({
  page,
  isMobile,
}) => {
  await page.addInitScript(() => {
    Object.assign(window, {
      YT: {
        Player: class {
          constructor(node: HTMLElement) {
            const frame = document.createElement("iframe");
            frame.style.cssText = node.style.cssText;
            node.replaceWith(frame);
          }
        },
      },
    });
  });
  const viewport = isMobile ? "mobile" : "desktop";
  await page.goto(`/iframe.html?id=playback-screens--video-${viewport}&viewMode=story`);
  const engine = page.locator(".playback-video-engine");
  await page.getByRole("button", { name: "More settings" }).click();
  const before = await engine.boundingBox();
  await page.getByRole("button", { name: "Use YouTube player" }).click();
  const frame = engine.locator("iframe");
  await expect(frame).toBeAttached();
  expect(await engine.boundingBox()).toEqual(before);
  const height = await frame.evaluate((el: HTMLIFrameElement) => el.contentWindow?.innerHeight);
  expect(height).toBe((before?.height ?? 0) - 64);
});

test("desktop controls wait for input when the window regains focus", async ({
  page,
  isMobile,
}) => {
  test.skip(isMobile);
  await page.goto("/iframe.html?id=playback-screens--video-desktop&viewMode=story");
  const video = page.locator("video");
  await video.evaluate((v: HTMLVideoElement) => v.play());
  await page.mouse.move(320, 240);
  const controls = page.locator(".feedlr-controls");
  await expect(controls).toHaveCSS("opacity", "0");
  await page.evaluate(() => {
    window.dispatchEvent(new Event("focus"));
    document.dispatchEvent(new Event("visibilitychange"));
    document
      .querySelector(".fp-button")
      ?.dispatchEvent(new FocusEvent("focusin", { bubbles: true }));
    const media = document.querySelector("video");
    media?.dispatchEvent(new Event("playing"));
    media?.dispatchEvent(
      new PointerEvent("pointermove", {
        bubbles: true,
        clientX: 320,
        clientY: 240,
        pointerType: "mouse",
      }),
    );
  });
  await expect(page.locator(".fp-idle")).toHaveCount(1);
  await page.mouse.move(321, 240);
  await expect(controls).toHaveCSS("opacity", "1");
  await expect(controls).toHaveCSS("opacity", "0");
  await page.keyboard.press("ArrowRight");
  await expect(controls).toHaveCSS("opacity", "1");
});

test("HLS playback advances through quality, audio only, language and Auto switches", async ({
  page,
  isMobile,
}) => {
  test.setTimeout(60_000);
  const viewport = isMobile ? "mobile" : "desktop";
  await page.goto(`/iframe.html?id=playback-screens--video-${viewport}&viewMode=story`);
  const video = page.locator("video");
  const button = (name: string | RegExp) => page.getByRole("button", { name, exact: true });
  // Controls can go idle during actionability checks, even after a visible frame.
  if (isMobile) {
    await page.addLocatorHandler(page.locator(".fp-idle"), () => video.tap());
  }
  const choose = async (menu: RegExp, item: string) => {
    if (!isMobile) {
      await page.locator(".feedlr-stage").hover();
    }
    const press = isMobile ? "tap" : "click";
    await button("More settings")[press]();
    await button(menu)[press]();
    await button(item)[press]();
  };
  const advancePast = (time: number) =>
    page.waitForFunction(
      (target) => (document.querySelector("video")?.currentTime ?? 0) > target,
      time,
      { timeout: 15_000 },
    );
  const expectPlaying = async (...heights: number[]) => {
    await page.waitForFunction(
      (expected) => {
        const v = document.querySelector("video");
        return (
          v && v.readyState >= 2 && !v.paused && !v.seeking && expected.includes(v.videoHeight)
        );
      },
      heights,
      { timeout: 15_000 },
    );
    await advancePast(await video.evaluate((v: HTMLVideoElement) => v.currentTime + 0.3));
  };

  await expect
    .poll(() => video.evaluate((v: HTMLVideoElement) => v.videoHeight))
    .toBeGreaterThan(0);
  await video.evaluate((v: HTMLVideoElement) => v.play());
  // A delayed waiting event after a seek must not leave a chip over moving video.
  await video.evaluate((v: HTMLVideoElement) => {
    v.currentTime = 1;
  });
  await expectPlaying(180, 360);
  const start = await video.evaluate((v: HTMLVideoElement) => {
    v.dispatchEvent(new Event("waiting"));
    return v.currentTime;
  });
  await advancePast(start + 0.8);
  await expect(page.getByText("Buffering…")).toBeHidden();
  await choose(/^Quality/, "360p");
  await expectPlaying(360);
  await choose(/^Quality 360p/, "180p");
  await expectPlaying(180);
  await choose(/^Quality 180p/, "Audio only");
  await expect(page.locator(".feedlr-audio-visual")).toBeVisible();
  await expectPlaying(0);
  const alternate = page.waitForResponse("**/api/preview/alternate.m3u8");
  await choose(/^Audio /, "Spanish");
  expect((await alternate).ok()).toBe(true);
  await expectPlaying(0);
  await choose(/^Quality/, "Auto");
  await expect(page.locator(".feedlr-audio-visual")).toHaveCount(0);
  await expectPlaying(180, 360);
});

test("playback actions remain in a keyboard menu and close returns through the SPA", async ({
  page,
}, testInfo) => {
  const viewport = testInfo.project.name === "phone" ? "mobile" : "desktop";
  await page.goto(`/iframe.html?id=playback-screens--podcast-${viewport}&viewMode=story`);
  const actions = page.getByRole("button", { name: "Player actions" });
  await actions.focus();
  await page.keyboard.press("Enter");
  const save = page.getByRole("menuitemcheckbox", { name: "Save to Watch Later" });
  await expect(save).toHaveAttribute("data-focus", "");
  await expect(page.getByRole("menu")).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(actions).toBeFocused();
  await actions.click();
  await expect(
    page.getByRole("menuitemcheckbox", { name: "Remove from Watch Later" }),
  ).toBeChecked();
  await page.keyboard.press("Escape");
  await expect(actions).toBeFocused();
  await page.evaluate(() => {
    document.documentElement.dataset.playbackNavigation = "same-document";
  });
  await page.getByRole("link", { name: "Close player" }).click();
  await expect(page.getByRole("heading", { name: "New releases", level: 2 })).toBeVisible();
  await expect(page.locator("html")).toHaveAttribute("data-playback-navigation", "same-document");
  await expect(page.locator("audio")).toHaveCount(0);
});
