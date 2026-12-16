import { afterEach, assert, expect, it, vi } from "vitest";
import { request } from "@/lib/api/client";
import { playbackFixture } from "../fixtures";

vi.mock("@/lib/api/client", () => ({ request: vi.fn() }));
// Vitest replaces CSS imports, including ?url, with an empty module in Node.
vi.mock("../../../../../assets/css/player.css?url", () => ({
  default: "/ui-assets/assets/player-fixture.css",
}));

function pending() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

type Mount = NonNullable<Window["FeedlrPlayer"]>["mount"];
const root = () => ({ isConnected: true }) as HTMLElement;
const settle = () => vi.advanceTimersByTimeAsync(0);

async function setup() {
  // Each page starts with empty asset caches and its own lifecycle and progress queues.
  vi.resetModules();
  const { initialVideoSnapshot, VideoSession } = await import("./runtime");
  const { keys, queryClient } = await import("@/lib/api/queries");
  function runtime() {
    const snapshot = { ...initialVideoSnapshot(playbackFixture), ready: true, loading: false };
    return {
      getSnapshot: () => snapshot,
      subscribe: () => vi.fn(),
      cleanup: vi.fn(),
      playVideo: vi.fn(),
      pauseVideo: vi.fn(),
      retry: vi.fn(),
      sendToTV: vi.fn(),
    };
  }
  const mount = vi.fn<Mount>(runtime);
  const append = vi.fn((asset: HTMLLinkElement | HTMLScriptElement) => {
    if (asset.tagName === "link") {
      asset.onload?.(new Event("load"));
    }
  });
  vi.useFakeTimers();
  vi.stubGlobal("window", { setTimeout, FeedlrPlayer: { mount } });
  vi.stubGlobal("document", {
    createElement: (tagName: string) => ({ tagName, dataset: {}, remove: vi.fn() }),
    head: { append },
  });
  const session = new VideoSession({ ...playbackFixture, reportProgress: true });
  return { session, VideoSession, runtime, mount, append, keys, queryClient };
}

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.mocked(request).mockReset();
});

it("waits for asynchronous teardown before mounting a StrictMode replacement", async () => {
  const { session, mount, runtime } = await setup();
  const teardown = pending();
  const first = runtime();
  const second = runtime();
  const unsubscribe = vi.fn();
  first.subscribe = () => unsubscribe;
  first.cleanup.mockReturnValue(teardown.promise);
  mount.mockReturnValueOnce(first).mockReturnValueOnce(second);
  const stop = session.connect(root());
  await settle();
  expect(session.getSnapshot()).toBe(first.getSnapshot());
  stop();
  expect(unsubscribe).toHaveBeenCalledOnce();
  expect(first.cleanup).toHaveBeenCalledOnce();
  const stopAgain = session.connect(root());
  await settle();
  expect(mount).toHaveBeenCalledOnce();
  teardown.resolve();
  await settle();
  expect(mount).toHaveBeenCalledTimes(2);
  expect(session.getSnapshot()).toBe(second.getSnapshot());
  stopAgain();
  expect(second.cleanup).toHaveBeenCalledOnce();
});

it("shares a pending external script but mounts only the surviving root", async () => {
  const { session, mount, append } = await setup();
  delete window.FeedlrPlayer;
  const stop = session.connect(root());
  await settle();
  const script = append.mock.lastCall?.[0];
  assert.isDefined(script);
  expect(script).toMatchObject({ src: expect.stringContaining("feedlr-player.js") });
  stop();
  const replacement = root();
  const disconnect = session.connect(replacement);
  await settle();
  expect(append).toHaveBeenCalledTimes(2);
  window.FeedlrPlayer = { mount };
  script.onload?.(new Event("load"));
  await settle();
  expect(mount).toHaveBeenCalledOnce();
  expect(mount.mock.lastCall?.[0].root).toBe(replacement);
  disconnect();
});

