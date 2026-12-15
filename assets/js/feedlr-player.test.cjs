const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const fs = require('node:fs');
const { EventEmitter } = require('node:events');
const { PlaybackWatchdog, applyQuality, expirationError, restoredState, initialVolume, qualityLabel, qualityHeight } = require('./feedlr-player.js');

function storage() {
  const values = new Map();
  return { getItem: (key) => values.get(key) ?? null, setItem: (key, value) => values.set(key, String(value)) };
}

test('startup and continuous stall deadlines exclude suspended playback', () => {
  const watchdog = new PlaybackWatchdog();
  assert.equal(watchdog.tick(9, true, 60, false), null);
  assert.equal(watchdog.tick(300, false, 60, false), null);
  assert.equal(watchdog.tick(1, true, 60, false), 'startup_timeout');
  watchdog.reset();
  assert.equal(watchdog.tick(0, true, 60, true), null);
  assert.equal(watchdog.tick(14, true, 60, true), null);
  assert.equal(watchdog.tick(300, false, 60, true), null);
  assert.equal(watchdog.tick(1, true, 61, true), null); // a decoded advance resets stall
  assert.equal(watchdog.tick(15, true, 61, true), 'playback_stall');
});

test('manual quality selection fixes a level and Auto restores adaptive streaming', () => {
  const hls = { levels: [{ height: 720, bitrate: 200 }], set currentLevel(_) { assert.fail('discarded playing buffer'); } };
  applyQuality(hls, '720');
  assert.equal(hls.nextLevel, 0);
  applyQuality(hls, 'auto');
  assert.equal(hls.loadLevel, -1);
  applyQuality(hls, '2160');
  assert.equal(hls.nextLevel, 0);
});

test('switching a fully buffered VOD replaces the old quality even without another download', () => {
  const player = { levels: [{ height: 360 }, { height: 720 }], bufferedToEnd: true, currentLevel: 1, nextLevel: 1 };
  applyQuality(player, '720');
  assert.equal(player.loadLevel, 1);
  applyQuality(player, '360');
  assert.equal(player.currentLevel, 0);
});

test('only expiry or authentication HTTP failures justify an expiry retry', () => {
  for (const code of [401, 403, 500]) {
    assert.equal(expirationError({ type: 'networkError', response: { code } }, 10000, 1), code !== 500);
  }
  assert.equal(expirationError({ type: 'mediaError' }, 10000, 10001), true);
});

function harness({ resolutions = [], tvStatuses = [], tvSends = [], progressResponses = [], hlsLoads = [], styleLoads = [], chapterResponses = [], segments = [], audioTracks = [], nativeAutoplay = false, authenticated = true, blocked = false, hlsLoadError, autoMount = true, legacyIframeChoice = false, mobile = false, savedVolume, storageBlocked = false, iframeSeekDelayed = false, externalUI = false, persistProgress, assetURLs } = {}) {
  const timers = new Map();
  let nextTimer = 1;
  const requests = [];
  const players = [];
  const iframes = [];
  const order = [];
  const event = (type, values = {}) => Object.assign(new Event(type), values);
  class Element extends EventTarget {
    constructor(tag) {
      super(); this.tagName = tag; this.style = { setProperty() {} }; this.dataset = {}; this.children = [];
      const classes = new Set();
      this.classList = { add: (name) => classes.add(name), remove: (name) => classes.delete(name), contains: (name) => classes.has(name), toggle: (name, force) => { if (force ?? !classes.has(name)) classes.add(name); else classes.delete(name); } }; this.volume = 1; this.muted = false;
      this.currentTime = 0; this.playbackRate = 1; this.paused = true; this.ended = false; this.duration = 5000;
    }
    append(...children) { this.children.push(...children); }
    insertBefore(child, before) { const index = this.children.indexOf(before); this.children.splice(index < 0 ? this.children.length : index, 0, child); }
    replaceChildren(...children) { this.children = children; }
    setAttribute(key, value) { this[key] = value; }
    removeAttribute() {}
    querySelector() { return null; }
    querySelectorAll() { return []; }
    contains(element) { return this === element || this.children.some((child) => child.contains(element)); }
    remove() { this.removed = true; }
    canPlayType(type) { return type === 'application/vnd.apple.mpegurl' ? 'maybe' : ''; }
    load() {}
    async play() {
      if (blocked === true || blocked === 'native') { const error = new Error('blocked'); error.name = 'NotAllowedError'; throw error; }
      this.paused = false; this.dispatchEvent(event('play')); this.dispatchEvent(event('playing'));
      this.frameCallback?.();
    }
    pause() { if (!this.paused) { this.paused = true; this.dispatchEvent(event('pause')); } }
    requestVideoFrameCallback(callback) { this.frameCallback = callback; return 1; }
  }
  const elements = new Map(['player', 'player-loading', 'close-button', 'send-to-tv-btn'].map((id) => [id, new Element('div')]));
  elements.get('send-to-tv-btn').hidden = true;
  elements.get('send-to-tv-btn').disabled = true;
  const doc = Object.assign(new EventTarget(), {
    getElementById: (id) => elements.get(id), createElement: (tag) => new Element(tag),
    querySelector: () => null, head: new Element('head'), hidden: false,
  });
  const appendAsset = doc.head.append.bind(doc.head);
  doc.head.append = (element) => {
    appendAsset(element);
    if (element.tagName !== 'link') return;
    const result = styleLoads.shift();
    if (result === 'pending') return;
    queueMicrotask(() => {
      if (result === 'error') element.onerror?.();
      else { element.sheet = {}; element.onload?.(); }
    });
  };
  doc.querySelector = (selector) => {
    const marker = /^link\[data-(feedlr-player)\]$/.exec(selector)?.[1];
    return marker ? doc.head.children.find((element) => !element.removed && element[`data-${marker}`]) ?? null : null;
  };
  class Hls extends EventEmitter {
    static Events = {
      MEDIA_ATTACHED: 'hlsMediaAttached', MANIFEST_PARSED: 'hlsManifestParsed', ERROR: 'hlsError',
      AUDIO_TRACKS_UPDATED: 'hlsAudioTracksUpdated', AUDIO_TRACK_SWITCHED: 'hlsAudioTrackSwitched',
      LEVEL_LOADED: 'hlsLevelLoaded', LEVEL_SWITCHED: 'hlsLevelSwitched',
    };
    static isSupported() { return true; }
    constructor(config) {
      super();
      this.config = config;
      this.levels = []; this.currentLevel = -1;
      this.audioTracks = []; this.audioTrack = -1;
      players.push(this); order.push('create');
    }
    trigger(name, data) { this.emit(name, name, data); }
    attachMedia(video) {
      this.video = video;
      queueMicrotask(() => this.trigger(Hls.Events.MEDIA_ATTACHED, { media: video }));
    }
    loadSource(url) {
      this.url = url;
      this.autoplayAtLoad = this.video.autoplay;
      const loading = hlsLoads.shift();
      queueMicrotask(async () => {
        try {
          if (hlsLoadError) throw hlsLoadError;
          await loading;
        } catch (error) {
          this.trigger(Hls.Events.ERROR, { type: 'networkError', details: 'manifestLoadError', error, ...error, fatal: true });
          return;
        }
        if (this.destroyed) return;
        this.levels = url.endsWith('/audio-session/manifest.m3u8') ? [{ bitrate: 128000 }] : [
          { width: 1280, height: 720, bitrate: 1500000 }, { width: 1920, height: 1080, bitrate: 3000000 },
        ];
        this.audioTracks = url.endsWith('/audio-session/manifest.m3u8') ? [] : structuredClone(audioTracks);
        this.audioTrack = this.audioTracks.findIndex(track => track.default);
        this.trigger(Hls.Events.AUDIO_TRACKS_UPDATED, { audioTracks: this.audioTracks });
        this.trigger(Hls.Events.MANIFEST_PARSED, { levels: this.levels, audioTracks: this.audioTracks });
        if (this.config.autoStartLoad !== false) this.startLoad(this.config.startPosition);
      });
    }
    startLoad(position) {
      this.startPosition = position;
      this.audioAtStart = this.audioTrack;
      if (position >= 0) this.video.currentTime = position;
      if (nativeAutoplay && this.video.autoplay) this.video.play();
    }
    destroy() {
      this.destroyed = true; order.push('destroy'); this.removeAllListeners();
      this.video.pause(); this.video.currentTime = 0; this.video.dispatchEvent(event('ended'));
    }
  }
  const FeedlrControls = {
    mount(controller, box, video, hls, signal) {
      const controls = {
        controller, box, video, signal,
        setData(chapters, segments) { this.chapters = chapters; this.segments = segments; },
        destroy() { this.destroyed = true; },
      };
      if (hls) hls.controls = controls;
      return controls;
    },
  };
  class YouTube {
    constructor(_frame, options) {
      this.options = options; this.position = options.playerVars.start; this.state = -1; this.volume = 100; this.muted = false; this.rate = 1;
      iframes.push(this);
      queueMicrotask(() => options.events.onReady());
    }
    setVolume(value) { this.volume = value; }
    getVolume() { return this.volume; }
    mute() { this.muted = true; } unMute() { this.muted = false; } isMuted() { return this.muted; }
    getAvailablePlaybackRates() { return [0.5, 1, 1.5, 2]; }
    setPlaybackRate(value) { this.rate = value; } getPlaybackRate() { return this.rate; }
    seekTo(value) { if (!iframeSeekDelayed) this.position = value; } getCurrentTime() { return this.position; }
    playVideo() { if (blocked === 'iframe') { this.options.events.onAutoplayBlocked(); return; } this.state = 1; this.options.events.onStateChange({ data: 1 }); }
    pauseVideo() { this.state = 2; this.options.events.onStateChange({ data: 2 }); }
    getPlayerState() { return this.state; } unloadModule() {} destroy() { this.position = 0; this.options.events.onStateChange({ data: 0 }); }
  }
  const win = Object.assign(new EventTarget(), {
    document: doc, navigator: { onLine: true }, location: { origin: 'https://feedlr.test' }, matchMedia: () => ({ matches: mobile }),
    sessionStorage: storage(), localStorage: storage(), Hls, FeedlrControls, YT: { Player: YouTube },
    setTimeout: (callback, ms) => { const id = nextTimer++; timers.set(id, { callback, ms }); return id; },
    clearTimeout: (id) => timers.delete(id),
    setInterval: (callback, ms) => { const id = nextTimer++; timers.set(id, { callback, ms }); return id; },
    clearInterval: (id) => timers.delete(id),
  });
  const fresh = (progress = 120, audioOnly = false) => ({
    mode: 'native', reason: 'ready', progress, audioOnly, qualities: [{width:1280,height:720},{width:1920,height:1080}],
    manifestUrl: `/api/playback/${audioOnly ? 'audio-session' : 'session'}/manifest.m3u8`,
    expiresAt: new Date(Date.now() + 3600000).toISOString(),
  });
  const fetch = async (url, options) => {
    requests.push({ url, ...options });
    if (url === '/api/v1/tv/status') {
      const next = tvStatuses.length ? await tvStatuses.shift() : { online: false, screenName: '' };
      if (next instanceof Error) throw next;
      return next.ok === undefined ? { ok: true, json: async () => next } : next;
    }
    if (url.endsWith('/chapters')) {
      const next = chapterResponses.length ? await chapterResponses.shift() : { chapters: [] };
      if (next instanceof Error) throw next;
      return next.ok === undefined ? { ok: true, json: async () => next } : next;
    }
    if (url.endsWith('/tv')) {
      const next = tvSends.length ? await tvSends.shift() : { ok: true, status: 204 };
      if (next instanceof Error) throw next;
      return next;
    }
    if (url.endsWith('/state') && progressResponses.length) return progressResponses.shift();
    if (url.endsWith('/playback')) {
      const next = resolutions.length ? resolutions.shift() : (JSON.parse(options.body).mode === 'iframe' ? { mode: 'iframe', progress: 120 } : fresh(120, JSON.parse(options.body).audioOnly));
      if (next instanceof Error) throw next;
      return { ok: true, json: async () => next };
    }
    return { ok: true };
  };
  const options = { video: 'one', channel: 'channel', progress: 1, volume: 50, authenticated, withProgress: authenticated, returnURL: '/', segments,
    externalUI, root: externalUI ? Object.assign(new Element('div'), { isConnected: true }) : undefined, persistProgress, assetURLs };
  if (legacyIframeChoice) win.sessionStorage.setItem('feedlr-player-mode:one', 'iframe');
  if (savedVolume !== undefined) win.localStorage.setItem('player-volume', savedVolume);
  if (storageBlocked) Object.defineProperty(win, 'localStorage', { get() { throw new DOMException('Storage access denied', 'SecurityError'); } });
  vm.runInNewContext(fs.readFileSync(require.resolve('./feedlr-player.js'), 'utf8'), { window: win, document: doc, fetch, performance, AbortController, URL, console });
  const controller = autoMount ? win.FeedlrPlayer.mount(options) : undefined;
  return { controller, options, win, doc, timers, requests, players, iframes, elements, order, fresh, event };
}

