const test = require('node:test');
const assert = require('node:assert/strict');
const { setImmediate: settle } = require('node:timers/promises');
const { readFileSync } = require('node:fs');
const { Script } = require('node:vm');

const script = new Script(readFileSync(require.resolve('./feedlr-podcast-player.js'), 'utf8'));
const sponsor = { category: 'sponsor', start_ms: 10000, end_ms: 20000, skippable: true };
const later = { ...sponsor, start_ms: 30000, end_ms: 40000 };
const idle = { enabled: true, status: 'idle', segments: [] };
const disabled = { ...idle, enabled: false, status: 'disabled' };
const scanning = { ...idle, status: 'running', phase: 'scanning', transcript_ready: false };
const ready = {
  enabled: true, status: 'ready', source: 'generated', duration_ms: 600000,
  transcript_ready: true, segments: [sponsor],
};

test.beforeEach(t => t.mock.timers.enable({ apis: ['Date', 'setTimeout', 'setInterval'] }));

// The app mounts the audio engine headlessly. React owns the buttons and segment list.
function harness({ responses = [], initialSegments = idle, media = {}, storageBlocked, ...options } = {}) {
  const requests = [];
  const fetch = async (url, init) => {
    requests.push({ url, ...init });
    if (url.endsWith('/state')) return { ok: true };
    const next = responses.length ? await responses.shift() : scanning;
    if (next instanceof Error) throw next;
    return next.ok === undefined ? { ok: true, json: async () => next } : next;
  };
  const values = new Map();
  const window = Object.assign(new EventTarget(), {
    setTimeout, clearTimeout, setInterval, clearInterval,
    localStorage: { getItem: key => values.get(key) ?? null, setItem: (key, value) => values.set(key, value) },
  });
  if (storageBlocked) Object.defineProperty(window, 'localStorage', { get() { throw new Error('Denied'); } });
  class Element extends EventTarget {
    closest(selectors) { return selectors.split(/,\s*/).includes(this.tagName) ? this : null; }
  }
  const document = Object.assign(new EventTarget(), { querySelectorAll: () => [audio] });
  const emit = type => audio.dispatchEvent(new Event(type));
  const audio = Object.assign(new EventTarget(), {
    duration: 600, currentTime: 0, readyState: 0, paused: true, volume: 1, playbackRate: 1,
    plays: 0, load() {}, removeAttribute() {},
    pause() {
      if (this.paused) return;
      this.paused = true;
      emit('pause');
    },
    async play() {
      this.plays++;
      this.paused = false;
      emit('play');
      if (!this.paused) emit('playing');
    },
    ...media,
  });
  script.runInNewContext({
    window, document, navigator: {}, Element, AbortController, Date, fetch,
    HTMLMediaElement: { HAVE_METADATA: 1, HAVE_FUTURE_DATA: 3 },
  });
  const mount = () => window.FeedlrPodcastPlayer.mount({
    episode: 'episode-one', externalUI: true, audio, initialSegments,
    root: { querySelector: () => null, querySelectorAll: () => [] }, ...options,
  });
  const player = mount();
  return {
    audio, emit, player, mount, requests, snapshot: player.getSnapshot,
    methods: () => requests.map(request => request.method),
    page: (type, persisted = true) => window.dispatchEvent(Object.assign(new Event(type), { persisted })),
    key(key, tagName) {
      const event = Object.assign(new Event('keydown', { cancelable: true }), { key });
      Object.defineProperty(event, 'target', { value: Object.assign(new Element(), { tagName }) });
      document.dispatchEvent(event);
      return event.defaultPrevented;
    },
    async play() {
      player.play();
      await settle();
    },
  };
}

test('document shortcuts leave focused controls alone and stop listening on teardown', () => {
  const h = harness({ initialSegments: disabled });
  assert.equal(h.key(' ', 'button'), false);
  assert.equal(h.key('ArrowRight', 'input'), false);
  assert.equal(h.audio.currentTime, 0);
  assert.equal(h.key(' '), true);
  assert.equal(h.audio.paused, false);
  assert.equal(h.key('ArrowRight'), true);
  assert.equal(h.audio.currentTime, 15);
  h.player.cleanup();
  assert.equal(h.key('ArrowLeft'), false);
  assert.equal(h.audio.currentTime, 15);
});

