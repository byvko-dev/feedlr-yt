import { copyFile, mkdir, rm } from "node:fs/promises";

// Bundle the lockfile-pinned player locally; playback never depends on a CDN.
const destination = new URL("../assets/vendor/", import.meta.url);
const source = new URL("../node_modules/hls.js/", import.meta.url);
// This directory contains build output only. Drop retired HTML runtime bundles.
await rm(destination, { recursive: true, force: true });
await mkdir(destination, { recursive: true });
for (const [from, to] of [
  ["dist/hls.min.js", "hls.min.js"],
  ["LICENSE", "hls.LICENSE"],
]) {
  await copyFile(new URL(from, source), new URL(to, destination));
}