test('external video views receive cached immutable snapshots and release subscriptions', async () => {
  const h = harness({ externalUI: true });
  await h.controller.start;
  const initial = h.controller.getSnapshot();
  assert.equal(h.controller.getSnapshot(), initial);
  assert.equal(Object.isFrozen(initial), true);
  assert.equal(Object.isFrozen(initial.qualities), true);
  let updates = 0;
  const unsubscribe = h.controller.subscribe(() => updates++);
  h.controller.publish();
  assert.equal(updates, 0);
  h.controller.pauseVideo();
  assert.equal(h.controller.getSnapshot().playing, false);
  assert.ok(updates > 0);
  const paused = h.controller.getSnapshot();
  h.controller.publish();
  assert.equal(h.controller.getSnapshot(), paused);
  unsubscribe();
  const count = updates;
  await h.controller.playVideo();
  assert.equal(updates, count);
  await h.controller.cleanup();
});

test('external video root and TV handoff need no legacy toolbar and use provided progress writer', async () => {
  const writes = [];
  const h = harness({ externalUI: true, tvStatuses: [{ online: true, screenName: 'Living room' }], persistProgress: async (...values) => { writes.push(values); } });
  await h.controller.start;
  await settle();
  assert.notEqual(h.controller.root, h.elements.get('player'));
  assert.equal(h.elements.get('player').children.length, 0);
  assert.equal(h.elements.get('send-to-tv-btn').hidden, true);
  assert.equal(h.controller.getSnapshot().tvOnline, true);
  h.controller.adapter.video.currentTime = 225;
  h.controller.saveProgress();
  await settle();
  assert.deepEqual(writes.at(-1), [225, 50]);
  assert.equal(h.requests.some(request => request.url.endsWith('/state')), false);
  await h.controller.sendToTV();
  assert.equal(h.requests.find(request => request.url.endsWith('/tv')).url, '/api/v1/media/one/tv');
  assert.equal(h.controller.getSnapshot().notice, 'Sent to TV');
  assert.equal(h.controller.getSnapshot().noticeTone, 'success');
  assert.equal(h.controller.getSnapshot().playing, false);
  await h.controller.cleanup();
});

test('iframe user playback clears a prior autoplay block for an external view', async () => {
  const h = harness({ externalUI: true, authenticated: false, blocked: 'iframe' });
  await h.controller.start;
  assert.equal(h.controller.getSnapshot().blocked, true);
  h.iframes[0].state = 1;
  h.iframes[0].options.events.onStateChange({ data: 1 });
  assert.equal(h.controller.getSnapshot().blocked, false);
  assert.equal(h.controller.getSnapshot().playing, true);
  await h.controller.cleanup();
});

async function settle() { for (let i = 0; i < 6; i++) await new Promise(setImmediate); }

function seekKey(h, key, { target = h.doc, ...values } = {}) {
  const event = Object.assign(new Event('keydown', { bubbles: true, cancelable: true }), { key, ...values });
  Object.defineProperty(event, 'target', { value: target });
  h.doc.dispatchEvent(event);
  // The harness has no DOM tree; model bubbling to a competing window listener.
  if (!event.cancelBubble) h.win.dispatchEvent(event);
  return event;
}

test('seek arrows apply once before competing native keyboard handlers, including the focused seek bar', async () => {
  const h = harness();
  await h.controller.start;
  let competingSeeks = 0;
  h.win.addEventListener('keydown', () => { competingSeeks++; });
  assert.equal(seekKey(h, 'ArrowRight').defaultPrevented, true);
  assert.equal(h.controller.getCurrentTime(), 125);
  const slider = h.doc.createElement('input');
  slider.classList.add('feedlr-seek');
  slider.closest = () => slider;
  seekKey(h, 'ArrowRight', { target: slider, repeat: true });
  assert.equal(h.controller.getCurrentTime(), 130);
  assert.equal(competingSeeks, 0);
  h.controller.cleanup();
});

test('seek shortcuts preserve editable controls and modifier keys', async () => {
  const h = harness();
  await h.controller.start;
  const input = h.doc.createElement('input');
  input.closest = () => input;
  for (const values of [{ target: input }, { altKey: true }, { ctrlKey: true }, { metaKey: true }]) {
    assert.equal(seekKey(h, 'ArrowRight', values).defaultPrevented, false);
  }
  assert.equal(h.controller.getCurrentTime(), 120);
  h.controller.cleanup();
});

test('seek arrows stay inside action menus and dialogs', async () => {
  const h = harness();
  await h.controller.start;
  for (const selector of ['summary', '.ui-action-menu', 'dialog']) {
    const target = h.doc.createElement('div');
    target.closest = (query) => query.split(',').includes(selector) ? target : null;
    assert.equal(seekKey(h, 'ArrowRight', { target }).defaultPrevented, false, selector);
  }
  assert.equal(h.controller.getCurrentTime(), 120);
  h.controller.cleanup();
});

for (const mode of ['native', 'iframe']) {
  test(`repeated ${mode} seek arrows accumulate while the player still reports a buffering position`, async () => {
    const h = harness({ authenticated: mode === 'native', iframeSeekDelayed: mode === 'iframe' });
    await h.controller.start;
    const requested = [];
    let acknowledged = h.controller.getCurrentTime();
    if (mode === 'native') {
      Object.defineProperty(h.controller.adapter.video, 'currentTime', {
        get: () => acknowledged, set: (value) => requested.push(value),
      });
      h.controller.adapter.video.seeking = true;
    } else {
      const original = h.controller.adapter.seek;
      h.controller.adapter.seek = (value) => { requested.push(value); original(value); };
    }
    h.controller.showLoading(true);
    const start = acknowledged;
    for (const key of ['ArrowRight', 'ArrowRight', 'ArrowRight', 'ArrowLeft', 'ArrowRight']) {
      seekKey(h, key, { repeat: true });
      h.controller.tick();
    }
    assert.deepEqual(requested, [start + 5, start + 10, start + 15, start + 10, start + 15]);
    assert.equal(h.controller.getCurrentTime(), start + 15);
    h.controller.cleanup();
  });

  test(`partial ${mode} seek acknowledgement cannot shorten the next keyboard seek`, async () => {
    const h = harness({ authenticated: mode === 'native', iframeSeekDelayed: mode === 'iframe' });
    await h.controller.start;
    const start = h.controller.getCurrentTime();
    let acknowledged = start;
    const requested = [];
    if (mode === 'native') {
      Object.defineProperty(h.controller.adapter.video, 'currentTime', {
        get: () => acknowledged, set: (value) => requested.push(value),
      });
      h.controller.adapter.video.seeking = true;
    } else {
      const originalSeek = h.controller.adapter.seek;
      h.controller.adapter.seek = (value) => { requested.push(value); originalSeek(value); };
      h.iframes[0].state = 3;
    }
    seekKey(h, 'ArrowRight');
    acknowledged = start + 3;
    if (mode === 'iframe') h.iframes[0].position = acknowledged;
    h.controller.tick();
    assert.equal(h.controller.getCurrentTime(), start + 5);
    seekKey(h, 'ArrowRight', { repeat: true });
    assert.deepEqual(requested, [start + 5, start + 10]);
    // A completed seek releases the target so subsequent playback supplies
    // the base for the next key press.
    acknowledged = start + 10;
    if (mode === 'native') h.controller.adapter.video.seeking = false;
    else { h.iframes[0].position = acknowledged; h.iframes[0].state = 1; }
    h.controller.snapshot();
    acknowledged += 3;
    if (mode === 'iframe') h.iframes[0].position = acknowledged;
    seekKey(h, 'ArrowRight');
    assert.equal(requested.at(-1), start + 18);
    h.controller.cleanup();
  });
}