test('controls publish immutable snapshots even when storage is blocked', t => {
  const { player, snapshot, emit } = harness({ initialSegments: ready, storageBlocked: true });
  const initial = snapshot();
  assert.ok(Object.isFrozen(initial) && Object.isFrozen(initial.segments) && Object.isFrozen(initial.segments[0]));
  const changed = t.mock.fn();
  const unsubscribe = player.subscribe(changed);
  player.setRate(1.5);
  player.setVolume(35);
  player.seekBy(15);
  const current = snapshot();
  assert.equal(current.rate, 1.5);
  assert.equal(current.volume, 35);
  assert.equal(current.position, 15);
  emit('timeupdate');
  assert.equal(snapshot(), current);
  unsubscribe();
  player.seekBy(15);
  assert.equal(changed.mock.callCount(), 3);
});

test('pause writes progress, retries a failed save once and flushes the latest position on exit', async t => {
  const writes = [];
  const h = harness({ initialSegments: disabled, withProgress: true, async persistProgress(...args) {
    writes.push(args);
    if (writes.length === 1) throw new Error('offline');
  } });
  h.player.play();
  h.player.setVolume(37);
  h.audio.currentTime = 90.7;
  h.player.pause();
  await settle();
  assert.deepEqual(writes, [[90, 37]]);
  t.mock.timers.tick(10000);
  await settle();
  t.mock.timers.tick(10000);
  h.audio.currentTime = 95;
  h.player.cleanup();
  assert.deepEqual(writes, [[90, 37], [90, 37], [95, 37]]);
  assert.deepEqual(h.requests, []);
});

for (const playing of [false, true]) {
  test(`history restores ${playing ? 'playing' : 'paused'} intent without reviving a disposed mount`, () => {
    const h = harness({ initialSegments: disabled, withProgress: true });
    if (playing) h.player.play();
    h.audio.currentTime = 120;
    h.page('pagehide');
    assert.equal(h.audio.paused, true);
    assert.deepEqual(h.methods(), ['PATCH']);
    h.page('pageshow');
    assert.equal(h.audio.paused, !playing);
    assert.equal(h.audio.currentTime, 120);
    h.player.cleanup();
    const plays = h.audio.plays;
    h.page('pageshow');
    assert.equal(h.audio.plays, plays);
  });
}

test('a scan deadline in a cached page resumes audio only on return', async t => {
  const h = harness();
  await h.play();
  assert.equal(h.snapshot().scanHold, true);
  h.page('pagehide');
  t.mock.timers.tick(30000);
  assert.equal(h.snapshot().scanHold, false);
  assert.equal(h.audio.plays, 1);
  h.page('pageshow');
  assert.equal(h.audio.paused, false);
  assert.equal(h.audio.plays, 2);
});

test('page exit flushes progress and aborts a held player before a late detection', async t => {
  const pending = Promise.withResolvers();
  const h = harness({ initialSegments: { ...idle, transcript_ready: false }, withProgress: true, responses: [pending.promise] });
  h.player.play();
  assert.equal(h.snapshot().scanHold, true);
  h.audio.currentTime = 175.5;
  h.page('pagehide', false);
  const [analysis, progress] = h.requests;
  assert.equal(analysis.signal.aborted, true);
  assert.equal(progress.url, '/api/v1/media/episode-one/state');
  assert.equal(progress.method, 'PATCH');
  assert.equal(progress.keepalive, true);
  assert.equal(progress.credentials, 'same-origin');
  assert.deepEqual(JSON.parse(progress.body), { progressSeconds: 175, volume: 100 });
  pending.resolve({ ...scanning, segments: [sponsor] });
  await settle();
  t.mock.timers.tick(30000);
  h.emit('playing');
  assert.equal(h.snapshot().segments.length, 0);
  assert.equal(h.audio.plays, 1);
  assert.deepEqual(h.methods(), ['POST', 'PATCH']);
  assert.notEqual(h.mount(), h.player);
});

