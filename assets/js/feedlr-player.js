/* Feedlr's shared native / YouTube controller. No expiring URLs belong in page HTML. */
(function (global) {
  "use strict";

  const clamp = (value, min, max) => Math.max(min, Math.min(max, value));
  const finite = (value, fallback = 0) => Number.isFinite(Number(value)) ? Number(value) : fallback;
  // Cookie permissions can make the localStorage getter itself throw.
  const read = (key) => { try { return global.localStorage.getItem(key); } catch (_) { return null; } };
  const write = (key, value) => { try { global.localStorage.setItem(key, String(value)); } catch (_) {} };
  const qualityKey = "feedlr-player-quality";
  const usesDeviceVolume = () => Boolean(global.navigator?.userAgentData?.mobile ||
    /Android|iPhone|iPad|iPod/i.test(global.navigator?.userAgent || "") ||
    (global.navigator?.platform === "MacIntel" && global.navigator?.maxTouchPoints > 1) ||
    global.matchMedia?.("(hover: none) and (pointer: coarse)").matches);
  const qualityPreference = (value) => value === "audio" ? "audio" : /^\d+$/.test(value) && Number(value) > 0 ? String(Number(value)) : "auto";
  function qualityHeight(track) {
    let height = track.height || 0;
    let width = track.width || 0;
    // Match familiar YouTube resolution names for portrait and ultrawide video.
    if (width > 0 && height > width) [width, height] = [height, width];
    if (height > 0 && width / height > 16 / 9) height = Math.round(width * 9 / 16);
    return height;
  }
  const qualityNames = { 1440: "2K", 2160: "4K", 2880: "5K", 4320: "8K", 8640: "16K" };
  function qualityLabel(height) { return qualityNames[height] || `${height}p`; }
  function initialVolume(saved, server) {
    // Older progress requests omitted volume and left a zero database default.
    // New pages start audibly; in-page switches preserve their exact snapshot.
    return clamp(finite(saved) > 0 ? finite(saved) : finite(server) > 0 ? finite(server) : 100, 0, 100);
  }

  const segmentTitles = { sponsor: "Sponsored segment", selfpromo: "Self promotion", interaction: "Interaction reminder", intro: "Intro", outro: "Outro", preview: "Preview", music_offtopic: "Non-music segment", filler: "Filler" };
  function normalizeSponsors(segments, duration = Infinity) {
    if (!(duration > 0)) return [];
    const ranges = (Array.isArray(segments) ? segments : []).flatMap((segment) => {
      if (!segment || !Number.isFinite(segment.start) || !Number.isFinite(segment.end)) return [];
      const start = clamp(segment.start, 0, duration), end = clamp(segment.end, 0, duration);
      return end > start ? [{ start, end, categories: [segment.category || "sponsor"] }] : [];
    }).sort((a, b) => a.start - b.start || a.end - b.end);
    const merged = [];
    for (const range of ranges) {
      const previous = merged[merged.length - 1];
      if (previous && range.start <= previous.end) {
        previous.end = Math.max(previous.end, range.end);
        previous.categories = [...new Set([...previous.categories, ...range.categories])];
      } else merged.push(range);
    }
    return merged.map((range) => ({ ...range, title: range.categories.includes("sponsor") ? segmentTitles.sponsor : range.categories.length === 1 ? segmentTitles[range.categories[0]] || "SponsorBlock segment" : "SponsorBlock segment" }));
  }

  // Partition once so sponsor ranges own both their labels and boundaries.
  // A chapter resumes after a sponsor, even when the sponsor crosses chapters.
  function blendTimeline(chapters, segments, duration) {
    if (!Number.isFinite(duration) || duration <= 0) return [];
    const ordered = (Array.isArray(chapters) ? chapters : []).flatMap((chapter, chapterIndex) => {
      if (!chapter || !Number.isFinite(chapter.start) || !Number.isFinite(chapter.end) || typeof chapter.title !== "string" || !chapter.title.trim()) return [];
      // A final marker has no end until the media itself reports a duration.
      const open = chapterIndex === chapters.length - 1 && chapter.end === chapter.start;
      const start = clamp(chapter.start, 0, duration), end = open ? duration : clamp(chapter.end, 0, duration);
      return end > start ? [{ start, end, title: chapter.title.trim(), chapterIndex }] : [];
    }).sort((a, b) => a.start - b.start);
    const normal = ordered.map((chapter, i) => ({ ...chapter, end: Math.min(chapter.end, ordered[i + 1]?.start ?? duration) })).filter((chapter) => chapter.end > chapter.start);
    const sponsors = normalizeSponsors(segments, duration);
    const content = sponsors.length ? { title: "Video" } : null;
    const points = [...new Set([...normal, ...sponsors].flatMap((range) => [range.start, range.end]).concat(content ? [0, duration] : []))].sort((a, b) => a - b);
    const result = [];
    for (let i = 0; i < points.length - 1; i++) {
      const start = points[i], end = points[i + 1];
      const sponsor = sponsors.find((range) => range.start <= start && start < range.end);
      const chapter = normal.find((range) => range.start <= start && start < range.end);
      const source = sponsor || chapter || content;
      if (!source) continue;
      const previous = result[result.length - 1];
      if (previous && previous.end === start && previous.source === source) previous.end = end;
      else result.push({ start, end, title: source.title, sponsor: Boolean(sponsor), ...(chapter && !sponsor ? { chapterIndex: chapter.chapterIndex } : {}), source });
    }
    return result.map(({ source, ...range }) => range);
  }
  function formatTimelineTime(seconds) {
    const value = Math.max(0, Math.floor(finite(seconds)));
    const hours = Math.floor(value / 3600), minutes = Math.floor(value / 60) % 60;
    return `${hours ? `${hours}:${String(minutes).padStart(2, "0")}` : minutes}:${String(value % 60).padStart(2, "0")}`;
  }
  function usableResolution(result, now = Date.now()) {
    if (result.mode !== "native") return false;
    try {
      const url = new URL(result.manifestUrl, global.location.origin);
      return url.origin === global.location.origin && url.pathname.startsWith("/api/") && Date.parse(result.expiresAt) > now;
    } catch (_) { return false; }
  }
  const retryableResolutionReasons = ["busy", "resolution_timeout", "health_unavailable"];
  function expirationError(error, expiresAt, now = Date.now()) {
    return now >= expiresAt || [401, 403, 404, 410].includes(error?.response?.code);
  }

  // Iframe commands and the initial HLS seek are asynchronous. Keep each
  // restored value until the adapter acknowledges it, rather than saving the
  // temporary zero/default state emitted during initialization.
  function restoredState(actual, pending, seeking = false) {
    const state = { ...actual };
    for (const key of Object.keys(pending)) {
      const tolerance = key === "position" ? 2 : key === "volume" ? 1 : 0;
      // A nearby intermediate position must not consume a seek still in flight.
      const acknowledged = !(key === "position" && seeking) && (typeof pending[key] === "number"
        ? Number.isFinite(actual[key]) && Math.abs(actual[key] - pending[key]) <= tolerance
        : actual[key] === pending[key]);
      if (acknowledged) delete pending[key];
      else state[key] = pending[key];
    }
    return state;
  }

  // Count only time during which the browser can actually play. Visibility,
  // connectivity, pause and autoplay policy suspend both deadlines.
  class PlaybackWatchdog {
    constructor() { this.reset(); }
    reset() { this.firstFrame = false; this.resetDeadlines(); }
    resetDeadlines() { this.startup = 0; this.stall = 0; this.position = null; }
    tick(seconds, active, position, decoded) {
      if (!active) return null;
      const moved = this.position !== null && Math.abs(position - this.position) > 0.01;
      this.position = position;
      if (decoded || moved) this.firstFrame = true;
      if (!this.firstFrame) {
        this.startup += seconds;
        return this.startup >= 10 ? "startup_timeout" : null;
      }
      this.stall = moved ? 0 : this.stall + seconds;
      return this.stall >= 15 ? "playback_stall" : null;
    }
  }

  function levelIndex(levels, quality, codecSet) {
    if (quality === "auto" || quality === "audio") return -1;
    const heights = levels.map(qualityHeight).filter(Boolean);
    const below = heights.filter(height => height <= Number(quality));
    const target = below.length ? Math.max(...below) : Math.min(...heights);
    return levels.findLastIndex(level => qualityHeight(level) === target && (!codecSet || level.codecSet === codecSet));
  }
  function applyQuality(player, quality, live) {
    // Mixing AVC and VP9 timestamps in one VOD buffer can stretch the seek bar
    // by hours. Live switches must stay in-session to preserve the DVR window.
    const codecSet = player.levels[player.currentLevel]?.codecSet || player.loadLevelObj?.codecSet;
    const level = levelIndex(player.levels, quality, live ? undefined : codecSet);
    if (level < 0 && quality !== "auto") return false;
    if (level === player.manualLevel) return true;
    if (level < 0 || (level === player.currentLevel && level === player.nextLevel)) {
      player.loadLevel = level;
      return true;
    }
    // Loading the last fragment can race a deferred switch: once the VOD
    // ends there is no next download to apply the requested level to.
    const details = player.latestLevelDetails;
    const atEnd = details && !details.live && player.mainForwardBufferInfo?.end >= details.edge - details.targetduration;
    if (player.bufferedToEnd || atEnd) player.currentLevel = level;
    else player.nextLevel = level;
    return true;
  }

  function playbackWindow(video, hls, live) {
    const details = hls?.latestLevelDetails;
    if (live && details?.live) return [details.fragmentStart, details.edge];
    const ranges = video.seekable;
    if (live && ranges?.length) return [ranges.start(0), ranges.end(ranges.length - 1)];
    return [0, finite(video.duration, Infinity)];
  }

  const scripts = new Map();
  function loadScript(src) {
    if (scripts.has(src)) return scripts.get(src);
    const promise = new Promise((resolve, reject) => {
      const script = document.createElement("script");
      const timeout = global.setTimeout(() => { script.remove(); reject(new Error("script_timeout")); }, 10000);
      script.src = src;
      script.onload = () => { global.clearTimeout(timeout); resolve(); };
      script.onerror = () => { global.clearTimeout(timeout); script.remove(); reject(new Error("script_failed")); };
      document.head.append(script);
    }).catch((error) => { scripts.delete(src); throw error; });
    scripts.set(src, promise);
    return promise;
  }
  const styles = new Map();
  function loadStyle(src, marker) {
    if (styles.has(src)) return styles.get(src);
    const existing = document.querySelector(`link[data-${marker}]`);
    if (existing?.href === new URL(src, global.location.origin).href && (existing.sheet || existing.dataset.feedlrLoaded === "true")) return Promise.resolve();
    const promise = new Promise((resolve, reject) => {
      if (existing?.href === new URL(src, global.location.origin).href) existing.remove();
      const css = document.createElement("link");
      const fail = (reason) => { css.onload = null; css.onerror = null; css.remove(); reject(new Error(reason)); };
      const timeout = global.setTimeout(() => fail("style_timeout"), 10000);
      css.rel = "stylesheet";
      css.href = src;
      css.setAttribute(`data-${marker}`, "true");
      css.onload = () => { global.clearTimeout(timeout); css.dataset.feedlrLoaded = "true"; resolve(); };
      css.onerror = () => { global.clearTimeout(timeout); fail("style_failed"); };
      document.head.append(css);
    }).catch((error) => { styles.delete(src); throw error; });
    styles.set(src, promise);
    return promise;
  }
  async function loadHLS(assetURLs = {}) {
    await Promise.all([
      loadStyle(assetURLs.playerStyle || "/assets/css/player.css", "feedlr-player"),
      global.Hls || loadScript(assetURLs.hlsScript || "/assets/vendor/hls.min.js"),
      global.FeedlrControls || loadScript(assetURLs.controlsScript || "/assets/js/feedlr-controls.js"),
    ]);
  }
  let youtubeReady;
  function loadYouTube() {
    if (global.YT?.Player) return Promise.resolve();
    if (youtubeReady) return youtubeReady;
    youtubeReady = new Promise((resolve, reject) => {
      const prior = global.onYouTubeIframeAPIReady;
      const timeout = global.setTimeout(() => reject(new Error("youtube_api_timeout")), 12000);
      global.onYouTubeIframeAPIReady = () => {
        global.clearTimeout(timeout);
        try { prior?.(); } finally { resolve(); }
      };
      loadScript("https://www.youtube.com/iframe_api").catch((error) => { global.clearTimeout(timeout); reject(error); });
    }).catch((error) => { youtubeReady = null; throw error; });
    return youtubeReady;
  }

  class Controller {
    constructor(options) {
      this.options = options;
      this.root = options.root || document.getElementById("player");
      this.loading = options.externalUI ? null : document.getElementById("player-loading");
      this.listeners = new Set();
      this.viewSnapshot = null;
      this.loadingState = true;
      this.noticeMessage = "";
      this.noticeID = 0;
      this.noticeTone = "info";
      this.viewError = "";
      this.subscribe = (listener) => { this.listeners.add(listener); return () => this.listeners.delete(listener); };
      this.getSnapshot = () => this.viewSnapshot;
      this.abort = new AbortController();
      this.chapters = [];
      this.storyboard = null;
      this.sponsors = normalizeSponsors(options.segments);
      this.chapterRequest = options.authenticated ? this.loadChapters() : Promise.resolve();
      this.generation = 0;
      this.disposed = false;
      this.ready = false;
      this.seekQueue = [];
      this.switching = false;
      this.quality = qualityPreference(read(qualityKey));
      this.qualityRetried = false;
      this.availableQualities = [];
      this.audioOnly = false;
      // Scoped to this video/page; a different video always starts original.
      this.audioPreference = null;
      this.deviceVolume = usesDeviceVolume();
      this.mode = options.authenticated ? "native" : "iframe";
      this.lastProgress = -1;
      this.progressWrites = new Set();
      this.tvButton = options.authenticated ? (options.tvButton || (options.externalUI ? null : document.getElementById("send-to-tv-btn"))) : null;
      this.tvEnabled = options.authenticated && (options.externalUI || Boolean(this.tvButton));
      this.tvOnline = false;
      this.tvSending = false;
      this.tvHandedOff = false;
      this.expiresAt = Infinity;
      this.renewAt = Infinity;
      this.expiryRetryUsed = false;
      this.nativeRetryUsed = false;
      this.recoveryProgress = 0;
      this.pendingNativeError = null;
      this.watchdog = new PlaybackWatchdog();
      const savedVolume = read(`player-volume-${options.channel}`) ?? read("player-volume");
      this.state = { position: finite(options.progress), playing: true, volume: this.deviceVolume ? 100 : initialVolume(savedVolume, options.volume), muted: false, rate: 1 };
      this.listen(options.externalUI ? null : document.getElementById("close-button"), "click", () => this.cleanup());
      this.listen(this.tvButton, "click", () => this.sendToTV());
      // Keep repeated seeks relative to the most recent requested position.
      this.listen(document, "keydown", (event) => {
        if (["ArrowLeft", "ArrowRight"].includes(event.key)) this.hotkey(event);
      }, true);
      this.listen(document, "keydown", (event) => this.hotkey(event));
      this.listen(global, "pagehide", (event) => {
        this.stopTVStatus();
        if (event.persisted) {
          this.historyState = this.snapshot();
          this.saveProgress();
          // A load already in flight must not autoplay into a cached document.
          this.generation++;
          this.resolveAbort?.abort();
          this.adapter?.pause();
        } else this.cleanup();
      });
      this.listen(global, "pageshow", (event) => {
        if (event.persisted && !this.disposed) this.switchPlayer(this.mode, this.historyState || this.snapshot(), "history_restore");
        else this.resumePlayback();
        this.startTVStatus();
      });
      this.listen(document, "visibilitychange", () => {
        if (!document.hidden) { this.resumePlayback(); this.startTVStatus(); }
        else { this.saveProgress(); this.stopTVStatus(); }
      });
      this.listen(global, "online", () => { this.resumePlayback(); this.startTVStatus(); });
      this.listen(global, "offline", () => this.stopTVStatus());
      this.lastTick = performance.now();
      this.timer = global.setInterval(() => this.tick(), 500);
      this.progressTimer = options.withProgress ? global.setInterval(() => this.saveProgress(), 10000) : null;
      this.publish();
      this.start = this.switchPlayer(this.mode, null, "initial");
      this.startTVStatus();
    }

    listen(target, event, callback, capture = false) { target?.addEventListener(event, callback, { signal: this.abort.signal, capture }); }
    async loadChapters() {
      const request = new AbortController();
      this.abort.signal.addEventListener("abort", () => request.abort(), { once: true });
      const timeout = global.setTimeout(() => request.abort(), 8000);
      try {
        const response = await fetch(`/api/videos/${encodeURIComponent(this.options.video)}/chapters`, { credentials: "same-origin", signal: request.signal });
        if (!response.ok) return;
        const result = await response.json();
        if (!this.disposed) {
          if (Array.isArray(result.chapters)) this.chapters = result.chapters;
          this.storyboard = result.storyboard || null;
        }
      } catch (_) { /* Chapter metadata is optional; playback continues. */ }
      finally { global.clearTimeout(timeout); }
    }
    async installTimeline(adapter, current) {
      await this.chapterRequest;
      if (!current() || this.adapter !== adapter) return;
      adapter.timeline?.setData(this.chapters, this.options.segments);
    }
    updateTVButton() {
      this.publish();
      if (!this.tvButton) return;
      this.tvButton.hidden = !this.tvOnline || this.disposed;
      this.tvButton.disabled = !this.tvOnline || this.tvSending || !this.ready || this.switching || this.disposed;
      const label = this.tvScreenName ? `Send to TV (${this.tvScreenName})` : "Send to TV";
      this.tvButton.title = label;
      this.tvButton.setAttribute("aria-label", label);
      this.tvButton.setAttribute("aria-busy", String(this.tvSending));
    }
    startTVStatus() {
      if (!this.tvEnabled || this.disposed || document.hidden || global.navigator.onLine === false) return;
      if (!this.tvTimer) this.tvTimer = global.setInterval(() => this.refreshTVStatus(), 15000);
      this.refreshTVStatus();
    }
    stopTVStatus() {
      global.clearInterval(this.tvTimer);
      this.tvTimer = null;
      global.clearTimeout(this.tvStatusTimeout);
      this.tvStatusAbort?.abort();
      this.tvStatusAbort = null;
      this.tvOnline = false;
      this.updateTVButton();
    }
    async refreshTVStatus() {
      if (!this.tvEnabled || this.disposed || document.hidden || global.navigator.onLine === false || this.tvStatusAbort) return;
      const request = this.tvStatusAbort = new AbortController();
      const timeout = this.tvStatusTimeout = global.setTimeout(() => request.abort(), 6000);
      try {
        const response = await fetch("/api/v1/tv/status", { credentials: "same-origin", cache: "no-store", signal: request.signal });
        if (!response.ok) throw new Error("tv_status_failed");
        const status = await response.json();
        if (this.disposed || request.signal.aborted || this.tvStatusAbort !== request) return;
        this.tvOnline = status.online === true;
        this.tvScreenName = typeof status.screenName === "string" ? status.screenName : "";
      } catch (_) {
        if (this.tvStatusAbort === request) this.tvOnline = false;
      } finally {
        global.clearTimeout(timeout);
        if (this.tvStatusAbort === request) {
          this.tvStatusAbort = null;
          this.updateTVButton();
        }
      }
    }
    async sendToTV() {
      if (!this.tvEnabled || !this.tvOnline || this.tvSending || !this.ready || this.switching || this.disposed) return;
      this.tvSending = true;
      this.updateTVButton();
      let complete;
      this.tvSendCompletion = new Promise((resolve) => { complete = resolve; });
      const request = this.tvSendAbort = new AbortController();
      const timeout = this.tvSendTimeout = global.setTimeout(() => request.abort(), 15000);
      try {
        // Complete older progress writes before handing off. From here until
        // local playback resumes, pause/timer/cleanup must not overwrite the TV.
        await Promise.race([
          Promise.all(this.progressWrites),
          new Promise((_, reject) => request.signal.addEventListener("abort", () => reject(new Error("tv_send_cancelled")), { once: true })),
        ]);
        if (this.disposed || request.signal.aborted) return;
        const response = await fetch(`/api/v1/media/${encodeURIComponent(this.options.video)}/tv`, {
          method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ position: this.snapshot().position }), signal: request.signal,
        });
        if (response.status !== 204 || response.redirected) {
          const result = await response.json().catch(() => ({}));
          throw new Error(typeof result.error === "string" ? result.error : result.error?.message || "Could not send video to TV. Try again.");
        }
        if (this.disposed || request.signal.aborted) return;
        this.tvHandedOff = true;
        this.lastProgress = Math.floor(this.snapshot().position);
        this.state.playing = false;
        if (this.historyState) this.historyState.playing = false;
        this.adapter?.pause();
        this.notice("Sent to TV", "success");
      } catch (error) {
        if (!this.disposed) {
          this.notice(request.signal.aborted ? "Could not send video to TV. Try again." : error.message || "Could not send video to TV. Try again.", "error");
          this.refreshTVStatus();
        }
      } finally {
        global.clearTimeout(timeout);
        request.abort();
        this.tvSendAbort = null;
        this.tvSending = false;
        this.tvSendCompletion = null;
        complete();
        if (!this.disposed) this.updateTVButton();
      }
    }
    metric(event, reason, seconds) {
      if (!this.options.authenticated) return;
      fetch(`/api/videos/${encodeURIComponent(this.options.video)}/playback/events`, {
        method: "POST", credentials: "same-origin", keepalive: true,
        headers: { "Content-Type": "application/json" }, body: JSON.stringify({ event, reason, seconds }),
      }).catch(() => {});
    }
    snapshot() {
      if (this.adapter && this.ready) {
        const current = this.adapter.snapshot();
        this.state = { ...this.state, ...current, position: Math.max(0, finite(current.position, this.state.position)) };
      }
      return { ...this.state };
    }
    publish() {
      const state = this.snapshot();
      const previous = this.viewSnapshot;
      const qualities = previous && previous.qualities.length === this.availableQualities.length && previous.qualities.every((value, i) => value === this.availableQualities[i])
        ? previous.qualities : Object.freeze([...this.availableQualities]);
      const next = {
        position: state.position, duration: finite(this.adapter?.video?.duration || this.adapter?.duration?.()),
        playing: state.playing, volume: state.volume, muted: state.muted, rate: state.rate,
        mode: this.mode, ready: this.ready, loading: this.loadingState, switching: this.switching,
        blocked: Boolean(this.blocked), audioOnly: this.audioOnly, quality: this.quality, qualities,
        tvOnline: this.tvOnline, tvSending: this.tvSending, tvScreenName: this.tvScreenName || "",
        notice: this.noticeMessage, noticeID: this.noticeID, noticeTone: this.noticeTone, error: this.viewError,
      };
      if (previous && Object.keys(next).every((key) => Object.is(previous[key], next[key]))) return;
      this.viewSnapshot = Object.freeze(next);
      for (const listener of this.listeners) listener();
    }
    showLoading(loading) { this.loadingState = loading; this.loading?.classList.toggle("hidden", !loading); this.publish(); }
    notice(message, tone = "info") {
      this.noticeMessage = message;
      this.noticeID++;
      this.noticeTone = tone;
      this.publish();
    }
    async resolve(mode, signal) {
      const response = await fetch(`/api/videos/${encodeURIComponent(this.options.video)}/playback`, {
        method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ mode, audioOnly: this.quality === "audio",
          audioLanguage: this.audioPreference?.lang, audioName: this.audioPreference?.name }), signal,
      });
      if (!response.ok) throw new Error("resolution_failed");
      return response.json();
    }
    async destroyAdapter() {
      // Detach listeners before pause/destroy: teardown must never save a zero.
      this.playerAbort?.abort();
      const adapter = this.adapter;
      this.adapter = null;
      this.ready = false;
      const previous = this.teardown || Promise.resolve();
      this.teardown = previous.then(async () => { if (adapter) { try { await adapter.destroy(); } catch (_) {} } });
      await this.teardown;
    }
    async switchPlayer(requestedMode, preservedState, reason) {
      if (this.tvSendCompletion) {
        // A replacement must not retain an autoplay request from before the
        // handoff. Keep the current adapter until the send has settled, then
        // capture its latest position and desired playback state.
        await this.tvSendCompletion;
        if (preservedState) preservedState = this.snapshot();
      }
      if (this.disposed) return;
      this.saveProgress();
      const generation = ++this.generation;
      // Coalesce errors from the old player while waiting for a TV handoff.
      // The replacement generation may report its own failure independently.
      this.handlingError = false;
      const current = () => !this.disposed && generation === this.generation;
      this.resolveAbort?.abort();
      this.resolveAbort = new AbortController();
      const requestAbort = this.resolveAbort;
      this.switching = true;
      this.viewError = "";
      this.updateTVButton();
      if (reason === "renewal") this.metric("renewal", "scheduled");
      if (reason === "manual_switch") this.metric("switch", requestedMode);
      this.mode = requestedMode;
      this.blocked = false;
      this.pendingNativeError = null;
      this.recoveryProgress = 0;
      this.showLoading(true);
      await this.destroyAdapter();
      if (!current()) return;
      // Publishing the old adapter's loading state may capture its paused state.
      // Restore intent only after that adapter can no longer overwrite it.
      if (preservedState) this.state = { ...preservedState };
      if (this.deviceVolume) this.state.volume = 100;
      this.root.replaceChildren();
      let resolution = { mode: "iframe", reason: "guest", progress: this.state.position };
      if (this.options.authenticated) {
        const timeout = global.setTimeout(() => requestAbort.abort(), 9000);
        try { resolution = await this.resolve(requestedMode, requestAbort.signal); }
        catch (_) {
          if (!current()) return;
          if (requestedMode === "native") {
            await this.nativeError(new Error("resolution_failed"));
            return;
          }
          resolution = { mode: "iframe", reason: "resolution_failed", progress: this.state.position };
        }
        finally { global.clearTimeout(timeout); }
        if (!current()) return;
      }
      if (!preservedState) this.state.position = Math.max(0, finite(resolution.progress, this.state.position));
      if (requestedMode === "native" && resolution.mode === "iframe" && retryableResolutionReasons.includes(resolution.reason)) {
        await this.nativeError(new Error(resolution.reason));
        return;
      }
      if (requestedMode === "native" && resolution.mode === "native" && !usableResolution(resolution)) {
        resolution = { ...resolution, mode: "iframe", reason: "invalid_resolution" };
      }
      this.mode = requestedMode === "native" ? resolution.mode : "iframe";
      try {
        if (this.mode === "native") {
          this.audioOnly = resolution.audioOnly === true;
          this.audioTracks = resolution.audioTracks ?? [];
          this.selectedAudio = resolution.selectedAudio;
          if (Array.isArray(resolution.qualities)) {
            this.availableQualities = [...new Set(resolution.qualities.map(qualityHeight).filter((height) => height > 0))].sort((a, b) => b - a);
          }
          this.expiresAt = Date.parse(resolution.expiresAt);
          this.renewAt = Math.max(Date.now() + 30000, this.expiresAt - 120000);
          this.watchdog.reset();
          this.started = false;
          this.resolvedAt = performance.now();
          this.monitoring = true;
          await this.createNative(resolution, current);
        } else {
          this.monitoring = false;
          if (requestedMode === "native" || reason === "fallback") {
            this.notice("Switched to YouTube player");
            if (reason !== "fallback") this.metric("fallback", resolution.reason || "server_fallback");
          }
          await this.createIframe(current);
        }
      } catch (error) {
        if (!current()) return;
        if (this.mode === "native") {
          await this.nativeError(error);
          return;
        }
        this.notice("YouTube player could not load. Reload to try again.", "error");
        this.viewError = "YouTube player could not load. Try again.";
        this.showLoading(false);
        this.metric("media_error", "iframe_failed");
      }
      if (!current()) return;
      this.switching = false;
      this.updateTVButton();
    }

    async createNative(resolution, current) {
      await loadHLS(this.options.assetURLs);
      if (!current()) return;
      const box = document.createElement("div");
      box.style.cssText = "position:absolute;inset:0;background:#000";
      const video = document.createElement("video");
      video.style.cssText = "width:100%;height:100%;object-fit:contain";
      video.playsInline = true;
      video.controls = false;
      // Restore the user's track and time before starting playback.
      video.autoplay = false;
      video.volume = this.state.volume / 100;
      video.muted = this.state.muted;
      box.append(video);
      let waveform;
      if (this.audioOnly) {
        video.style.opacity = "0";
        waveform = document.createElement("div");
        waveform.className = "feedlr-audio-visual";
        waveform.dataset.playing = "false";
        waveform.setAttribute("aria-label", "Audio only");
        const bars = document.createElement("div");
        bars.className = "feedlr-audio-wave";
        bars.setAttribute("aria-hidden", "true");
        for (let i = 0; i < 24; i++) {
          const bar = document.createElement("span");
          bar.style.setProperty("--bar", String(i));
          bars.append(bar);
        }
        waveform.append(bars);
        box.append(waveform);
      }
      this.root.append(box);
      const { Hls } = global;
      // The default byte budget can pull ten minutes of low-bitrate audio ahead of a seek.
      const player = Hls.isSupported() ? new Hls({ autoStartLoad: false, maxMaxBufferLength: 45, backBufferLength: 60 }) : null;
      if (!player && !video.canPlayType("application/vnd.apple.mpegurl")) throw new Error("unsupported_browser");
      this.playerAbort = new AbortController();
      const { signal } = this.playerAbort;
      const on = (name, handler) => video.addEventListener(name, handler, { signal });
      this.live = Boolean(resolution.isLive);
      const pending = { ...this.state };
      if (this.live) delete pending.position;
      const { audioSession, mediaSession } = global.navigator;
      // Safari can pause the video just before it reports the app switch.
      // Retry once at that boundary, never after a control or lock-screen pause.
      let playing = false, interruptedAt = -Infinity;
      if (this.deviceVolume && audioSession) {
        on("playing", () => {
          if (video.paused || video.ended) return;
          playing = true;
          interruptedAt = -Infinity;
        });
        on("pause", () => {
          if (playing && !document.hidden && !video.ended) interruptedAt = performance.now();
          playing = false;
        });
        document.addEventListener("visibilitychange", () => {
          if (document.hidden && performance.now() - interruptedAt < 1000 && video.paused && !video.ended) {
            interruptedAt = -Infinity;
            this.playVideo();
          }
        }, { signal });
      }
      if (audioSession) {
        const previous = audioSession.type;
        audioSession.type = "playback";
        signal.addEventListener("abort", () => { audioSession.type = previous; }, { once: true });
      }
      if (mediaSession) {
        const actions = {
          play: () => this.playVideo(), pause: () => this.pauseVideo(),
          seekbackward: ({ seekOffset = 10 }) => this.seekBy(-seekOffset),
          seekforward: ({ seekOffset = 10 }) => this.seekBy(seekOffset),
          seekto: ({ seekTime }) => this.seekTo(seekTime),
        };
        for (const [name, handler] of Object.entries(actions)) {
          try { mediaSession.setActionHandler(name, handler); }
          catch { continue; } // Safari versions differ in supported seek actions.
          signal.addEventListener("abort", () => mediaSession.setActionHandler(name, null), { once: true });
        }
        on("play", () => { mediaSession.playbackState = "playing"; });
        on("pause", () => { mediaSession.playbackState = "paused"; });
        signal.addEventListener("abort", () => { mediaSession.playbackState = "none"; }, { once: true });
      }
      const timeline = global.FeedlrControls.mount(this, box, video, player, signal);
      this.adapter = {
        video, player, waveform, timeline,
        snapshot: () => restoredState({ position: video.currentTime, playing: !video.paused && !video.ended, volume: video.volume * 100, muted: video.muted, rate: video.playbackRate }, pending, video.seeking),
        play: () => { pending.playing = true; return this.playNative(video, pending); },
        pause: () => {
          playing = false;
          interruptedAt = -Infinity;
          pending.playing = this.state.playing = false;
          video.pause();
        },
        seek: time => {
          pending.position = clamp(time, ...playbackWindow(video, player, this.live));
          video.currentTime = pending.position;
        },
        volume: value => { pending.volume = this.deviceVolume ? 100 : clamp(value, 0, 100); video.volume = pending.volume / 100; },
        destroy: () => {
          timeline.destroy();
          video.pause();
          player?.destroy();
          video.removeAttribute("src");
          video.load();
        },
      };
      on("play", () => { pending.playing = true; this.state.playing = true; this.tvHandedOff = false; this.blocked = false; this.checkRenewal(); this.publish(); });
      on("pause", () => { if (this.ready) { pending.playing = false; this.state.playing = false; this.saveProgress(); this.publish(); } });
      on("ended", () => { pending.playing = false; this.state.playing = false; this.saveProgress(); this.publish(); });
      on("loadeddata", () => { this.showLoading(false); });
      on("playing", () => { this.showLoading(false); });
      on("volumechange", () => { this.saveVolume(); this.publish(); });
      on("seeked", () => { delete pending.position; });
      await new Promise((resolve, reject) => {
        const failed = error => {
          if (!current() || signal.aborted) return;
          if (this.ready) this.nativeError(error);
          else reject(error);
        };
        signal.addEventListener("abort", () => resolve(), { once: true });
        on("error", () => failed(new Error(video.error?.code === 4 ? "unsupported_codec" : "native_error")));
        if (!player) {
          on("loadedmetadata", () => {
            if (!this.live && this.state.position) video.currentTime = this.state.position;
            resolve();
          });
          video.src = resolution.manifestUrl;
          return;
        }
        player.on(Hls.Events.ERROR, (_, error) => {
          if (!error.fatal) {
            // HLS can silently drop a manual level when a rendition URL fails.
            if (current() && this.ready && !this.audioOnly && this.quality !== "auto" && player.autoLevelEnabled) {
              if (this.qualityRetried || document.hidden || global.navigator.onLine === false) {
                this.quality = "auto";
                this.notice("Selected quality unavailable. Using Auto.");
              } else {
                this.qualityRetried = true;
                this.switchPlayer("native", this.snapshot(), "quality_switch");
              }
            }
            return;
          }
          if (error.details === "manifestIncompatibleCodecsError") failed(new Error("unsupported_codec"));
          else failed(error);
        });
        player.on(Hls.Events.LEVEL_LOADED, (_, { details }) => {
          if (details.live) { this.live = true; delete pending.position; }
        });
        player.on(Hls.Events.AUDIO_TRACKS_UPDATED, (_, { audioTracks }) => {
          const saved = this.audioPreference;
          const index = audioTracks.findIndex(t => saved ? t.lang === saved.lang && t.name === saved.name
            : /original/i.test(t.name) || t.attrs?.["YT-EXT-AUDIO-CONTENT-ID"]?.endsWith(".4"));
          if (index >= 0 && index !== player.audioTrack) player.audioTrack = index;
        });
        player.once(Hls.Events.MANIFEST_PARSED, () => {
          if (!this.audioOnly) {
            this.availableQualities = [...new Set(player.levels.map(qualityHeight).filter(Boolean))].sort((a, b) => b - a);
            const index = levelIndex(player.levels, this.quality);
            if (index >= 0) player.loadLevel = index;
          }
          player.startLoad(this.live ? -1 : this.state.position);
          resolve();
        });
        player.once(Hls.Events.MEDIA_ATTACHED, () => player.loadSource(resolution.manifestUrl));
        player.attachMedia(video);
      });
      if (!current()) return;
      video.playbackRate = this.state.rate;
      this.ready = true;
      this.flushSeeks();
      timeline.setData(this.chapters, this.options.segments);
      this.installTimeline(this.adapter, current);
      // Safari may only fetch metadata until a paused video is played.
      this.showLoading(this.state.playing && video.readyState < 2);
      video.requestVideoFrameCallback?.(() => { if (current()) this.watchdog.firstFrame = true; });
      if (this.state.playing) await this.playNative(video, pending);
      this.snapshot();
    }
    selectAudio(track) {
      const player = this.adapter.player;
      this.audioPreference = { lang: track.lang, name: track.name };
      if (this.audioOnly) return this.switchPlayer("native", this.snapshot(), "quality_switch");
      player.audioTrack = player.audioTracks.indexOf(track);
    }
    selectQuality(value) {
      const quality = qualityPreference(value);
      const player = this.adapter?.player;
      let reload = (quality === "audio") !== this.audioOnly;
      if (!reload && !this.audioOnly && player?.levels.length) {
        reload = !applyQuality(player, quality, this.live);
        if (reload && (document.hidden || global.navigator.onLine === false)) {
          this.notice("Selected quality unavailable. Keeping current quality.");
          return Promise.resolve();
        }
      }
      this.qualityRetried = false;
      this.quality = quality;
      write(qualityKey, quality);
      if (reload) return this.switchPlayer("native", this.snapshot(), "quality_switch");
      this.publish();
      return Promise.resolve();
    }
    async playNative(video, pending) {
      this.state.playing = true;
      if (this.blocked) {
        this.blocked = false;
        this.showLoading(video.readyState < 2);
      }
      try { await video.play(); }
      catch (error) {
        // A play promise can settle after renewal or navigation destroyed its
        // video. It must not change the replacement's policy or error state.
        if (this.disposed || this.adapter?.video !== video) return;
        if (error.name === "NotAllowedError") {
          this.blocked = true;
          pending.playing = false;
          this.state.playing = false;
          this.showLoading(false);
        } else if (error.name !== "AbortError") await this.nativeError(error);
      }
    }

    async createIframe(current) {
      await loadYouTube();
      if (!current()) return;
      const frame = document.createElement("div");
      frame.style.cssText = "position:absolute;inset:0;width:100%;height:100%";
      this.root.append(frame);
      await new Promise((resolve, reject) => {
        let destroyed = false;
        const pending = { ...this.state };
        let startPosition = pending.position;
        const cue = (time) => {
          startPosition = time;
          pending.rate = this.state.rate;
          player.cueVideoById({ videoId: this.options.video, startSeconds: time });
          player.setPlaybackRate(pending.rate);
        };
        const timer = global.setTimeout(() => reject(new Error("iframe_timeout")), 15000);
        const player = new global.YT.Player(frame, {
          height: "100%", width: "100%", videoId: this.options.video,
          playerVars: { start: Math.floor(this.state.position), autoplay: this.state.playing ? 1 : 0, playsinline: 1, rel: 0, enablejsapi: 1, iv_load_policy: 3, origin: global.location.origin },
          events: {
            onReady: () => {
              if (!current() || destroyed) return;
              global.clearTimeout(timer);
              player.setVolume(this.state.volume);
              if (this.state.muted) player.mute(); else player.unMute();
              if (!player.getAvailablePlaybackRates().includes(this.state.rate)) this.state.rate = pending.rate = 1;
              if (this.state.playing) {
                player.setPlaybackRate(this.state.rate);
                player.playVideo();
                if (startPosition) player.seekTo(startPosition, true);
              } else cue(startPosition);
              try { player.unloadModule("captions"); } catch (_) {}
              this.ready = true;
              this.flushSeeks();
              this.showLoading(false);
              resolve();
            },
            onStateChange: (event) => {
              if (!current() || destroyed || !this.ready) return;
              // The iframe can report the requested start before it loads at zero.
              if (event.data === 1 && startPosition) {
                const target = startPosition;
                startPosition = 0;
                if (player.getCurrentTime() < 2 && target > 2) {
                  pending.position = target;
                  player.seekTo(target, true);
                }
              }
              if ([0, 1, 2].includes(event.data)) this.state.playing = event.data === 1;
              if (event.data === 1) { this.tvHandedOff = false; this.blocked = false; }
              this.saveProgress();
              this.publish();
            },
            onError: () => { if (current() && !destroyed) { global.clearTimeout(timer); reject(new Error("iframe_failed")); } },
            onAutoplayBlocked: () => { if (current()) { pending.playing = false; this.state.playing = false; this.blocked = true; this.publish(); } },
          },
        });
        this.adapter = {
          duration: () => player.getDuration?.() || 0,
          snapshot: () => restoredState({ position: player.getCurrentTime() || startPosition, playing: [1, 3].includes(player.getPlayerState()), volume: player.getVolume(), muted: player.isMuted(), rate: player.getPlaybackRate() }, pending, player.getPlayerState() === 3),
          play: () => { pending.playing = true; player.playVideo(); }, pause: () => { pending.playing = false; player.pauseVideo(); },
          seek: (time) => {
            pending.position = Math.max(0, time);
            if (!this.state.playing && [-1, 5].includes(player.getPlayerState())) return cue(pending.position);
            startPosition = 0;
            player.seekTo(pending.position, true);
          },
          volume: (value) => { pending.volume = this.deviceVolume ? 100 : clamp(value, 0, 100); player.setVolume(pending.volume); },
          destroy: async () => { destroyed = true; global.clearTimeout(timer); player.destroy(); resolve(); },
        };
      });
    }

    async nativeError(error) {
      if (this.mode !== "native" || this.disposed || this.handlingError) return;
      // Background suspension and lost connectivity can interrupt either media
      // requests or initialization. Retry only once the browser can play again.
      if (document.hidden || global.navigator.onLine === false) {
        this.pendingNativeError ||= error;
        this.monitoring = false;
        this.switching = false;
        this.updateTVButton();
        return;
      }
      this.handlingError = true;
      const state = this.snapshot();
      const expired = expirationError(error, this.expiresAt);
      const unsupportedCodec = error.message === "unsupported_codec";
      const unsupported = error.message === "unsupported_browser" || unsupportedCodec;
      const known = unsupported || retryableResolutionReasons.includes(error.message) || ["resolution_failed", "startup_timeout", "playback_stall"].includes(error.message);
      const reason = expired ? "expired_media" : unsupportedCodec ? "unsupported_codec" : known ? error.message : "native_error";
      this.lastNativeError = { reason, category: error.type, code: error.response?.code, name: error.details };
      global.console?.warn?.("[Feedlr] Native playback failed", this.lastNativeError);
      this.metric("media_error", reason);
      if (!unsupported && !(expired ? this.expiryRetryUsed : this.nativeRetryUsed)) {
        if (expired) this.expiryRetryUsed = true;
        else this.nativeRetryUsed = true;
        await this.switchPlayer("native", state, expired ? "expiry_retry" : "native_retry");
      } else {
        await this.fallback(reason, state);
      }
    }
    fallback(reason, state = this.snapshot()) {
      if (this.mode !== "native" || this.disposed) return Promise.resolve();
      this.monitoring = false;
      this.metric("fallback", reason);
      return this.switchPlayer("iframe", state, "fallback");
    }
    resumePlayback() {
      if (this.disposed || document.hidden || global.navigator.onLine === false) return;
      this.lastTick = performance.now();
      this.watchdog.resetDeadlines();
      this.recoveryProgress = 0;
      if (this.pendingNativeError) {
        const error = this.pendingNativeError;
        this.pendingNativeError = null;
        this.nativeError(error);
      } else this.checkRenewal();
    }
    checkRenewal() {
      if (this.mode !== "native" || !this.ready || this.switching || this.tvSending || this.disposed || document.hidden || global.navigator.onLine === false) return;
      if (this.snapshot().playing && Date.now() >= this.renewAt) {
        this.renewAt = Infinity;
        this.switchPlayer("native", this.snapshot(), "renewal");
      }
    }
    tick() {
      const now = performance.now();
      // Discard scheduler suspension rather than treating a sleeping device as a stall.
      const elapsed = Math.min(1, (now - this.lastTick) / 1000);
      this.lastTick = now;
      if (this.disposed) return;
      const state = this.snapshot();
      if (this.mode === "native" && this.monitoring) {
        const active = state.playing && !this.blocked && !document.hidden && global.navigator.onLine !== false;
        const hadFrame = this.started;
        const previousPosition = this.watchdog.position;
        const reason = this.watchdog.tick(elapsed, active, state.position, this.watchdog.firstFrame);
        const advance = previousPosition === null ? 0 : state.position - previousPosition;
        const advancing = active && this.ready && !this.adapter?.video?.seeking && advance > 0.01 && advance <= elapsed * state.rate + 1;
        this.recoveryProgress = advancing ? this.recoveryProgress + elapsed : 0;
        // Re-arm recovery after sustained playback, never just a successful
        // load, seeks, or one decoded frame, which could cause retry loops.
        if (this.recoveryProgress >= 5) this.nativeRetryUsed = this.expiryRetryUsed = false;
        if (this.watchdog.firstFrame && !hadFrame) {
          this.started = true;
          this.metric("startup", "native", (performance.now() - this.resolvedAt) / 1000);
        }
        if (reason) { this.nativeError(new Error(reason)); return; }
        this.checkRenewal();
      }
      if (this.ready && state.playing && !this.live && !this.adapter.video?.seeking) {
        const segment = this.sponsors.find((item) => state.position >= item.start && state.position < item.end);
        if (segment) { this.adapter.seek(segment.end); this.notice("SponsorBlock skipped a video segment"); }
      }
      this.publish();
    }
    saveVolume() {
      if (this.deviceVolume || !this.ready || !this.adapter) return;
      const volume = Math.round(this.adapter.snapshot().volume);
      write("player-volume", volume);
      write(`player-volume-${this.options.channel}`, volume);
    }
    saveProgress() {
      if (!this.ready || !this.adapter || this.disposed) return;
      this.saveVolume();
      if (!this.options.withProgress || this.live || this.tvSending || this.tvHandedOff) return;
      const position = Math.floor(this.snapshot().position);
      if (position <= 0 || position === this.lastProgress) return;
      this.lastProgress = position;
      const volume = Math.round(this.snapshot().volume);
      const writeProgress = this.options.persistProgress
        ? this.options.persistProgress(position, volume)
        : fetch(`/api/v1/media/${encodeURIComponent(this.options.video)}/state`, {
          method: "PATCH", credentials: "same-origin", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ progressSeconds: position, volume }), keepalive: true,
        }).then((response) => { if (!response.ok) throw new Error("progress_write_failed"); });
      const request = Promise.resolve(writeProgress).catch(() => { if (this.lastProgress === position) this.lastProgress = -1; }).finally(() => this.progressWrites.delete(request));
      this.progressWrites.add(request);
    }
    hotkey(event) {
      const seek = ["ArrowLeft", "ArrowRight"].includes(event.key);
      const seekBar = seek && event.target?.classList?.contains("feedlr-seek");
      const barArrow = event.key.startsWith("Arrow") && event.target?.matches?.(".feedlr-controls button");
      if (this.disposed || event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey ||
          (!seekBar && !barArrow && event.target?.closest?.("input,textarea,select,button,a,summary,dialog,[role=dialog],[role=menu],[role=tablist],.ui-action-menu,[contenteditable=true]"))) return;
      if (event.key === "Escape") {
        if (this.options.externalUI) return;
        event.preventDefault();
        this.cleanup();
        global.location.href = this.options.returnURL;
        return;
      }
      if (seek) {
        event.preventDefault();
        event.stopPropagation();
        this.adapter?.timeline?.reveal?.();
        this.seekBy(event.key === "ArrowLeft" ? -5 : 5);
        return;
      }
      if (!this.ready || !this.adapter) return;
      if (this.deviceVolume && ["ArrowUp", "ArrowDown"].includes(event.key)) return;
      const state = this.snapshot();
      const actions = {
        " ": () => state.playing ? this.adapter.pause() : this.adapter.play(),
        ArrowUp: () => this.adapter.volume(state.volume + 5), ArrowDown: () => this.adapter.volume(state.volume - 5),
      };
      if (actions[event.key]) { event.preventDefault(); this.adapter.timeline?.reveal?.(); actions[event.key](); }
    }
    seekBy(delta) {
      if (this.disposed || !Number.isFinite(delta)) return;
      this.seekQueue.push({ delta });
      this.flushSeeks();
    }
    flushSeeks() {
      if (!this.ready || !this.adapter || !this.seekQueue.length) return;
      let position = this.snapshot().position;
      const duration = this.adapter.video?.duration;
      const end = Number.isFinite(duration) ? duration : Infinity;
      // Preserve command order and clamp each step, then issue one media seek.
      // The queue belongs to the controller so replacing an adapter retains it.
      for (const seek of this.seekQueue) position = clamp(seek.position ?? position + seek.delta, 0, end);
      this.seekQueue.length = 0;
      this.adapter.seek(position);
    }
    cleanup() {
      if (this.disposed) return this.teardown;
      this.saveProgress();
      this.disposed = true;
      this.seekQueue.length = 0;
      this.generation++;
      this.abort.abort();
      this.resolveAbort?.abort();
      this.stopTVStatus();
      this.tvSendAbort?.abort();
      global.clearTimeout(this.tvSendTimeout);
      global.clearInterval(this.timer);
      global.clearInterval(this.progressTimer);
      const teardown = this.destroyAdapter();
      this.listeners.clear();
      if (global.feedlr_player === this) delete global.feedlr_player;
      return teardown;
    }
    // Commands consumed by the React playback integration.
    playVideo() { return this.adapter?.play(); }
    pauseVideo() { this.adapter?.pause(); this.publish(); }
    retry() { this.nativeRetryUsed = false; this.expiryRetryUsed = false; return this.switchPlayer(this.options.authenticated ? "native" : "iframe", this.snapshot(), "retry"); }
    seekTo(time) {
      if (this.disposed || !Number.isFinite(time)) return;
      this.seekQueue.push({ position: time });
      this.flushSeeks();
    }
    getCurrentTime() { return this.snapshot().position; }
    getPlayerState() { return this.snapshot().playing ? 1 : 2; }
    getVolume() { return this.snapshot().volume; }
    setVolume(value) { this.adapter?.volume(value); }
  }

  function mount(options) {
    global.feedlr_player?.cleanup?.();
    global.feedlrPodcastPlayer?.cleanup?.();
    const controller = new Controller(options);
    global.feedlr_player = controller;
    return controller;
  }
  const api = { mount, Controller, PlaybackWatchdog, usableResolution, expirationError, applyQuality, playbackWindow, restoredState, initialVolume, qualityLabel, qualityPreference, qualityHeight, normalizeSponsors, blendTimeline, formatTimelineTime };
  if (typeof module !== "undefined" && module.exports) module.exports = api;
  else global.FeedlrPlayer = api;
})(typeof window !== "undefined" ? window : globalThis);