test('seek presses survive initial resolution and media loading and apply together', async () => {
  const resolution = deferred(), loading = deferred();
  const h = harness({ resolutions: [resolution.promise], hlsLoads: [loading.promise] });
  seekKey(h, 'ArrowRight');
  seekKey(h, 'ArrowRight', { repeat: true });
  resolution.resolve(h.fresh(120));
  await settle();
  assert.equal(h.controller.ready, false);
  const seeks = [];
  const originalSeek = h.controller.adapter.seek;
  h.controller.adapter.seek = (value) => { seeks.push(value); originalSeek(value); };
  seekKey(h, 'ArrowLeft', { repeat: true });
  seekKey(h, 'ArrowRight', { repeat: true });
  loading.resolve();
  await h.controller.start;
  assert.equal(h.controller.getCurrentTime(), 130);
  assert.equal(h.controller.adapter.video.currentTime, 130);
  assert.deepEqual(seeks, [130], 'loading input should issue one final media seek');
  h.controller.cleanup();
});

test('closing during loading discards seek commands before a new video mounts', async () => {
  const loading = deferred();
  const h = harness({ hlsLoads: [loading.promise] });
  await settle();
  seekKey(h, 'ArrowRight');
  h.controller.cleanup();
  h.controller.seekTo(500);
  const next = h.win.FeedlrPlayer.mount({ ...h.controller.options, video: 'two' });
  await next.start;
  loading.resolve();
  await h.controller.start;
  assert.equal(h.controller.ready, false);
  assert.equal(next.getCurrentTime(), 120);
  assert.equal(next.adapter.video.currentTime, 120);
  next.cleanup();
});

test('seek presses survive renewal and a failed native load falling back to iframe', async () => {
  const loading = deferred();
  const h = harness({ hlsLoads: [Promise.resolve(), loading.promise] });
  await h.controller.start;
  h.controller.seekTo(300);
  const switching = h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  seekKey(h, 'ArrowRight');
  await settle();
  seekKey(h, 'ArrowRight', { repeat: true });
  seekKey(h, 'ArrowLeft', { repeat: true });
  loading.reject({ type: 'mediaError', details: 'manifestIncompatibleCodecsError' });
  await switching;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 305);
  h.controller.cleanup();
});

test('queued seek commands keep their order and clamp each step at media boundaries', async () => {
  const loading = deferred();
  const h = harness({ hlsLoads: [loading.promise] });
  await settle();
  h.controller.seekTo(0);
  seekKey(h, 'ArrowLeft');
  seekKey(h, 'ArrowRight');
  loading.resolve();
  await h.controller.start;
  assert.equal(h.controller.getCurrentTime(), 5);
  const nextLoad = deferred();
  h.players[0].video.currentTime = 4998;
  h.controller.resolve = () => nextLoad.promise;
  const switching = h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  seekKey(h, 'ArrowRight');
  seekKey(h, 'ArrowLeft');
  nextLoad.resolve(h.fresh());
  await switching;
  assert.equal(h.controller.getCurrentTime(), 4995);
  h.controller.cleanup();
});

test('blocked storage getters do not prevent native playback or player switches', async () => {
  const h = harness({ storageBlocked: true });
  await h.controller.start;
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.quality, 'auto');
  assert.equal(h.controller.snapshot().volume, 50);
  h.controller.setVolume(33);
  h.controller.saveVolume();
  await h.controller.selectQuality('720');
  await h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'manual_switch');
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.snapshot().volume, 33);
  assert.equal(h.controller.quality, '720');
  h.controller.cleanup();
});

test('browser HLS waits for metadata and restores progress when hls.js is unsupported', async () => {
  const h = harness({ autoMount: false });
  h.win.Hls.isSupported = () => false;
  const controller = h.win.FeedlrPlayer.mount(h.options);
  await settle();
  assert.equal(h.players.length, 0);
  assert.equal(controller.ready, false);
  const video = controller.adapter.video;
  assert.equal(video.src, h.fresh().manifestUrl);
  assert.equal(video.paused, true);
  video.dispatchEvent(h.event('loadedmetadata'));
  await controller.start;
  assert.equal(video.currentTime, 120);
  assert.equal(video.paused, false);
  controller.cleanup();
});

test('live playback starts at the live edge, clamps DVR seeks and never saves VOD progress', async () => {
  const resolution = deferred();
  const h = harness({ resolutions: [resolution.promise] });
  resolution.resolve({ ...h.fresh(120), isLive: true });
  await h.controller.start;
  const player = h.players[0];
  assert.equal(player.startPosition, -1);
  player.video.seekable = { length: 1, start: () => 500, end: () => 800 };
  h.controller.seekTo(200);
  assert.equal(player.video.currentTime, 500);
  h.controller.seekTo(900);
  assert.equal(player.video.currentTime, 800);
  player.latestLevelDetails = {live: true, fragmentStart: 540, edge: 840};
  h.controller.seekTo(500);
  assert.equal(player.video.currentTime, 540);
  h.controller.seekTo(980);
  assert.equal(player.video.currentTime, 840);
  h.controller.saveProgress();
  h.controller.cleanup();
  assert.equal(h.requests.some(request => request.url.endsWith('/state')), false);
});

test('hls.js can recover nonfatal errors without a controller reload or fallback', async () => {
  const h = harness();
  await h.controller.start;
  const player = h.players[0];
  player.trigger(h.win.Hls.Events.ERROR, { fatal: false, type: 'networkError', details: 'fragLoadError', response: { code: 503 } });
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.ready, true);
  assert.equal(h.players.length, 1);
  assert.equal(player.video.paused, false);
  assert.equal(h.requests.filter(request => request.url.endsWith('/playback')).length, 1);
  h.controller.cleanup();
});

test('fatal HLS errors retain diagnostic codes without including signed media URLs', async () => {
  const h = harness();
  await h.controller.start;
  h.players[0].trigger(h.win.Hls.Events.ERROR, {
    fatal: true, type: 'networkError', details: 'fragLoadError',
    response: { code: 403, url: 'https://media.example/signed-private-url' },
  });
  await settle();
  assert.deepEqual({ ...h.controller.lastNativeError }, { reason: 'expired_media', category: 'networkError', code: 403, name: 'fragLoadError' });
  assert.equal(h.players.length, 2);
  assert.equal(h.controller.mode, 'native');
  h.controller.cleanup();
});

test('incompatible HLS manifest codecs fall back once and retain a safe failure reason', async () => {
  const error = { type: 'mediaError', details: 'manifestIncompatibleCodecsError', url: 'https://media.example/signed-private-url' };
  const h = harness({ hlsLoadError: error });
  await h.controller.start;
  assert.equal(h.players.length, 1, 'a missing decoder must not trigger a second native load');
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.lastNativeError.reason, 'unsupported_codec');
  assert.ok(!JSON.stringify(h.controller.lastNativeError).includes('signed-private-url'));
  assert.equal(h.requests.filter(request => request.url.endsWith('/playback/events') && JSON.parse(request.body).event === 'fallback').length, 1);
  h.controller.cleanup();
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((done, fail) => { resolve = done; reject = fail; });
  return { promise, resolve, reject };
}

test('TV action appears for an online paired screen and waits for a ready player', async () => {
  const h = harness({ tvStatuses: [{ online: false }, { online: true, screenName: 'Living room' }] });
  const button = h.elements.get('send-to-tv-btn');
  assert.equal(button.hidden, true);
  await h.controller.start;
  assert.equal(button.hidden, true);
  const poll = h.timers.get(h.controller.tvTimer);
  assert.equal(poll.ms, 15000);
  await poll.callback();
  assert.equal(button.hidden, false);
  assert.equal(button.disabled, false);
  assert.equal(button['aria-label'], 'Send to TV (Living room)');
  assert.equal(button.title, button['aria-label']);
  const switching = h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  assert.equal(button.disabled, true);
  await h.controller.sendToTV();
  assert.equal(h.requests.some((request) => request.url.endsWith('/tv')), false);
  await switching;
  assert.equal(button.disabled, false);
  h.controller.cleanup();
});