test('first playing starts analysis once and honors the server poll interval across buffering and resume', async t => {
  const h = harness({ responses: [{ ...scanning, poll_after_ms: 750, transcript_ready: true }, ready] });
  h.emit('loadedmetadata');
  h.emit('canplay');
  h.emit('play');
  assert.deepEqual(h.requests, []);
  await h.play();
  assert.equal(h.requests[0].url, '/api/v1/media/episode-one/segments');
  assert.equal(h.requests[0].credentials, 'same-origin');
  assert.equal(h.snapshot().analysisPhase, 'scanning');
  assert.equal(h.audio.paused, false);
  h.emit('playing');
  h.player.pause();
  await h.play();
  t.mock.timers.tick(749);
  assert.deepEqual(h.methods(), ['POST']);
  t.mock.timers.tick(1);
  await settle();
  assert.equal(h.snapshot().analysisStatus, 'ready');
  t.mock.timers.tick(30000);
  assert.deepEqual(h.methods(), ['POST', 'GET']);
});

test('audio already playing at mount validates and skips once', async () => {
  const h = harness({ media: { readyState: 3, paused: false, currentTime: 12 }, responses: [ready] });
  await settle();
  assert.equal(h.audio.currentTime, 20);
  h.emit('playing');
  assert.deepEqual(h.methods(), ['POST']);
});

test('a cache-only GET can establish a missing transcript, but only playing starts the hold', async () => {
  const pending = Promise.withResolvers();
  const h = harness({ initialSegments: { ...idle, status: 'running' }, responses: [scanning, pending.promise] });
  await settle();
  assert.equal(h.snapshot().scanHold, false);
  assert.deepEqual(h.methods(), ['GET']);
  h.player.play();
  h.emit('canplay');
  assert.equal(h.snapshot().scanHold, true);
  assert.equal(h.audio.paused, true);
  assert.deepEqual(h.methods(), ['GET', 'POST']);
  pending.resolve(ready);
  await settle();
  assert.equal(h.audio.paused, false);
});

test('POST latency and repeated play attempts share one 30-second scan budget', async t => {
  const pending = Promise.withResolvers();
  const poll = Promise.withResolvers();
  const h = harness({ responses: [pending.promise, poll.promise] });
  h.player.play();
  t.mock.timers.tick(20000);
  assert.equal(h.audio.paused, false);
  pending.resolve(scanning);
  await settle();
  assert.equal(h.snapshot().scanHold, true);
  t.mock.timers.tick(9999);
  assert.deepEqual(h.methods(), ['POST', 'GET']);
  await h.audio.play();
  assert.equal(h.audio.paused, true);
  t.mock.timers.tick(1);
  assert.equal(h.audio.paused, false);
  poll.resolve(scanning);
  await settle();
  t.mock.timers.tick(2000);
  await settle();
  assert.equal(h.snapshot().scanHold, false);
  assert.deepEqual(h.methods(), ['POST', 'GET', 'GET']);
  h.player.cleanup();
  t.mock.timers.tick(30000);
  assert.equal(h.requests.length, 3);
});

test('a POST arriving at the deadline cannot start a late hold', async t => {
  const pending = Promise.withResolvers();
  const h = harness({ responses: [pending.promise] });
  h.player.play();
  t.mock.timers.tick(30000);
  pending.resolve(scanning);
  await settle();
  assert.equal(h.snapshot().scanHold, false);
  assert.equal(h.audio.paused, false);
});

