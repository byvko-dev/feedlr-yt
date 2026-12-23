const test = require('node:test');
const assert = require('node:assert/strict');
const { normalizeSponsors, blendTimeline, formatTimelineTime } = require('./feedlr-player.js');

const chapter = (start, end, title) => ({ start, end, title });
const sponsor = (start, end, category = 'sponsor') => ({ start, end, category });

test('adjacent and overlapping ranges merge without mutating SponsorBlock metadata', () => {
  const input = [
    sponsor(18, 25, 'intro'), sponsor(7, 12, 'intro'), sponsor(12, 20),
    sponsor(14, 15), sponsor(30, 40, 'unknown'),
  ];
  const before = structuredClone(input);
  const ranges = normalizeSponsors(input);
  assert.deepEqual(ranges.map(({ start, end, title }) => ({ start, end, title })), [
    { start: 7, end: 25, title: 'Sponsored segment' },
    { start: 30, end: 40, title: 'SponsorBlock segment' },
  ]);
  assert.deepEqual(ranges[0].categories.toSorted(), ['intro', 'sponsor']);
  assert.deepEqual(input, before);
});

test('external sponsor times are clipped to the video and empty or invalid spans are discarded', () => {
  const ranges = normalizeSponsors([
    null, sponsor(NaN, 4), sponsor(2, Infinity), sponsor(8, 4), sponsor(7, 7),
    sponsor(-5, 2.125), sponsor(9.75, 20), sponsor(11, 12),
  ], 10);
  assert.deepEqual(ranges.map(({ start, end }) => [start, end]), [[0, 2.125], [9.75, 10]]);
});

test('sponsors spanning or exactly covering chapters replace them without thumbnail indices or empty slices', () => {
  const chapters = [chapter(0, 10, 'Opening'), chapter(10, 20, 'Discussion'), chapter(20, 30, 'Closing')];
  for (const [start, end] of [[8, 22], [10, 20]]) {
    assert.deepEqual(blendTimeline(chapters, [sponsor(start, 13), sponsor(12, end)], 30), [
      { start: 0, end: start, title: 'Opening', sponsor: false, chapterIndex: 0 },
      { start, end, title: 'Sponsored segment', sponsor: true },
      { start: end, end: 30, title: 'Closing', sponsor: false, chapterIndex: 2 },
    ]);
  }
});

test('sorting, trimming overlaps and splitting chapters preserve the original thumbnail index', () => {
  const chapters = [
    chapter(8, 14, ' End '), chapter(3, 4, '   '), chapter(-2, 11, 'Discussion'),
    chapter(5, 2, 'Reversed'), chapter(NaN, 7, 'Invalid'), chapter(7, Infinity, 'Unbounded'),
  ];
  assert.deepEqual(blendTimeline(chapters, [sponsor(2.125, 3.875, 'selfpromo')], 10), [
    { start: 0, end: 2.125, title: 'Discussion', sponsor: false, chapterIndex: 2 },
    { start: 2.125, end: 3.875, title: 'Self promotion', sponsor: true },
    { start: 3.875, end: 8, title: 'Discussion', sponsor: false, chapterIndex: 2 },
    { start: 8, end: 10, title: 'End', sponsor: false, chapterIndex: 0 },
  ]);
});

test('only sponsor timelines fill unchaptered gaps, including the tail after the last sponsor', () => {
  const chapters = [chapter(5, 10, 'Opening'), chapter(16, 20, 'Covered')];
  assert.deepEqual(blendTimeline(chapters, [], 30), [
    { start: 5, end: 10, title: 'Opening', sponsor: false, chapterIndex: 0 },
    { start: 16, end: 20, title: 'Covered', sponsor: false, chapterIndex: 1 },
  ]);
  assert.deepEqual(blendTimeline(chapters, [sponsor(15, 25)], 30), [
    { start: 0, end: 5, title: 'Video', sponsor: false },
    { start: 5, end: 10, title: 'Opening', sponsor: false, chapterIndex: 0 },
    { start: 10, end: 15, title: 'Video', sponsor: false },
    { start: 15, end: 25, title: 'Sponsored segment', sponsor: true },
    { start: 25, end: 30, title: 'Video', sponsor: false },
  ]);
});

test('an open final chapter uses the media duration when metadata had none', () => {
  const chapters = [chapter(0, 42, 'Intro'), chapter(42, 42, 'Main')];
  assert.deepEqual(blendTimeline(chapters, [], NaN), []);
  assert.deepEqual(blendTimeline(chapters, [], 95).at(-1), {
    start: 42, end: 95, title: 'Main', sponsor: false, chapterIndex: 1,
  });
});

test('sponsor-only timelines wait for a finite duration, then clip the last interval', () => {
  const segments = [sponsor(5, 12)];
  for (const duration of [0, NaN, Infinity]) assert.deepEqual(blendTimeline([], segments, duration), []);
  assert.deepEqual(blendTimeline([], segments, 10), [
    { start: 0, end: 5, title: 'Video', sponsor: false },
    { start: 5, end: 10, title: 'Sponsored segment', sponsor: true },
  ]);
});

test('timeline labels truncate fractions and add hours only when needed', () => {
  for (const [seconds, label] of [[0, '0:00'], [65.875, '1:05'], [3599, '59:59'], [3600, '1:00:00'], [3661, '1:01:01']]) {
    assert.equal(formatTimelineTime(seconds), label);
  }
});