test('Safari app switch resumes interrupted playback but respects explicit pauses', async () => {
  const manifest = deferred();
  const h = harness({ mobile: true, autoMount: false, hlsLoads: [manifest.promise] });
  const actions = new Map();
  h.win.navigator.audioSession = { type: 'auto' };
  h.win.navigator.mediaSession = { setActionHandler: (name, handler) => actions.set(name, handler) };
  const controller = h.win.FeedlrPlayer.mount(h.options);
  await settle();
  actions.get('pause')();
  manifest.resolve();
  await controller.start;
  const video = controller.adapter.video;
  assert.equal(video.paused, true);
  actions.get('play')();
  const visibility = hidden => {
    h.doc.hidden = hidden;
    h.doc.dispatchEvent(h.event('visibilitychange'));
  };
  assert.equal(h.win.navigator.audioSession.type, 'playback');
  video.pause();
  visibility(true);
  assert.equal(video.paused, false);
  actions.get('pause')();
  visibility(false);
  assert.equal(video.paused, true);
  actions.get('play')();
  assert.equal(video.paused, false);
  controller.pauseVideo();
  // Already queued when the user pressed Pause.
  video.dispatchEvent(h.event('playing'));
  video.dispatchEvent(h.event('pause'));
  visibility(true);
  assert.equal(video.paused, true);
  await controller.cleanup();
  assert.equal(actions.get('play'), null);
  assert.equal(h.win.navigator.audioSession.type, 'auto');
});

test('TV polling pauses when hidden or offline and refreshes on visibility, pageshow and reconnect', async () => {
  const h = harness();
  await h.controller.start;
  const statusCount = () => h.requests.filter((request) => request.url === '/api/v1/tv/status').length;
  assert.equal(statusCount(), 1);
  h.doc.hidden = true;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await h.controller.refreshTVStatus();
  assert.equal(h.controller.tvTimer, null);
  assert.equal(statusCount(), 1);
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(statusCount(), 2);
  h.win.dispatchEvent(h.event('pageshow', { persisted: false }));
  await settle();
  assert.equal(statusCount(), 3);
  h.win.navigator.onLine = false;
  h.win.dispatchEvent(h.event('offline'));
  await h.controller.refreshTVStatus();
  assert.equal(h.controller.tvTimer, null);
  assert.equal(statusCount(), 3);
  h.win.navigator.onLine = true;
  h.win.dispatchEvent(h.event('online'));
  await settle();
  assert.equal(statusCount(), 4);
  h.controller.cleanup();
  h.win.dispatchEvent(h.event('online'));
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(statusCount(), 4);
  assert.equal(h.timers.size, 0);
});

test('failed TV status checks hide a previously available action', async () => {
  const h = harness({ tvStatuses: [{ online: true }, { ok: false }, new Error('offline')] });
  await h.controller.start;
  const button = h.elements.get('send-to-tv-btn');
  assert.equal(button.hidden, false);
  await h.controller.refreshTVStatus();
  assert.equal(button.hidden, true);
  await h.controller.refreshTVStatus();
  assert.equal(button.hidden, true);
  h.controller.cleanup();
});

for (const mode of ['native', 'iframe']) {
  test(`${mode} TV handoff sends the current position, pauses on success and protects TV progress`, async () => {
    const send = deferred();
    const h = harness({ tvStatuses: [{ online: true }], tvSends: [send.promise], resolutions: mode === 'iframe' ? [{ mode: 'iframe', progress: 120 }] : [] });
    await h.controller.start;
    const button = h.elements.get('send-to-tv-btn');
    h.controller.seekTo(321.75);
    const progressCount = () => h.requests.filter((request) => request.url.endsWith('/state')).length;
    const savedBefore = progressCount();
    const sending = h.controller.sendToTV();
    assert.equal(button.disabled, true);
    assert.equal(button['aria-busy'], 'true');
    await settle();
    assert.equal(h.controller.snapshot().playing, true);
    const request = h.requests.find((item) => item.url.endsWith('/tv'));
    assert.equal(request.method, 'POST');
    assert.deepEqual(JSON.parse(request.body), { position: 321.75 });
    await h.controller.sendToTV();
    assert.equal(h.requests.filter((item) => item.url.endsWith('/tv')).length, 1);
    h.controller.seekTo(323.25);
    h.controller.saveProgress();
    assert.equal(progressCount(), savedBefore);
    send.resolve({ ok: true, status: 204 });
    await sending;
    assert.equal(h.controller.snapshot().playing, false);
    assert.equal(h.controller.getSnapshot().notice, 'Sent to TV');
    assert.equal(button.disabled, false);
    assert.equal(button['aria-busy'], 'false');
    h.controller.saveProgress();
    // Seeking while paused must also leave the TV's newer progress alone.
    h.controller.seekTo(400);
    h.controller.saveProgress();
    assert.equal(progressCount(), savedBefore);
    h.controller.cleanup();
    await settle();
    assert.equal(progressCount(), savedBefore);
    assert.equal(h.timers.size, 0);
  });

  test(`${mode} progress resumes if the user plays locally after sending to TV`, async () => {
    const h = harness({ tvStatuses: [{ online: true }], resolutions: mode === 'iframe' ? [{ mode: 'iframe', progress: 120 }] : [] });
    await h.controller.start;
    await h.controller.sendToTV();
    h.controller.seekTo(450);
    h.controller.playVideo();
    h.controller.saveProgress();
    assert.equal(h.requests.some((request) => request.url.endsWith('/state') && JSON.parse(request.body).progressSeconds === 450), true);
    h.controller.cleanup();
  });
}

test('TV handoff waits for older progress writes and captures position when it sends', async () => {
  const progress = deferred();
  const h = harness({ tvStatuses: [{ online: true }], progressResponses: [progress.promise] });
  await h.controller.start;
  h.controller.seekTo(300);
  h.controller.saveProgress();
  const sending = h.controller.sendToTV();
  await settle();
  assert.equal(h.requests.some((request) => request.url.endsWith('/tv')), false);
  h.controller.seekTo(301.5);
  progress.resolve({ ok: true });
  await sending;
  const request = h.requests.find((item) => item.url.endsWith('/tv'));
  assert.deepEqual(JSON.parse(request.body), { position: 301.5 });
  assert.equal(h.controller.snapshot().playing, false);
  h.controller.cleanup();
});

test('TV handoff failure keeps local playback and progress active with a retryable error', async () => {
  const h = harness({ tvStatuses: [{ online: true }, { online: true }], tvSends: [{ ok: false, status: 409, json: async () => ({ error: { code: 'tv_offline', message: 'The connected TV is offline' } }) }] });
  await h.controller.start;
  await h.controller.sendToTV();
  await settle();
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.controller.getSnapshot().notice, 'The connected TV is offline');
  assert.equal(h.controller.getSnapshot().noticeTone, 'error');
  assert.equal(h.elements.get('send-to-tv-btn').disabled, false);
  h.controller.seekTo(500);
  h.controller.saveProgress();
  assert.equal(h.requests.some((request) => request.url.endsWith('/state') && JSON.parse(request.body).progressSeconds === 500), true);
  await h.controller.sendToTV();
  assert.equal(h.controller.snapshot().playing, false);
  assert.equal(h.controller.getSnapshot().notice, 'Sent to TV');
  assert.equal(h.controller.getSnapshot().noticeTone, 'success');
  h.controller.cleanup();
});

test('TV handoff rejects a successful HTTP response from an expired-session login redirect', async () => {
  const h = harness({ tvStatuses: [{ online: true }], tvSends: [{ ok: true, status: 200, redirected: true, json: async () => { throw new SyntaxError('HTML login page'); } }] });
  await h.controller.start;
  await h.controller.sendToTV();
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.controller.tvHandedOff, false);
  assert.equal(h.controller.getSnapshot().notice, 'Could not send video to TV. Try again.');
  h.controller.cleanup();
});

test('navigation aborts TV status and ignores a late response after remount', async () => {
  const status = deferred();
  const h = harness({ tvStatuses: [status.promise, { online: true, screenName: 'New TV' }] });
  await h.controller.start;
  const oldRequest = h.requests.find((request) => request.url === '/api/v1/tv/status');
  const again = h.win.FeedlrPlayer.mount(h.controller.options);
  await again.start;
  assert.equal(oldRequest.signal.aborted, true);
  status.resolve({ online: false });
  await settle();
  assert.equal(h.elements.get('send-to-tv-btn').hidden, false);
  assert.equal(h.elements.get('send-to-tv-btn').title, 'Send to TV (New TV)');
  again.cleanup();
  await settle();
  assert.equal(h.timers.size, 0);
});

test('navigation aborts an in-flight handoff without pausing a newly mounted player', async () => {
  const send = deferred();
  const h = harness({ tvStatuses: [{ online: true }, { online: true }], tvSends: [send.promise] });
  await h.controller.start;
  const sending = h.controller.sendToTV();
  await settle();
  const request = h.requests.find((item) => item.url.endsWith('/tv'));
  const again = h.win.FeedlrPlayer.mount(h.controller.options);
  await again.start;
  assert.equal(request.signal.aborted, true);
  send.resolve({ ok: true, status: 204 });
  await sending;
  assert.equal(again.snapshot().playing, true);
  assert.notEqual(h.controller.getSnapshot().notice, 'Sent to TV');
  assert.equal(h.elements.get('send-to-tv-btn').hidden, false);
  again.cleanup();
  await settle();
  assert.equal(h.timers.size, 0);
});

test('handoff timeout while waiting for progress preserves local playback', async () => {
  const progress = deferred();
  const h = harness({ tvStatuses: [{ online: true }, { online: true }], progressResponses: [progress.promise] });
  await h.controller.start;
  h.controller.saveProgress();
  const sending = h.controller.sendToTV();
  h.timers.get(h.controller.tvSendTimeout).callback();
  await sending;
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.requests.some((request) => request.url.endsWith('/tv')), false);
  assert.equal(h.controller.getSnapshot().notice, 'Could not send video to TV. Try again.');
  progress.resolve({ ok: true });
  h.controller.cleanup();
});