for (const [category, detection, position] of [
  ['selected', { segments: [sponsor] }, 20], ['filtered', { has_segments: true }, 12],
]) {
  test(`a ${category} detection releases a hold, transcript completion alone does not`, async t => {
    const transcribed = { ...scanning, transcript_ready: true };
    const h = harness({ media: { currentTime: 12 }, responses: [scanning, transcribed, { ...transcribed, ...detection }] });
    await h.play();
    t.mock.timers.tick(2000);
    await settle();
    assert.equal(h.snapshot().scanHold, true);
    assert.equal(h.audio.paused, true);
    t.mock.timers.tick(2000);
    await settle();
    assert.equal(h.snapshot().scanHold, false);
    assert.equal(h.audio.paused, false);
    assert.equal(h.audio.currentTime, position);
  });
}

test('Skip wait overrides pause intent and leaves analysis running', async t => {
  const h = harness({ responses: [scanning, ready] });
  await h.play();
  assert.equal(h.snapshot().playing, true);
  h.player.toggle();
  assert.equal(h.snapshot().playing, false);
  h.player.skipScanWait();
  assert.equal(h.audio.paused, false);
  assert.equal(h.snapshot().scanHold, false);
  t.mock.timers.tick(2000);
  await settle();
  assert.deepEqual(h.methods(), ['POST', 'GET']);
  assert.equal(h.snapshot().analysisStatus, 'ready');
});

for (const release of ['detection', 'timeout', 'late POST']) {
  test(`a user pause survives hold release by ${release}`, async t => {
    const h = harness({ responses: release === 'detection' ? [scanning, ready] : [scanning] });
    h.player.play();
    if (release === 'late POST') h.player.pause();
    await settle();
    assert.equal(h.snapshot().scanHold, true);
    if (release !== 'late POST') h.player.toggle();
    t.mock.timers.tick(release === 'detection' ? 2000 : 30000);
    await settle();
    assert.equal(h.snapshot().scanHold, false);
    assert.equal(h.audio.plays, 1);
    assert.equal(h.audio.paused, true);
  });
}

test('audio failure ends the hold; late analysis cannot resume playback until Retry', async t => {
  const h = harness({ initialSegments: { ...idle, transcript_ready: false } });
  h.player.play();
  assert.equal(h.snapshot().scanHold, true);
  h.emit('error');
  await settle();
  assert.equal(h.snapshot().scanHold, false);
  assert.ok(h.snapshot().error);
  t.mock.timers.tick(30000);
  assert.equal(h.audio.plays, 1);
  h.player.retry();
  assert.equal(h.snapshot().error, '');
  assert.equal(h.audio.paused, false);
});

for (const response of [
  { ...idle, status: 'failed', error: 'transcription_failed' },
  { ...idle, status: 'unavailable', error: 'provider_disabled' },
  { ...ready, segments: [] }, disabled,
]) {
  test(`${response.status} ends a hold without further polls or false detections`, async t => {
    const h = harness({ responses: [scanning, response] });
    await h.play();
    assert.equal(h.snapshot().scanHold, true);
    t.mock.timers.tick(2000);
    await settle();
    assert.equal(h.snapshot().analysisStatus, response.status);
    assert.equal(h.snapshot().segments.length, 0);
    assert.equal(h.snapshot().scanHold, false);
    assert.equal(h.audio.paused, false);
    t.mock.timers.tick(30000);
    assert.deepEqual(h.methods(), ['POST', 'GET']);
  });
}

test('disabled analysis ignores a cached running job and its sponsor times', async t => {
  const h = harness({ initialSegments: { ...scanning, enabled: false, segments: [sponsor] }, media: { currentTime: 12 } });
  await h.play();
  t.mock.timers.tick(30000);
  h.emit('timeupdate');
  assert.equal(h.snapshot().segmentsEnabled, false);
  assert.equal(h.audio.currentTime, 12);
  assert.equal(h.audio.paused, false);
  assert.deepEqual(h.requests, []);
});

