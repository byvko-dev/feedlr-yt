import { expect, type Page, test } from "@playwright/test";
import { capture } from "./capture";

type Screen = { story: string; path: string; title?: string; heading?: string };
const screens: Screen[] = [
  { story: "channel", path: "/channel/field-notes", title: "Field Notes" },
  { story: "podcast-channel", path: "/channel/quiet-hours", title: "The Quiet Hours" },
  { story: "playlist", path: "/app/playlist/a-slower-sunday", title: "A slower Sunday" },
  { story: "settings", path: "/app/settings", title: "Settings" },
  { story: "account", path: "/app/settings/account", title: "Settings" },
  { story: "you-tube-settings", path: "/app/settings/youtube", title: "Settings" },
  { story: "podcast-settings", path: "/app/settings/podcasts", title: "Settings" },
  { story: "landing", path: "/", title: "YouTube and podcasts", heading: "YouTube and podcasts" },
  {
    story: "legal",
    path: "/legal/privacy-policy",
    title: "Privacy Policy",
    heading: "Your time, your choices",
  },
  { story: "empty-feed", path: "/app", title: "Your feed", heading: "No subscriptions" },
  {
    story: "empty-watch-later",
    path: "/app/watch-later",
    title: "Watch Later",
    heading: "No saved items",
  },
  { story: "empty-playlists", path: "/app/playlists", title: "Playlists", heading: "No playlists" },
  {
    story: "empty-subscriptions",
    path: "/app/subscriptions",
    title: "Subscriptions",
    heading: "No subscriptions",
  },
  { story: "error", path: "/app", heading: "Couldn’t load this page" },
  { story: "session-required", path: "/app/watch-later", heading: "Sign in to see your feed" },
];

async function openScreen(page: Page, screen: Screen) {
  const viewport = test.info().project.name === "phone" ? "mobile" : "desktop";
  const story = `app-screens--${screen.story}-${viewport}`;
  await page.goto(`/iframe.html?id=${story}&viewMode=story`);
  const root = page.locator("#storybook-root");
  await expect(root.locator("[data-preview-location]")).toHaveAttribute(
    "data-preview-location",
    new RegExp(`^${screen.path}(?:\\?|$)`),
  );
  if (screen.title) {
    await expect(page).toHaveTitle(`${screen.title} · Feedlr`);
  }
  if (screen.heading) {
    await expect(root.getByRole("heading", { name: screen.heading, exact: true })).toBeVisible();
  }
  await expect(root.getByRole("status", { name: "Loading page" })).toHaveCount(0);
  await expect(root.locator(".ui-skeleton")).toHaveCount(0);
  if (screen.path.startsWith("/channel/")) {
    await expect(
      root.getByRole("heading", { level: 1, name: screen.title, exact: true }),
    ).toBeVisible();
  } else if (screen.title && screen.story !== "login" && screen.story !== "landing") {
    await expect(root.getByRole("heading", { level: 1 })).toHaveCount(0);
  }
  if (screen.story === "legal") {
    const width = await root.locator(".legal-prose").evaluate((article) => {
      const main = article.closest("main");
      if (!main) {
        throw new Error("The legal article is missing its main content container");
      }
      const style = getComputedStyle(main);
      return {
        article: article.getBoundingClientRect().width,
        available:
          main.clientWidth -
          Number.parseFloat(style.paddingLeft) -
          Number.parseFloat(style.paddingRight),
      };
    });
    expect(Math.abs(width.article - width.available)).toBeLessThan(1);
  }
  await expect(root.getByRole("main")).toBeVisible();
  await expect(root.getByRole("banner")).toBeVisible();
  await capture(page, story);
  expect(await page.pageErrors()).toEqual([]);
  return root;
}

for (const screen of screens) {
  test(`app ${screen.story} fits the viewport`, async ({ page }) => {
    await openScreen(page, screen);
  });
}

test("app loading preserves navigation while data waits", async ({ page }, testInfo) => {
  const viewport = testInfo.project.name === "phone" ? "mobile" : "desktop";
  await page.goto(`/iframe.html?id=app-screens--loading-${viewport}&viewMode=story`);
  const root = page.locator("#storybook-root");
  await expect(root.getByRole("status", { name: "Loading page" })).toBeVisible();
  await expect(root.getByRole("navigation", { name: "Primary" })).toBeVisible();
  await expect(root.locator(".ui-skeleton").first()).toBeVisible();
  await capture(page, `app-loading-${viewport}`);
});