test('successful TV handoff survives a concurrent native renewal with delayed autoplay', async () => {
  const send = deferred();
  const loading = deferred();
  const h = harness({ tvStatuses: [{ online: true }], tvSends: [send.promise], hlsLoads: [Promise.resolve(), loading.promise], nativeAutoplay: true });
  await h.controller.start;
  h.controller.seekTo(300);
  const sending = h.controller.sendToTV();
  await settle();
  const switching = h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  await settle();
  send.resolve({ ok: true, status: 204 });
  await sending;
  loading.resolve();
  await switching;
  assert.equal(h.controller.snapshot().playing, false);
  assert.equal(h.controller.tvHandedOff, true);
  assert.equal(h.controller.adapter.video.autoplay, false);
  h.controller.saveProgress();
  h.controller.cleanup();
  assert.equal(h.requests.some((request) => request.url.endsWith('/state')), false);
});

test('a pending iframe switch preserves the successful TV handoff', async () => {
  const send = deferred();
  const h = harness({ tvStatuses: [{ online: true }], tvSends: [send.promise] });
  await h.controller.start;
  const sending = h.controller.sendToTV();
  await settle();
  const switching = h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  send.resolve({ ok: true, status: 204 });
  await sending;
  await switching;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.snapshot().playing, false);
  assert.equal(h.controller.tvHandedOff, true);
  h.controller.seekTo(600);
  h.controller.saveProgress();
  assert.equal(h.requests.some((request) => request.url.endsWith('/state')), false);
  h.controller.playVideo();
  assert.equal(h.controller.tvHandedOff, false);
  assert.equal(h.controller.snapshot().playing, true);
  h.controller.cleanup();
});

test('a failed handoff lets a pending player switch resume the latest local position', async () => {
  const send = deferred();
  const h = harness({ tvStatuses: [{ online: true }, { online: true }], tvSends: [send.promise] });
  await h.controller.start;
  h.controller.seekTo(400);
  const sending = h.controller.sendToTV();
  await settle();
  const switching = h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  h.controller.seekTo(410);
  send.resolve({ ok: false, json: async () => ({ error: 'TV disconnected' }) });
  await sending;
  await switching;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.controller.getCurrentTime(), 410);
  assert.equal(h.controller.tvHandedOff, false);
  h.controller.cleanup();
});

test('scheduled renewal waits for a TV send and remains available after failure', async () => {
  const send = deferred();
  const h = harness({ tvStatuses: [{ online: true }, { online: true }], tvSends: [send.promise] });
  await h.controller.start;
  const sending = h.controller.sendToTV();
  h.controller.renewAt = 0;
  h.controller.checkRenewal();
  h.controller.checkRenewal();
  assert.equal(h.controller.renewAt, 0);
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 1);
  send.resolve({ ok: false, json: async () => ({ error: 'TV disconnected' }) });
  await sending;
  h.controller.checkRenewal();
  await settle();
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 2);
  assert.equal(h.controller.snapshot().playing, true);
  h.controller.cleanup();
});

test('initial resolution uses fresh database progress; switch preserves full state and native quality', async () => {
  const h = harness();
  await h.controller.start;
  assert.equal(h.controller.getCurrentTime(), 120);
  const video = h.controller.adapter.video;
  video.currentTime = 321.75; video.volume = 0.35; video.muted = true; video.playbackRate = 1.5; video.pause();
  h.controller.quality = '720';
  await h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  assert.deepEqual(JSON.parse(JSON.stringify(h.controller.snapshot())), { position: 321.75, playing: false, volume: 35, muted: true, rate: 1.5 });
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'manual_switch');
  assert.equal(h.controller.getCurrentTime(), 321.75);
  assert.equal(h.controller.adapter.video.paused, true);
  assert.equal(h.controller.adapter.player.loadLevel, 0);
  assert.deepEqual(h.order, ['create', 'destroy', 'create']);
  assert.equal(h.requests.some((request) => request.url.endsWith('/state') && JSON.parse(request.body).progressSeconds === 0), false);
  h.controller.cleanup();
  await settle();
  assert.equal(h.timers.size, 0);
});

test('guests skip resolution and native scripts', async () => {
  const h = harness({ authenticated: false });
  await h.controller.start;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.requests.length, 0);
  assert.equal(h.players.length, 0);
  h.controller.cleanup();
});

test('settings fallback preserves state for this page; remount retries native despite legacy preferences', async () => {
  const signed = harness({ legacyIframeChoice: true });
  await signed.controller.start;
  assert.equal(signed.controller.mode, 'native');
  const video = signed.controller.adapter.video;
  video.currentTime = 321.75; video.volume = 0.35; video.muted = true; video.playbackRate = 1.5; video.pause();
  const controls = signed.players[0].controls;
  await signed.controller.switchPlayer('iframe', signed.controller.snapshot(), 'manual_switch');
  assert.equal(controls.destroyed, true);
  assert.equal(controls.signal.aborted, true);
  assert.equal(signed.controller.mode, 'iframe');
  assert.deepEqual(JSON.parse(JSON.stringify(signed.controller.snapshot())), { position: 321.75, playing: false, volume: 35, muted: true, rate: 1.5 });
  signed.controller.tick();
  signed.controller.checkRenewal();
  assert.equal(signed.controller.mode, 'iframe');
  const again = signed.win.FeedlrPlayer.mount(signed.controller.options);
  await again.start;
  assert.equal(again.mode, 'native');
  again.cleanup();
});

test('server-side failure stays on iframe until a fresh mount checks native again', async () => {
  const h = harness({ resolutions: [{ mode: 'iframe', reason: 'health_failed', progress: 456 }] });
  await h.controller.start;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 456);
  h.controller.tick();
  h.controller.checkRenewal();
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 1);
  const again = h.win.FeedlrPlayer.mount(h.controller.options);
  await again.start;
  assert.equal(again.mode, 'native');
  assert.deepEqual(h.requests.filter((request) => request.url.endsWith('/playback')).map((request) => JSON.parse(request.body).mode), ['native', 'native']);
  again.cleanup();
});

test('mobile uses device volume across switches', async () => {
  const h = harness({ mobile: true, savedVolume: '25' });
  await h.controller.start;
  assert.equal(h.controller.adapter.video.volume, 1);
  h.controller.setVolume(15);
  assert.equal(h.controller.getVolume(), 100);
  await h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  assert.equal(h.controller.mode, 'iframe');
  h.controller.setVolume(10);
  assert.equal(h.controller.getVolume(), 100);
  h.controller.saveVolume();
  assert.equal(h.win.localStorage.getItem('player-volume'), '25');
  h.controller.cleanup();
});

test('desktop retains its saved volume', async () => {
  const h = harness({ savedVolume: '25' });
  await h.controller.start;
  assert.equal(h.controller.getVolume(), 25);
  h.controller.setVolume(15);
  assert.equal(h.controller.getVolume(), 15);
  h.controller.cleanup();
});

test('expired media retries resolution once, preserves position, then falls back', async () => {
  const h = harness();
  await h.controller.start;
  h.controller.adapter.video.currentTime = 567;
  h.controller.adapter.video.pause();
  await h.controller.nativeError({ type: 'networkError', response: { code: 403 } });
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.getCurrentTime(), 567);
  await h.controller.nativeError({ type: 'networkError', response: { code: 403 } });
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 567);
  assert.equal(h.controller.snapshot().playing, false);
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback') && JSON.parse(request.body).mode === 'native').length, 2);
  h.controller.cleanup();
});

test('renewal rejects unchanged expired responses and does not restore older database progress', async () => {
  const h = harness();
  await h.controller.start;
  h.controller.adapter.video.currentTime = 750;
  h.controller.resolve = async () => ({ ...h.fresh(1), expiresAt: new Date(Date.now() - 1).toISOString() });
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 750);
  h.controller.cleanup();
});

test('autoplay rejection suspends deadlines and keeps manual native playback available', async () => {
  const h = harness({ blocked: true });
  await h.controller.start;
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.blocked, true);
  assert.equal(h.controller.snapshot().playing, false);
  for (let i = 0; i < 100; i++) h.controller.tick();
  assert.equal(h.controller.watchdog.startup, 0);
  assert.equal(h.controller.mode, 'native');
  h.controller.cleanup();
});

test('a background media interruption waits for visibility and recovers native with its current state', async () => {
  const h = harness({ mobile: true });
  await h.controller.start;
  const video = h.controller.adapter.video;
  video.currentTime = 321.75; video.muted = true; video.playbackRate = 1.5;
  h.doc.hidden = true;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  video.pause();
  video.error = { code: 1 }; // Interrupted media fetch, including app suspension.
  video.dispatchEvent(h.event('error'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 1);
  assert.ok(h.controller.pendingNativeError);
  assert.equal(h.requests.some((request) => request.url.endsWith('/playback/events') && JSON.parse(request.body).event === 'fallback'), false);
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 2);
  assert.equal(h.controller.ready, true);
  assert.deepEqual(JSON.parse(JSON.stringify(h.controller.snapshot())), { position: 321.75, playing: false, volume: 100, muted: true, rate: 1.5 });
  h.controller.cleanup();
});

test('an offline native error waits for both foreground visibility and connectivity', async () => {
  const h = harness();
  await h.controller.start;
  h.win.navigator.onLine = false;
  h.doc.hidden = true;
  h.players[0].trigger(h.win.Hls.Events.ERROR, { fatal: true, type: 'networkError', details: 'fragLoadError' });
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 1);
  h.win.navigator.onLine = true;
  h.win.dispatchEvent(h.event('online'));
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 2);
  assert.equal(h.controller.pendingNativeError, null);
  h.controller.cleanup();
});