test('cached segments from GET cannot skip until POST validates the current audio', async t => {
  const validation = Promise.withResolvers();
  const h = harness({ initialSegments: scanning, responses: [scanning, ready, validation.promise], progress: 12 });
  await settle();
  t.mock.timers.tick(2000);
  await settle();
  h.emit('loadedmetadata');
  h.emit('timeupdate');
  assert.equal(h.snapshot().segments.length, 1);
  assert.equal(h.snapshot().validated, false);
  assert.equal(h.audio.currentTime, 12);
  h.player.play();
  assert.equal(h.snapshot().analysisPhase, 'validating');
  assert.equal(h.audio.paused, false);
  h.audio.currentTime = 13;
  h.emit('timeupdate');
  assert.equal(h.audio.currentTime, 13);
  validation.resolve(ready);
  await settle();
  assert.equal(h.snapshot().validated, true);
  assert.equal(h.audio.currentTime, 20);
  assert.deepEqual(h.methods(), ['GET', 'GET', 'POST']);
});

test('a stale GET body finishing after validation cannot replace segments or restart polling', async t => {
  const stale = Promise.withResolvers();
  const reading = Promise.withResolvers();
  const cached = { ok: true, json() { reading.resolve(); return stale.promise; } };
  const h = harness({ initialSegments: scanning, responses: [cached, ready] });
  await reading.promise;
  await h.play();
  stale.resolve(scanning);
  await settle();
  t.mock.timers.tick(30000);
  assert.equal(h.snapshot().analysisStatus, 'ready');
  assert.equal(h.snapshot().segments.length, 1);
  assert.deepEqual(h.methods(), ['GET', 'POST']);
});

test('replacement scans suppress stale intervals, deduplicate updates and remove retracted results', async t => {
  const corrected = { ...sponsor, end_ms: 25250 };
  const h = harness({ initialSegments: ready, media: { currentTime: 12 }, responses: [
    { ...scanning, transcript_ready: true, phase: 'preparing' },
    { ...scanning, segments: [corrected, later, corrected] },
    { ...ready, segments: [corrected] },
  ] });
  await h.play();
  assert.equal(h.snapshot().analysisPhase, 'preparing');
  assert.equal(h.snapshot().segments.length, 0);
  assert.equal(h.audio.currentTime, 12);
  t.mock.timers.tick(2000);
  await settle();
  assert.equal(h.audio.currentTime, 25.25);
  assert.deepEqual(structuredClone(h.snapshot().segments), [corrected, later]);
  h.audio.currentTime = 31;
  t.mock.timers.tick(2000);
  await settle();
  assert.deepEqual(structuredClone(h.snapshot().segments), [corrected]);
  assert.equal(h.audio.currentTime, 31);
});

for (const error of ['source_changed', 'source_validation_failed', 'configuration_changed']) {
  for (const method of ['POST', 'GET']) {
    test(`${error} on ${method} invalidates even retained intervals`, async t => {
      const failed = { ...ready, status: 'failed', error };
      const responses = method === 'GET' ? [{ ...scanning, segments: [sponsor] }, failed] : [failed];
      const h = harness({ initialSegments: ready, responses });
      await h.play();
      if (method === 'GET') {
        assert.equal(h.snapshot().validated, true);
        t.mock.timers.tick(2000);
        await settle();
      }
      h.audio.currentTime = 12;
      h.emit('timeupdate');
      assert.equal(h.snapshot().analysisError, error);
      assert.equal(h.snapshot().validated, false);
      assert.equal(h.snapshot().segments.length, 0);
      assert.equal(h.audio.currentTime, 12);
      assert.equal(h.audio.paused, false);
    });
  }
}

for (const [name, failure] of [
  ['offline', new Error('offline')], ['HTTP 502', { ok: false, status: 502 }],
  ['invalid JSON', { ok: true, json: async () => JSON.parse('<html>') }],
]) {
  test(`${name} during validation leaves cached times untrusted and playback available`, async t => {
    const h = harness({ initialSegments: ready, responses: [failure], media: { currentTime: 12 } });
    await h.play();
    h.emit('durationchange');
    assert.equal(h.snapshot().analysisError, 'request_failed');
    assert.equal(h.snapshot().validated, false);
    assert.equal(h.audio.currentTime, 12);
    assert.equal(h.audio.paused, false);
    t.mock.timers.tick(30000);
    assert.deepEqual(h.methods(), ['POST']);
  });
}