it.each(["success", "failure"])(
  "serializes a rewind after an earlier save (%s)",
  async (outcome) => {
    const { session, VideoSession, mount, keys, queryClient } = await setup();
    const key = keys.media(playbackFixture.item.id);
    queryClient.setQueryData(key, playbackFixture);
    const first = pending();
    const second = pending();
    vi.mocked(request)
      .mockImplementationOnce(async () => {
        await first.promise;
        if (outcome === "failure") {
          throw new Error("offline");
        }
      })
      .mockReturnValueOnce(second.promise);
    const stop = session.connect(root());
    await settle();
    const earlier = mount.mock.lastCall?.[0].persistProgress(130, 50);
    stop();
    const replacement = new VideoSession({ ...playbackFixture, reportProgress: true });
    const disconnect = replacement.connect(root());
    await settle();
    expect(mount).toHaveBeenCalledTimes(2);
    const latest = mount.mock.lastCall?.[0].persistProgress(70, 40);
    await settle();
    expect(request).toHaveBeenCalledOnce();
    expect(request).toHaveBeenCalledWith("/media/sample-video/state", {
      method: "PATCH",
      body: JSON.stringify({ progressSeconds: 130, volume: 50 }),
      keepalive: true,
    });
    first.resolve();
    if (outcome === "failure") {
      await expect(earlier).rejects.toThrow("offline");
    } else {
      await earlier;
    }
    await settle();
    expect(request).toHaveBeenCalledTimes(2);
    expect(request).toHaveBeenLastCalledWith(
      "/media/sample-video/state",
      expect.objectContaining({
        body: JSON.stringify({ progressSeconds: 70, volume: 40 }),
      }),
    );
    expect(queryClient.getQueryData(key)).toBe(playbackFixture);
    second.resolve();
    await latest;
    expect(queryClient.getQueryData(key)).toMatchObject({ item: { progressSeconds: 70 } });
    disconnect();
  },
);

it("navigation waits for progress before invalidating the cache, without delaying playback", async () => {
  const { session, VideoSession, mount, queryClient } = await setup();
  const invalidate = vi.spyOn(queryClient, "invalidateQueries");
  const response = pending();
  vi.mocked(request).mockReturnValueOnce(response.promise);
  const stop = session.connect(root());
  await settle();
  const saved = mount.mock.lastCall?.[0].persistProgress(150, 70);
  stop();
  const next = new VideoSession({
    ...playbackFixture,
    item: { ...playbackFixture.item, id: "next-video" },
  });
  const disconnect = next.connect(root());
  await settle();
  expect(mount.mock.lastCall?.[0].video).toBe("next-video");
  expect(invalidate).not.toHaveBeenCalled();
  response.resolve();
  await saved;
  await settle();
  expect(invalidate).toHaveBeenCalledOnce();
  disconnect();
});

it.each(["error", "timeout"])("retries the pinned player stylesheet after %s", async (failure) => {
  const { session, mount, append } = await setup();
  append.mockImplementationOnce(() => {});
  const stop = session.connect(root());
  const first = append.mock.lastCall?.[0];
  assert.isDefined(first);
  if (failure === "timeout") {
    await vi.advanceTimersByTimeAsync(14_999);
    expect(session.getSnapshot().loading).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
  } else {
    first.onerror?.(new Event("error"));
    await settle();
  }
  expect(session.getSnapshot().error).toMatch(/player styles/);
  expect(first.remove).toHaveBeenCalledOnce();
  expect(mount).not.toHaveBeenCalled();
  session.retry();
  await settle();
  expect(append).toHaveBeenCalledTimes(2);
  expect(append.mock.lastCall?.[0]).toMatchObject({ href: "/ui-assets/assets/player-fixture.css" });
  expect(session.getSnapshot()).toMatchObject({ ready: true, error: "" });
  expect(mount.mock.lastCall?.[0].assetURLs).toEqual({
    playerStyle: "/ui-assets/assets/player-fixture.css",
    controlsScript: expect.stringContaining("feedlr-controls.js"),
    hlsScript: expect.stringContaining("hls.min.js"),
  });
  stop();
});