test('a native load interrupted in the background recovers even before the adapter was ready', async () => {
  const load = deferred();
  const h = harness({ hlsLoads: [load.promise] });
  await settle();
  assert.equal(h.players.length, 1);
  h.doc.hidden = true;
  load.reject(new Error('interrupted load'));
  await h.controller.start;
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.ready, false);
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.switching, false);
  assert.equal(h.controller.getCurrentTime(), 120);
  assert.equal(h.players.length, 2);
  h.controller.cleanup();
});

test('an interrupted renewal resolution waits for foreground recovery instead of selecting iframe', async () => {
  const resolution = deferred();
  const h = harness();
  await h.controller.start;
  h.controller.adapter.video.currentTime = 654;
  h.controller.resolve = () => resolution.promise;
  const switching = h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  await settle();
  h.doc.hidden = true;
  resolution.reject(new Error('network interrupted'));
  await switching;
  assert.equal(h.controller.mode, 'native');
  assert.ok(h.controller.pendingNativeError);
  h.controller.resolve = async () => h.fresh(1);
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.getCurrentTime(), 654);
  h.controller.cleanup();
});

for (const reason of ['busy', 'resolution_timeout', 'health_unavailable']) {
  test(`a background renewal receiving ${reason} retries native on return`, async () => {
    const resolution = deferred();
    const h = harness();
    await h.controller.start;
    h.controller.adapter.video.currentTime = 654;
    h.controller.resolve = () => resolution.promise;
    const switching = h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
    await settle();
    h.doc.hidden = true;
    resolution.resolve({ mode: 'iframe', reason, progress: 1 });
    await switching;
    assert.equal(h.controller.mode, 'native');
    assert.ok(h.controller.pendingNativeError);
    h.controller.resolve = async () => h.fresh(1);
    h.doc.hidden = false;
    h.doc.dispatchEvent(h.event('visibilitychange'));
    await settle();
    assert.equal(h.controller.mode, 'native');
    assert.equal(h.controller.ready, true);
    assert.equal(h.controller.getCurrentTime(), 654);
    assert.equal(h.players.length, 2);
    h.controller.cleanup();
  });
}

test('persistent temporary server failures retry once and then settle on iframe', async () => {
  const h = harness({ resolutions: [{ mode: 'iframe', reason: 'resolution_timeout', progress: 456 }, { mode: 'iframe', reason: 'resolution_timeout', progress: 1 }] });
  await h.controller.start;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 456);
  assert.equal(h.players.length, 0);
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback') && JSON.parse(request.body).mode === 'native').length, 2);
  h.controller.cleanup();
});

test('a foreground native error retries once before falling back and preserves a paused snapshot', async () => {
  const h = harness();
  await h.controller.start;
  const video = h.controller.adapter.video;
  video.currentTime = 444; video.volume = 0.35; video.muted = true; video.playbackRate = 1.5; video.pause();
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 2);
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  assert.equal(h.controller.mode, 'iframe');
  assert.deepEqual(JSON.parse(JSON.stringify(h.controller.snapshot())), { position: 444, playing: false, volume: 35, muted: true, rate: 1.5 });
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback') && JSON.parse(request.body).mode === 'native').length, 2);
  h.controller.cleanup();
});

for (const success of [true, false]) {
  test(`duplicate native errors during a ${success ? 'successful' : 'failed'} TV handoff share one recovery`, async () => {
    const send = deferred();
    const h = harness({ tvStatuses: [{ online: true }], tvSends: [send.promise] });
    await h.controller.start;
    h.controller.adapter.video.currentTime = 500;
    const sending = h.controller.sendToTV();
    await settle();
    const video = h.controller.adapter.video;
    video.error = { code: 2 };
    video.dispatchEvent(h.event('error'));
    h.players[0].trigger(h.win.Hls.Events.ERROR, { fatal: true, type: 'mediaError', details: 'bufferAppendError' });
    assert.equal(h.players.length, 1);
    assert.equal(h.controller.handlingError, true);
    assert.equal(h.requests.some((request) => request.url.endsWith('/playback/events') && JSON.parse(request.body).event === 'fallback'), false);
    send.resolve(success ? { status: 204 } : { status: 503, json: async () => ({ error: 'TV disconnected' }) });
    await sending;
    await settle();
    assert.equal(h.controller.mode, 'native');
    assert.equal(h.controller.ready, true);
    assert.equal(h.controller.handlingError, false);
    assert.equal(h.players.length, 2);
    assert.equal(h.controller.getCurrentTime(), 500);
    assert.equal(h.controller.snapshot().playing, !success);
    h.controller.cleanup();
  });
}

test('persistent native load failures exhaust recovery without a retry loop', async () => {
  const h = harness({ hlsLoadError: new Error('load failed') });
  await h.controller.start;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.switching, false);
  assert.equal(h.players.length, 2);
  assert.equal(h.controller.getCurrentTime(), 120);
  h.controller.cleanup();
});

test('sustained advancing playback re-arms native and expiry recovery for independent interruptions', async () => {
  const h = harness();
  await h.controller.start;
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  await h.controller.nativeError({ type: 'networkError', response: { code: 403 } });
  assert.equal(h.controller.nativeRetryUsed, true);
  assert.equal(h.controller.expiryRetryUsed, true);
  const video = h.controller.adapter.video;
  for (let i = 0; i < 6; i++) {
    video.currentTime += 1;
    h.controller.lastTick = performance.now() - 1000;
    h.controller.tick();
  }
  assert.equal(h.controller.nativeRetryUsed, false);
  assert.equal(h.controller.expiryRetryUsed, false);
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  await h.controller.nativeError({ type: 'networkError', response: { code: 403 } });
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 5);
  h.controller.cleanup();
});

test('pauses and seeking cannot re-arm recovery without sustained playback', async () => {
  const h = harness();
  await h.controller.start;
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  const video = h.controller.adapter.video;
  const tick = (advance) => {
    video.currentTime += advance;
    h.controller.lastTick = performance.now() - 1000;
    h.controller.tick();
  };
  for (let i = 0; i < 4; i++) tick(1);
  assert.equal(h.controller.recoveryProgress, 3);
  video.pause();
  tick(0);
  assert.equal(h.controller.recoveryProgress, 0);
  await h.controller.adapter.play();
  for (let i = 0; i < 2; i++) tick(1);
  assert.equal(h.controller.nativeRetryUsed, true);
  video.seeking = true;
  for (let i = 0; i < 6; i++) tick(1);
  assert.equal(h.controller.nativeRetryUsed, true);
  video.seeking = false;
  for (let i = 0; i < 6; i++) tick(100);
  assert.equal(h.controller.nativeRetryUsed, true);
  for (let i = 0; i < 5; i++) tick(1);
  assert.equal(h.controller.nativeRetryUsed, false);
  h.controller.cleanup();
});

test('foreground recovery gets a fresh watchdog deadline and a stalled retry remains bounded', async () => {
  const h = harness();
  await h.controller.start;
  h.controller.watchdog.firstFrame = true;
  h.controller.watchdog.stall = 14;
  h.controller.watchdog.position = h.controller.getCurrentTime();
  h.doc.hidden = true;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  h.controller.tick();
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  assert.equal(h.controller.watchdog.stall, 0);
  assert.equal(h.controller.watchdog.firstFrame, true);
  for (let i = 0; i < 15; i++) {
    h.controller.lastTick = performance.now() - 1000;
    h.controller.tick();
  }
  await settle();
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 2);
  for (let i = 0; i < 15; i++) {
    h.controller.lastTick = performance.now() - 1000;
    h.controller.tick();
  }
  await settle();
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.players.length, 2);
  h.controller.cleanup();
});

for (const name of ['Error', 'NotAllowedError', 'AbortError']) {
  test(`a stale native play rejection (${name}) cannot affect a replacement player`, async () => {
    const h = harness();
    await h.controller.start;
    const play = deferred();
    h.controller.adapter.video.play = () => play.promise;
    const playing = h.controller.adapter.play();
    await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
    const replacement = h.controller.adapter;
    const error = new Error('old play failed');
    error.name = name;
    play.reject(error);
    await playing;
    assert.equal(h.controller.mode, 'native');
    assert.equal(h.controller.adapter, replacement);
    assert.equal(h.controller.blocked, false);
    assert.equal(h.controller.snapshot().playing, true);
    assert.equal(h.players.length, 2);
    h.controller.cleanup();
  });
}

test('an explicit player switch clears deferred recovery and visibility cannot override the selection', async () => {
  const h = harness();
  await h.controller.start;
  h.doc.hidden = true;
  await h.controller.nativeError({ type: 'mediaError', fatal: true });
  await h.controller.switchPlayer('iframe', h.controller.snapshot(), 'manual_switch');
  h.doc.hidden = false;
  h.doc.dispatchEvent(h.event('visibilitychange'));
  await settle();
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.players.length, 1);
  assert.equal(h.controller.pendingNativeError, null);
  h.controller.cleanup();
});

test('history restoration resolves again while retaining the current paused position', async () => {
  const h = harness({ externalUI: true });
  await h.controller.start;
  h.controller.adapter.video.currentTime = 892;
  h.controller.adapter.video.pause();
  h.win.dispatchEvent(h.event('pagehide', { persisted: true }));
  h.win.dispatchEvent(h.event('pageshow', { persisted: true }));
  await settle();
  assert.equal(h.controller.getCurrentTime(), 892);
  assert.equal(h.controller.snapshot().playing, false);
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 2);
  h.controller.cleanup();
});

test('cached document restoration resumes an external video view without reviving a disposed mount', async () => {
  const h = harness({ externalUI: true });
  await h.controller.start;
  h.controller.seekTo(325.5);
  const previous = h.controller.adapter.video;
  h.win.dispatchEvent(h.event('pagehide', { persisted: true }));
  assert.equal(previous.paused, true);
  assert.equal(h.controller.disposed, false);
  h.win.dispatchEvent(h.event('pageshow', { persisted: true }));
  await settle();
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.controller.getCurrentTime(), 325.5);
  assert.equal(h.players.length, 2);
  await h.controller.cleanup();
  h.win.dispatchEvent(h.event('pageshow', { persisted: true }));
  await settle();
  assert.equal(h.players.length, 2);
  assert.equal(h.timers.size, 0);
});