const partial = { ...ready, status: 'failed', error: 'transcription_failed' };
for (const [name, responses] of [
  ['partial POST', [partial]], ['scan failure', [{ ...scanning, segments: [sponsor] }, partial]],
  ['network failure', [{ ...scanning, segments: [sponsor] }, new Error('offline')]],
]) {
  test(`${name} keeps confirmed segments usable despite a duration mismatch`, async t => {
    const h = harness({ initialSegments: partial, responses, media: { duration: 603 } });
    await h.play();
    t.mock.timers.tick(2000);
    await settle();
    assert.equal(h.snapshot().analysisStatus, 'failed');
    assert.equal(h.snapshot().validated, true);
    h.audio.currentTime = 12;
    h.emit('timeupdate');
    assert.equal(h.audio.currentTime, 20);
  });
}

for (const duration of [NaN, Infinity, 720]) {
  test(`generated sponsor times still apply with media duration ${duration}`, async () => {
    const h = harness({ responses: [ready], media: { duration, currentTime: 12 } });
    await h.play();
    assert.equal(h.audio.currentTime, 20);
    assert.equal(h.snapshot().position, 20);
  });
}

test('publisher intervals work without duration metadata and respect skippable and fractional bounds', async () => {
  const segments = [{ ...sponsor, skippable: false }, { ...later, start_ms: 30250, end_ms: 40750 }];
  const h = harness({ media: { duration: NaN }, responses: [{ ...ready, source: 'publisher', duration_ms: 0, segments }] });
  await h.play();
  h.player.seekTo(12);
  assert.equal(h.audio.currentTime, 12);
  h.player.seekTo(30.249);
  assert.equal(h.audio.currentTime, 30.249);
  h.audio.currentTime = 30.25;
  h.audio.duration = 598;
  h.emit('durationchange');
  assert.equal(h.snapshot().duration, 598);
  assert.equal(h.snapshot().position, 40.75);
});

test('forward scrubbing skips only on release, and a rewind outside the segment does not opt out', async () => {
  const h = harness({ responses: [ready] });
  await h.play();
  for (const time of [12, 13]) {
    h.player.scrub(time);
    h.emit('timeupdate');
    assert.equal(h.audio.currentTime, time);
  }
  h.player.finishScrub();
  assert.equal(h.audio.currentTime, 20);
  h.player.seekBy(-15);
  assert.equal(h.audio.currentTime, 5);
  h.audio.currentTime = 12;
  h.emit('timeupdate');
  assert.equal(h.audio.currentTime, 20);
});

test('rewinding into a sponsor opts out across refresh and resume, only for this interval and session', async t => {
  const state = { ...ready, segments: [{ ...sponsor }, later] };
  const h = harness({ responses: [{ ...scanning, segments: [sponsor] }, state, state], media: { currentTime: 28 } });
  await h.play();
  h.player.seekBy(-15);
  assert.equal(h.audio.currentTime, 13);
  t.mock.timers.tick(2000);
  await settle();
  h.player.pause();
  await h.play();
  h.emit('timeupdate');
  assert.equal(h.audio.currentTime, 13);
  h.player.seekTo(31);
  assert.equal(h.audio.currentTime, 40);
  h.player.cleanup();
  h.audio.currentTime = 12;
  const next = h.mount();
  next.play();
  await settle();
  assert.equal(h.audio.currentTime, 20);
});

test('an interval past the audio end clamps once without repeated seeks', async () => {
  const h = harness({ responses: [ready], media: { duration: 15, currentTime: 12 } });
  const seeks = [];
  Object.defineProperty(h.audio, 'currentTime', {
    get: () => seeks.at(-1) ?? 12,
    set: time => seeks.push(time),
  });
  await h.play();
  h.emit('timeupdate');
  assert.deepEqual(seeks, [15]);
});