test("app exposes one YouTube action in the banner", async ({ page }) => {
  const root = await openScreen(page, {
    story: "feed",
    path: "/app",
    title: "Your feed",
    heading: "New releases",
  });
  await expect(root.getByRole("heading", { name: "New releases", level: 2 })).toBeVisible();
  const open = root.getByRole("banner").getByRole("button", { name: "Open YouTube" });
  await expect(root.getByRole("button", { name: /Open (YouTube|a video)/ })).toHaveCount(1);
  await expect(
    root.getByRole("main").getByRole("button", { name: /Open (YouTube|a video)/ }),
  ).toHaveCount(0);
  await open.click();
  const dialog = page.getByRole("dialog", { name: "Open a video" });
  await expect(dialog.getByRole("textbox", { name: "YouTube link" })).toBeVisible();
  await dialog.getByRole("button", { name: "Close dialog" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(open).toBeFocused();
});

test("app adds subscriptions from the selected source and keeps the list first", async ({
  page,
}, testInfo) => {
  const viewport = testInfo.project.name === "phone" ? "mobile" : "desktop";
  const root = await openScreen(page, {
    story: "subscriptions",
    path: "/app/subscriptions",
    title: "Subscriptions",
  });
  await expect(root.locator(".channel-tile")).toHaveCount(3);
  await expect(root.getByRole("searchbox", { name: "Channel name or handle" })).toHaveCount(0);
  await root.getByRole("link", { name: "Podcasts", exact: true }).click();
  await expect(root.locator(".channel-tile")).toHaveCount(1);
  const add = root.getByRole("button", { name: "Add subscription" });
  await add.click();
  const dialog = page.getByRole("dialog", { name: "Add subscription" });
  await expect(dialog.getByRole("tab", { name: "Podcasts" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  await dialog.getByRole("searchbox", { name: "Podcast title or creator" }).fill("Off the Clock");
  await dialog.getByRole("button", { name: "Search" }).click();
  await dialog.getByRole("button", { name: "Follow Off the Clock" }).click();
  await expect(
    dialog.getByRole("button", { name: "Following Off the Clock. Unfollow" }),
  ).toBeVisible();
  await capture(page, `app-add-subscription-${viewport}`);
  await dialog.getByRole("button", { name: "Close dialog" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(add).toBeFocused();
  await expect(root.getByRole("button", { name: "Following Off the Clock. Unfollow" })).toHaveCount(
    1,
  );
});

test("app navigation retains source, page, and memory history", async ({ page }) => {
  const root = await openScreen(page, {
    story: "history",
    path: "/app/recent",
    title: "Recently played",
  });
  await expect(root.locator(".media-grid")).toBeVisible();
  await root.getByRole("link", { name: "Podcasts", exact: true }).click();
  await expect(root.locator("[data-preview-location]")).toHaveAttribute(
    "data-preview-location",
    /source=podcasts/,
  );
  await expect(root.getByRole("link", { name: "Podcasts", exact: true })).toHaveAttribute(
    "aria-current",
    "page",
  );
  await expect(root.locator("article")).toHaveCount(2);
  await expect(
    root.getByRole("link", { name: "Listen to Making room for a more thoughtful day" }),
  ).toHaveAttribute("href", /return=%2Fapp%2Frecent%3Fsource%3Dpodcasts$/);
  await root
    .getByRole("navigation", { name: "Primary" })
    .getByRole("link", { name: /Saved|Watch Later/ })
    .click();
  await expect(page).toHaveTitle("Watch Later · Feedlr");
  await expect(root.getByRole("status", { name: "Loading page" })).toHaveCount(0);
  await expect(root.locator("[data-preview-location]")).toHaveAttribute(
    "data-preview-location",
    "/app/watch-later?page=1",
  );
});

test("app committed removal restores focus to the next saved card", async ({ page }) => {
  const root = await openScreen(page, {
    story: "watch-later",
    path: "/app/watch-later",
    title: "Watch Later",
  });
  const next = root.getByRole("link", { name: "Listen to Making room for a more thoughtful day" });
  await expect(next).toBeVisible();
  const first = root.locator("article").first();
  await first.getByRole("button", { name: "Remove from Watch Later" }).press("Enter");
  await expect(root.locator("article")).toHaveCount(2);
  await expect(next).toBeFocused();
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0);
});

test("app editor submits a collection and navigates to it", async ({ page }) => {
  const root = await openScreen(page, {
    story: "playlists",
    path: "/app/playlists",
    title: "Playlists",
  });
  await root.getByRole("button", { name: "Create playlist", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Create a playlist" });
  await dialog.getByRole("textbox", { name: "Name" }).fill("A little perspective");
  await dialog
    .getByRole("textbox", { name: "Description (optional)" })
    .fill("Things for another day.");
  await dialog.getByRole("button", { name: "Create playlist", exact: true }).click();
  await expect(page).toHaveTitle("A little perspective · Feedlr");
  await expect(root.getByRole("heading", { name: "No items", exact: true })).toBeVisible();
  await expect(dialog).toHaveCount(0);
  await expect(root.locator("[data-preview-location]")).toHaveAttribute(
    "data-preview-location",
    "/app/playlist/new-collection",
  );
});

for (const [state, role, message] of [
  ["choose-passkey", "status", "Choose a passkey in your browser"],
  ["completing", "status", "Signing you in"],
  ["canceled", "status", "Passkey request canceled"],
  ["try-again", "alert", "That passkey request wasn’t completed"],
  ["unsupported", "alert", "Passkeys need a secure, up-to-date browser"],
  ["username-error", "alert", "That username isn’t available"],
] as const) {
  test(`auth ${state} announces feedback without overflow`, async ({ page, isMobile }) => {
    const viewport = isMobile ? "mobile" : "desktop";
    await page.goto(`/iframe.html?id=authentication-passkeys--${state}-${viewport}&viewMode=story`);
    await expect(page.getByRole("heading", { name: "Welcome to Feedlr", level: 1 })).toBeVisible();
    const feedback = page.getByRole("main").getByRole(role);
    await expect(feedback).toBeVisible();
    await expect(feedback).toContainText(message);
    await capture(page, `auth-${state}-${viewport}`);
  });
}

async function submitPasskey(
  page: Page,
  label: string,
  intent: "login" | "register",
  username?: string,
) {
  const begin = page.waitForRequest(
    (request) =>
      request.method() === "POST" &&
      new URL(request.url()).pathname === `/api/v1/auth/${intent}/begin` &&
      // Legacy mode can also begin a username-free autofill request in the background.
      (intent !== "login" || !username || request.postData()?.includes('"username"') === true),
  );
  await page.getByRole("button", { name: label, exact: true }).click();
  expect((await begin).postDataJSON()).toEqual(username ? { username } : {});
  await expect(page.getByRole("alert")).toContainText(
    "Account ceremonies are paused in this preview",
  );
}

test("auth primary sends no username and account creation is a separate intent", async ({
  page,
  isMobile,
}) => {
  const root = await openScreen(page, {
    story: "login",
    path: "/login",
    title: "Welcome",
    heading: "Welcome to Feedlr",
  });
  await expect(root.getByRole("heading", { name: "Welcome to Feedlr", level: 1 })).toBeVisible();
  const primary = root.getByRole("button", { name: "Sign in with a passkey" });
  await expect(primary).toBeEnabled();
  await expect(root.getByRole("textbox")).toHaveCount(0);
  await submitPasskey(page, "Sign in with a passkey", "login");
  await expect(primary).not.toHaveAttribute("aria-busy", "true");
  await root.getByRole("button", { name: "Create an account" }).click();
  const username = root.getByRole("textbox", { name: "Username" });
  await expect(username).toBeFocused();
  await expect(root.getByRole("alert")).toHaveCount(0);
  await expect(root.getByRole("heading", { name: "Welcome to Feedlr", level: 1 })).toBeVisible();
  await capture(page, `auth-create-account-${isMobile ? "mobile" : "desktop"}`);
  await username.fill("quiet-reader");
  await submitPasskey(page, "Create a passkey", "register", "quiet-reader");
});

test("auth legacy username fallback stays explicit and visibly supports autofill", async ({
  page,
  isMobile,
}) => {
  const viewport = isMobile ? "mobile" : "desktop";
  await page.goto(`/iframe.html?id=app-screens--login-${viewport}&viewMode=story`);
  const root = page.locator("#storybook-root");
  await root.getByRole("button", { name: "Use a username instead" }).click();
  const username = root.getByRole("textbox", { name: "Username" });
  await expect(username).toBeVisible();
  await expect(username).toHaveAttribute("autocomplete", "username webauthn");
  await expect(root.getByRole("heading", { name: "Welcome to Feedlr", level: 1 })).toBeVisible();
  await capture(page, `auth-legacy-username-${viewport}`);
  await username.fill("older-reader");
  await submitPasskey(page, "Continue with a passkey", "login", "older-reader");
  await root.getByRole("button", { name: "Back to sign in" }).click();
  await expect(root.getByRole("textbox")).toHaveCount(0);
  await expect(root.getByRole("button", { name: "Sign in with a passkey" })).toBeVisible();
});