test('a video load completing after pagehide cannot autoplay into a cached document', async () => {
  const loading = deferred();
  const h = harness({ externalUI: true, hlsLoads: [loading.promise] });
  await settle();
  const video = h.controller.adapter.video;
  assert.equal(h.controller.ready, false);
  h.win.dispatchEvent(h.event('pagehide', { persisted: true }));
  loading.resolve();
  await h.controller.start;
  assert.equal(video.paused, true);
  assert.equal(video.autoplay, false);
  assert.equal(h.controller.ready, false);
  h.win.dispatchEvent(h.event('pageshow', { persisted: true }));
  await settle();
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.snapshot().playing, true);
  assert.equal(h.players.length, 2);
  await h.controller.cleanup();
});

test('failed JSON progress writes remain retryable and preserve omitted visibility', async () => {
  const h = harness({ externalUI: true, progressResponses: [{ ok: false, status: 503 }] });
  await h.controller.start;
  h.controller.seekTo(234.9);
  h.controller.saveProgress();
  await settle();
  h.controller.saveProgress();
  await settle();
  const writes = h.requests.filter((request) => request.url === '/api/v1/media/one/state');
  assert.equal(writes.length, 2);
  for (const request of writes) {
    assert.equal(request.method, 'PATCH');
    assert.equal(request.credentials, 'same-origin');
    assert.equal(request.headers['Content-Type'], 'application/json');
    assert.deepEqual(JSON.parse(request.body), { progressSeconds: 234, volume: 50 });
  }
  await h.controller.cleanup();
});

test('an unsupported media element source falls back without a retry loop', async () => {
  const h = harness();
  await h.controller.start;
  const video = h.controller.adapter.video;
  video.error = { code: 4 };
  video.dispatchEvent(h.event('error'));
  await settle();
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.getCurrentTime(), 120);
  assert.equal(h.players.length, 1);
  h.controller.cleanup();
});

test('asynchronous setters cannot replace restored state with transient default values', () => {
  const target = { position: 424, playing: false, volume: 40, muted: true, rate: 1.5 };
  const pending = { ...target };
  const transient = { position: 0, playing: true, volume: 100, muted: false, rate: 0 };
  assert.deepEqual(restoredState(transient, pending), target);
  assert.deepEqual(restoredState({ ...target }, pending), target);
  assert.deepEqual(pending, {});
  // Once acknowledged, normal user controls can change any value, including zero.
  assert.deepEqual(restoredState({ ...target, position: 0, volume: 0 }, pending), { ...target, position: 0, volume: 0 });
});

test('progress reports volume and suppresses teardown zeroes even during fallback', async () => {
  const h = harness();
  await h.controller.start;
  h.controller.setVolume(25);
  h.controller.seekTo(300);
  h.controller.saveProgress();
  assert.equal(h.requests.some((request) => request.url.endsWith('/state') && JSON.parse(request.body).progressSeconds === 300 && JSON.parse(request.body).volume === 25), true);
  await h.controller.fallback('playback_stall');
  h.controller.cleanup();
  assert.equal(h.requests.some((request) => request.url.endsWith('/state') && JSON.parse(request.body).progressSeconds === 0), false);
});

test('hidden, offline, and paused native players do not proactively renew', async () => {
  const h = harness();
  await h.controller.start;
  h.controller.renewAt = 0;
  h.doc.hidden = true;
  h.controller.checkRenewal();
  h.doc.hidden = false;
  h.win.navigator.onLine = false;
  h.controller.checkRenewal();
  h.win.navigator.onLine = true;
  h.controller.pauseVideo();
  h.controller.checkRenewal();
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 1);
  h.controller.playVideo();
  await settle();
  assert.equal(h.requests.filter((request) => request.url.endsWith('/playback')).length, 2);
  h.controller.cleanup();
});

test('iframe autoplay policy updates the pending restored play state', async () => {
  const h = harness({ blocked: 'iframe', authenticated: false });
  await h.controller.start;
  assert.equal(h.controller.mode, 'iframe');
  assert.equal(h.controller.snapshot().playing, false);
  h.controller.cleanup();
});

test('native UI pause overrides an unacknowledged requested play state', async () => {
  const h = harness();
  await h.controller.start;
  const video = h.controller.adapter.video;
  video.dispatchEvent(h.event('play'));
  video.paused = true;
  video.dispatchEvent(h.event('pause'));
  assert.equal(h.controller.snapshot().playing, false);
  video.paused = false;
  video.dispatchEvent(h.event('play'));
  assert.equal(h.controller.snapshot().playing, true);
  h.controller.cleanup();
});


test('saved quality selects the highest available below the ceiling', () => {
  const player = { levels: [
    { height: 360, bitrate: 100 }, { height: 720, bitrate: 200 }, { height: 2160, bitrate: 500 },
  ] };
  for (const [quality, height] of [['1080', 720], ['2160', 2160], ['144', 360]]) {
    applyQuality(player, quality);
    assert.equal(player.levels[player.nextLevel].height, height);
  }
});

test('manual and automatic quality choices update the current HLS session and saved preference', async () => {
  const h = harness();
  await h.controller.start;
  const player = h.players[0];
  for (const [quality, level] of [['1080', 1], ['720', 0], ['auto', -1]]) {
    await h.controller.selectQuality(quality);
    assert.equal(quality === 'auto' ? player.loadLevel : player.nextLevel, level);
    assert.equal(h.win.localStorage.getItem('feedlr-player-quality'), quality);
  }
  assert.equal(h.players.length, 1);
  h.controller.cleanup();
});

test('quality preference survives lower-resolution videos and remounts', async () => {
  const h = harness();
  await h.controller.start;
  h.win.localStorage.setItem('feedlr-player-quality', '2160');
  const again = h.win.FeedlrPlayer.mount(h.controller.options);
  await again.start;
  assert.equal(again.quality, '2160');
  assert.equal(again.adapter.player.loadLevel, 1);
  assert.equal(h.win.localStorage.getItem('feedlr-player-quality'), '2160');
  again.cleanup();
});

test('resolution labels and new-page sound defaults', () => {
  assert.equal(qualityLabel(720), '720p');
  assert.equal(qualityLabel(1080), '1080p');
  assert.equal(qualityLabel(1440), '2K');
  assert.equal(qualityLabel(2160), '4K');
  assert.equal(qualityLabel(4320), '8K');
  assert.equal(initialVolume(null, 0), 100);
  assert.equal(initialVolume('0', 0), 100);
  assert.equal(initialVolume('35', 0), 35);
});

test('native video requests autoplay with a single controls implementation', async () => {
  const h = harness();
  await h.controller.start;
  const player = h.players[0];
  assert.equal(player.url, h.fresh().manifestUrl);
  assert.equal(player.controls.video, h.controller.adapter.video);
  assert.equal(player.controls.box.contains(player.video), true);
  assert.equal(player.autoplayAtLoad, false, 'do not race track choice and the initial seek');
  assert.equal(player.video.paused, false, 'the controller starts playback once ready');
  assert.equal(h.controller.adapter.video.controls, false);
  assert.equal(h.controller.adapter.video.muted, false);
  h.controller.cleanup();
});


test('portrait and ultrawide quality names and ceilings use displayed resolution', () => {
  assert.equal(qualityLabel(qualityHeight({width:1080,height:1920})), '1080p');
  assert.equal(qualityLabel(qualityHeight({width:3840,height:1600})), '4K');
  const player = { levels: [
    {width:1080,height:1920,bitrate:300}, {width:720,height:1280,bitrate:200},
  ] };
  applyQuality(player, '720');
  assert.equal(player.levels[player.nextLevel].width, 720);
});

test('loading the video runtime waits for an explicit mount', async () => {
  const h = harness({ autoMount: false, externalUI: true });
  assert.equal(h.win.feedlr_player, undefined);
  assert.equal(h.requests.length, 0);
  assert.equal(h.timers.size, 0);
  const controller = h.win.FeedlrPlayer.mount(h.options);
  await controller.start;
  assert.equal(controller.root, h.options.root);
  assert.equal(controller.ready, true);
  assert.equal(h.players.length, 1);
  await controller.cleanup();
});

test('leaving the document flushes progress and releases an external video view', async () => {
  const h = harness({ externalUI: true });
  await h.controller.start;
  h.controller.seekTo(195.75);
  const video = h.controller.adapter.video;
  h.win.dispatchEvent(h.event('pagehide', { persisted: false }));
  await settle();
  assert.equal(h.controller.disposed, true);
  assert.equal(h.win.feedlr_player, undefined);
  assert.equal(h.timers.size, 0);
  assert.equal(video.paused, true);
  const progress = h.requests.find((request) => request.url.endsWith('/state'));
  assert.equal(progress.url, '/api/v1/media/one/state');
  assert.equal(progress.method, 'PATCH');
  assert.equal(progress.keepalive, true);
  assert.deepEqual(JSON.parse(progress.body), { progressSeconds: 195, volume: 50 });
  const remounted = h.win.FeedlrPlayer.mount(h.options);
  await remounted.start;
  assert.equal(remounted.ready, true);
  assert.equal(h.players.length, 2);
  await remounted.cleanup();
  assert.equal(h.timers.size, 0);
});


test('audio-only switches resolve audio manifests and preserve paused playback state', async () => {
  const h = harness();
  await h.controller.start;
  const video = h.controller.adapter.video;
  video.currentTime = 321.5; video.volume = 0.35; video.muted = true; video.playbackRate = 1.5; video.pause();
  const before = JSON.parse(JSON.stringify(h.controller.snapshot()));
  await h.controller.selectQuality('audio');
  assert.equal(h.controller.audioOnly, true);
  assert.equal(h.controller.adapter.player.levels.some(track => track.height), false);
  assert.equal(h.controller.adapter.waveform.dataset.playing, 'false');
  assert.deepEqual(JSON.parse(JSON.stringify(h.controller.snapshot())), before);
  assert.equal(h.win.localStorage.getItem('feedlr-player-quality'), 'audio');
  const requests = h.requests.filter(request => request.url.endsWith('/playback'));
  assert.equal(JSON.parse(requests.at(-1).body).audioOnly, true);
  await h.controller.selectQuality('720');
  assert.equal(h.controller.audioOnly, false);
  assert.equal(h.controller.adapter.player.loadLevel, 0);
  assert.deepEqual(JSON.parse(JSON.stringify(h.controller.snapshot())), before);
  h.controller.cleanup();
});

test('audio-only persists on reload and renews as audio', async () => {
  const h = harness();
  await h.controller.start;
  await h.controller.selectQuality('audio');
  const again = h.win.FeedlrPlayer.mount(h.controller.options);
  await again.start;
  assert.equal(again.quality, 'audio');
  assert.equal(again.audioOnly, true);
  again.pauseVideo();
  assert.equal(again.adapter.waveform.dataset.playing, 'false');
  await again.switchPlayer('native', again.snapshot(), 'renewal');
  assert.equal(again.audioOnly, true);
  const request = h.requests.filter(item => item.url.endsWith('/playback')).at(-1);
  assert.equal(JSON.parse(request.body).audioOnly, true);
  again.cleanup();
});

test('HLS prefers original audio; explicit audio survives reordered tracks and audio-only switches', async () => {
  const audioTracks = [
    { name: 'English dub', lang: 'en', default: true },
    { name: 'Japanese original', lang: 'ja', default: false },
    { name: 'English description', lang: 'en', default: false },
  ];
  const h = harness({ audioTracks });
  await h.controller.start;
  const selected = () => {
    const player = h.players.at(-1);
    return player.audioTracks[player.audioAtStart].name;
  };
  assert.equal(selected(), 'Japanese original');
  assert.equal(h.controller.audioPreference, null);
  h.controller.selectAudio(h.players[0].audioTracks[0]);
  assert.equal(h.players[0].audioTrack, 0);
  audioTracks.reverse();
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  assert.equal(selected(), 'English dub');
  await h.controller.selectQuality('audio');
  const request = () => JSON.parse(h.requests.filter(r => r.url.endsWith('/playback')).at(-1).body);
  assert.equal(request().audioName, 'English dub');
  assert.equal(h.players.at(-1).audioTracks.length, 0);
  await h.controller.selectAudio(audioTracks[0]);
  assert.equal(request().audioName, 'English description');
  assert.equal(request().audioOnly, true);
  await h.controller.selectQuality('720');
  assert.equal(selected(), 'English description');
  const again = h.win.FeedlrPlayer.mount({ ...h.controller.options, video: 'two' });
  await again.start;
  assert.equal(selected(), 'Japanese original');
  again.cleanup();
});

test('a missing saved audio track leaves the new manifest default selected', async () => {
  const audioTracks = [{ name: 'Dub', lang: 'en' }, { name: 'Source', lang: 'en', default: true }];
  const h = harness({ audioTracks });
  await h.controller.start;
  h.controller.audioPreference = { name: 'Dub', lang: 'en' };
  h.players[0].audioTrack = 0;
  audioTracks[0] = { name: 'Dub', lang: 'fr' };
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  assert.equal(h.players[1].audioAtStart, 1);
  assert.equal(h.players[1].audioTracks[1].name, 'Source');
  h.controller.cleanup();
});


test('chapter metadata reaches controls alongside sponsors without delaying playback', async () => {
  const metadata = deferred();
  const segments = [{ start: 20.5, end: 43, category: 'sponsor' }];
  const h = harness({ chapterResponses: [metadata.promise], segments });
  await h.controller.start;
  assert.equal(h.controller.ready, true);
  const controls = h.players[0].controls;
  assert.equal(controls.chapters?.length ?? 0, 0);
  const chapters = [{ start: 0, end: 30, title: 'Setup' }, { start: 30, end: 5000, title: 'Build' }];
  metadata.resolve({ chapters });
  await settle();
  assert.deepEqual(controls.chapters, chapters);
  assert.deepEqual(controls.segments, segments);
  h.controller.cleanup();
});

test('a late chapter response installs only on the current adapter and renewals reuse its metadata', async () => {
  const metadata = deferred();
  const h = harness({ chapterResponses: [metadata.promise] });
  await h.controller.start;
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  metadata.resolve({ chapters: [{ start: 0, end: 5000, title: 'Chapter' }] });
  await settle();
  assert.equal(h.players[0].controls.chapters?.length ?? 0, 0);
  assert.equal(h.players[1].controls.chapters[0].title, 'Chapter');
  await h.controller.switchPlayer('native', h.controller.snapshot(), 'renewal');
  await settle();
  assert.equal(h.players[2].controls.chapters[0].title, 'Chapter');
  assert.equal(h.requests.filter(request => request.url.endsWith('/chapters')).length, 1);
  h.controller.cleanup();
});

test('chapter fetch failure keeps sponsor markers and playback available', async () => {
  const h = harness({ chapterResponses: [new Error('unavailable')], segments: [{start: 20.5, end: 30.75, category: 'sponsor'}, {start: 28, end: 40.25, category: 'selfpromo'}] });
  await h.controller.start;
  await settle();
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.mode, 'native');
  assert.deepEqual(h.players[0].controls.segments, h.options.segments);
  h.controller.adapter.video.currentTime = 29;
  h.controller.tick();
  assert.equal(h.controller.adapter.video.currentTime, 40.25);
  h.controller.cleanup();
});

test('navigation aborts chapter metadata and ignores a late result', async () => {
  const metadata = deferred();
  const h = harness({ chapterResponses: [metadata.promise] });
  await h.controller.start;
  const request = h.requests.find(request => request.url.endsWith('/chapters'));
  h.controller.cleanup();
  assert.equal(request.signal.aborted, true);
  metadata.resolve({ chapters: [{start: 0, end: 5000, title: 'Obsolete'}] });
  await settle();
  assert.equal(h.players[0].controls.chapters?.length ?? 0, 0);
  assert.equal(h.controller.chapters.length, 0);
});

test('native initialization waits for the pinned style, HLS runtime and controls', async () => {
  const assetURLs = { playerStyle: '/assets/pinned.css', hlsScript: '/assets/hls-1.6.16.js', controlsScript: '/assets/controls-pinned.js' };
  const h = harness({ autoMount: false, styleLoads: ['pending'], assetURLs });
  const { Hls, FeedlrControls } = h.win;
  delete h.win.Hls;
  delete h.win.FeedlrControls;
  const controller = h.win.FeedlrPlayer.mount(h.options);
  await settle();
  const styles = h.doc.head.children.filter(element => element.tagName === 'link');
  assert.deepEqual(styles.map(element => element.href), [assetURLs.playerStyle]);
  const scripts = h.doc.head.children.filter(element => element.tagName === 'script');
  assert.deepEqual(scripts.map(element => element.src).sort(), [assetURLs.hlsScript, assetURLs.controlsScript].sort());
  assert.equal(h.players.length, 0);
  h.win.Hls = Hls;
  scripts.find(element => element.src === assetURLs.hlsScript).onload();
  await settle();
  assert.equal(h.players.length, 0);
  h.win.FeedlrControls = FeedlrControls;
  scripts.find(element => element.src === assetURLs.controlsScript).onload();
  await settle();
  assert.equal(h.players.length, 0);
  styles[0].onload();
  await controller.start;
  assert.equal(controller.ready, true);
  assert.equal(h.players.length, 1);
  assert.equal(h.players[0].controls.controller, controller);
  controller.cleanup();
});

test('failed native styles are removed and requested again before native retry succeeds', async () => {
  const h = harness({ styleLoads: ['error'] });
  await h.controller.start;
  const styles = h.doc.head.children.filter(element => element.tagName === 'link');
  const playerStyles = styles.filter(element => element.href === '/assets/css/player.css');
  assert.equal(playerStyles.length, 2);
  assert.equal(playerStyles[0].removed, true);
  assert.equal(playerStyles[0].onload, null);
  assert.equal(h.controller.ready, true);
  assert.equal(h.controller.mode, 'native');
  assert.equal(h.players.length, 1);
  h.controller.cleanup();
});

test('timed-out native styles discard their cached promise and recover on retry', async () => {
  const h = harness({ styleLoads: ['pending'] });
  await settle();
  const first = h.doc.head.children.find(element => element.tagName === 'link');
  assert.equal(h.players.length, 0);
  const timeout = [...h.timers].find(([id, timer]) => id !== h.controller.progressTimer && timer.ms === 10000)?.[1];
  assert.ok(timeout);
  timeout.callback();
  await h.controller.start;
  assert.equal(first.removed, true);
  assert.equal(first.onerror, null);
  assert.equal(h.doc.head.children.filter(element => element.href === first.href).length, 2);
  assert.equal(h.controller.ready, true);
  h.controller.cleanup();
});

test('cleanup while native styles are loading prevents a late player mount', async () => {
  const h = harness({ styleLoads: ['pending'] });
  await settle();
  await h.controller.cleanup();
  for (const style of h.doc.head.children.filter(element => element.tagName === 'link')) style.onload();
  await h.controller.start;
  assert.equal(h.players.length, 0);
  assert.equal(h.controller.disposed, true);
});
