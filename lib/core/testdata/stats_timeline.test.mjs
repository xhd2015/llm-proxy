import {test} from 'node:test';
import assert from 'node:assert/strict';
import {
  axisLabel, axisTicks, axisTop, axisTopFor, bucketCountLine, bucketLabel,
  bucketStamp, isClipped, medianRateSeries, rateSeries, roundBars, segments,
  spanHours, tickLabel, tickLabelFormat, timelineEmpty, tokenBars, waitSeries,
  xTicks,
} from '../config_web/stats-timeline.mjs';

// A bucket as the server writes it. `rounds` decides whether any line draws a
// point: an empty bucket is present but carries nothing.
function bucket(at, {rounds = 1, tokens = 1000, durationMs = 1000, weighted = 100, p50Rate = 100, firstTokenP50 = 1000, firstTokenP95 = 2000} = {}) {
  return {at, rounds, tokens, durationMs, weighted, p50Rate, firstTokenP50, firstTokenP95};
}

test('bucketLabel names the cadence the server chose', () => {
  assert.equal(bucketLabel(600), '10-minute');
  assert.equal(bucketLabel(60), '1-minute');
  assert.equal(bucketLabel(3600), '1-hour');
  assert.equal(bucketLabel(14400), '4-hour');
  assert.equal(bucketLabel(0), 'bucket');
  assert.equal(bucketLabel(undefined), 'bucket');
});

test('bucketCountLine states the cadence and the count', () => {
  assert.equal(bucketCountLine(600, 144), '10-minute buckets · 144 in this window');
  assert.equal(bucketCountLine(3600, 168), '1-hour buckets · 168 in this window');
  // No buckets means no sentence, rather than "0 in this window".
  assert.equal(bucketCountLine(600, 0), '');
});

test('bucketStamp reads the clock out of an RFC3339 instant', () => {
  assert.equal(bucketStamp('2026-12-10T08:50:00+08:00'), '08:50');
  assert.equal(bucketStamp('2026-12-10T00:00:00Z'), '00:00');
  assert.equal(bucketStamp(''), '');
  assert.equal(bucketStamp(undefined), '');
});

test('axisTop rounds up to a number a reader can divide', () => {
  assert.equal(axisTop(0), 1);
  assert.equal(axisTop(203), 250);
  assert.equal(axisTop(250), 250);
  // The ladder steps 1, 1.25, 1.5, 2 — so 167 lands on 200, not on an
  // invented 175 that a reader could not divide.
  assert.equal(axisTop(167), 200);
  assert.equal(axisTop(175), 200);
  assert.equal(axisTop(9), 10);
  assert.equal(axisTop(1), 1);
});

test('axisLabel keeps halves honest instead of rounding them away', () => {
  // 12.5 on a 25-unit axis is a real tick; printing 13 would misstate the scale.
  assert.equal(axisLabel(25 / 2), '12.5');
  assert.equal(axisLabel(175 / 2), '87.5');
  assert.equal(axisLabel(0), '0');
  assert.equal(axisLabel(250), '250');
  assert.equal(axisLabel(300 / 2), '150');
});

test('axisTicks is three gridlines anchored at zero', () => {
  assert.deepEqual(axisTicks(250), [250, 125, 0]);
});

test('axisTopFor fits throughput to its maximum', () => {
  // Throughput is well behaved: the tallest bar sets the scale.
  assert.equal(axisTopFor('rate', [120, 203, 90, null]), 250);
  assert.equal(axisTopFor('rounds', [10, 167]), 200);
});

test('axisTopFor scales latency to p90 so one stall cannot flatten the rest', () => {
  // Twenty ordinary rounds around 4s and one 60s stall: fitting the maximum
  // would squash every ordinary round onto the baseline.
  const values = Array.from({length: 20}, (_, i) => 3 + i * 0.1).concat([60]);
  const top = axisTopFor('ttft', values);
  assert.ok(top < 60, `axis top ${top} should ignore the single spike`);
  assert.ok(top >= 4, `axis top ${top} must still contain the ordinary rounds`);
  // And the spike is reported, not silently dropped.
  assert.equal(isClipped(60, top), true);
  assert.equal(isClipped(4, top), false);
});

test('axisTopFor on an empty or unmeasured series is not zero', () => {
  assert.equal(axisTopFor('rate', []), 1);
  assert.equal(axisTopFor('ttft', [null, null]), 1);
  assert.equal(axisTopFor('rate', [0, 0]), 1);
});

test('segments breaks the line at a gap instead of bridging it', () => {
  const runs = segments([1, 2, null, 4, 5, 6]);
  assert.equal(runs.length, 2);
  assert.deepEqual(runs[0].map(p => p.index), [0, 1]);
  assert.deepEqual(runs[1].map(p => p.index), [3, 4, 5]);
});

test('segments keeps a lone point so the renderer can dot it', () => {
  // A reading with empty buckets on both sides has no line to draw, but it is
  // still a measurement: dropping it would hide every round in a quiet hour
  // while the volume bars beside it stayed visible.
  assert.deepEqual(segments([null, 5, null]), [[{index: 1, value: 5}]]);
  assert.deepEqual(segments([5]), [[{index: 0, value: 5}]]);
  assert.deepEqual(segments([]), []);
  assert.deepEqual(segments(undefined), []);
});

test('segments keeps an unbroken series as one run', () => {
  assert.equal(segments([1, 2, 3]).length, 1);
});

test('isClipped is false without a scale to clip against', () => {
  assert.equal(isClipped(10, 0), false);
  assert.equal(isClipped(10, undefined), false);
  assert.equal(isClipped(NaN, 5), false);
});

test('rateSeries reads the weighted line and breaks on empty buckets', () => {
  const series = [
    bucket('2026-12-10T08:00:00+08:00', {weighted: 120}),
    bucket('2026-12-10T08:10:00+08:00', {rounds: 0, tokens: 0, durationMs: 0, weighted: 0}),
    bucket('2026-12-10T08:20:00+08:00', {weighted: 90}),
  ];
  assert.deepEqual(rateSeries(series), [120, null, 90]);
});

test('medianRateSeries reads the per-round median', () => {
  const series = [bucket('2026-12-10T08:00:00+08:00', {p50Rate: 145})];
  assert.deepEqual(medianRateSeries(series), [145]);
});

test('tokenBars reports thousands of tokens and keeps empty buckets at zero', () => {
  const series = [
    bucket('2026-12-10T08:00:00+08:00', {tokens: 176223}),
    bucket('2026-12-10T08:10:00+08:00', {rounds: 0, tokens: 0}),
  ];
  const bars = tokenBars(series);
  assert.equal(Math.round(bars[0]), 176);
  // A zero bar is drawn as nothing, which is honest for volume: zero tokens
  // were served, and that is different from "no measurement".
  assert.equal(bars[1], 0);
});

test('waitSeries converts to seconds and breaks on an unmeasured round', () => {
  const series = [
    bucket('2026-12-10T08:00:00+08:00', {firstTokenP50: 3340, firstTokenP95: 8080}),
    // A buffered round measures no wait, so it must break the line rather than
    // claim a zero-second latency.
    bucket('2026-12-10T08:10:00+08:00', {firstTokenP50: 0, firstTokenP95: 0}),
  ];
  assert.deepEqual(waitSeries(series, 'firstTokenP50'), [3.34, null]);
  assert.deepEqual(waitSeries(series, 'firstTokenP95'), [8.08, null]);
  // An empty bucket breaks it too.
  assert.deepEqual(waitSeries([bucket('2026-12-10T08:20:00+08:00', {rounds: 0})], 'firstTokenP50'), [null]);
});

test('roundBars reads volume', () => {
  assert.deepEqual(roundBars([bucket('a', {rounds: 117}), bucket('b', {rounds: 0})]), [117, 0]);
});

test('xTicks keeps labels from colliding', () => {
  const series = Array.from({length: 144}, (_, i) => bucket(`2026-12-10T${String(Math.floor(i / 6) % 24).padStart(2, '0')}:${String((i % 6) * 10).padStart(2, '0')}:00+08:00`));
  const ticks = xTicks(series, 6);
  assert.ok(ticks.indices.length <= 7, `${ticks.indices.length} labels is too many for one axis`);
  assert.equal(ticks.indices[0], 0);
  // Ticks are strictly increasing and inside the series.
  for (let i = 1; i < ticks.indices.length; i += 1) {
    assert.ok(ticks.indices[i] > ticks.indices[i - 1]);
    assert.ok(ticks.indices[i] < series.length);
  }
});

test('xTicks names the day where the clock wraps', () => {
  // A 24h window starting at 09:10 crosses midnight: the reader needs the date
  // once, or the axis reads as times repeating within one day.
  const series = Array.from({length: 144}, (_, i) => {
    const minutes = (9 * 60 + 10 + i * 10) % (24 * 60);
    return bucket(`2026-12-10T${String(Math.floor(minutes / 60)).padStart(2, '0')}:${String(minutes % 60).padStart(2, '0')}:00+08:00`);
  });
  const ticks = xTicks(series, 6);
  assert.ok(ticks.midnight > 0, 'a window crossing midnight must name the day');
  // Ticks land every four hours here, so the first one after the wrap is not
  // necessarily exactly midnight — what matters is that its hour went
  // backwards, which is the only way the axis shows the date changed.
  const position = ticks.indices.indexOf(ticks.midnight);
  const wrapped = Number(bucketStamp(series[ticks.midnight].at).slice(0, 2));
  const before = Number(bucketStamp(series[ticks.indices[position - 1]].at).slice(0, 2));
  assert.ok(wrapped < before, `hour ${wrapped} should follow ${before} across midnight`);
});

test('xTicks reports no wrap for a window inside one day', () => {
  const series = Array.from({length: 36}, (_, i) => bucket(`2026-12-10T${String(10 + Math.floor(i / 6)).padStart(2, '0')}:${String((i % 6) * 10).padStart(2, '0')}:00+08:00`));
  assert.equal(xTicks(series, 5).midnight, -1);
});

test('xTicks survives an empty series', () => {
  assert.deepEqual(xTicks([], 5), {indices: [], midnight: -1});
});

test('timelineEmpty distinguishes no traffic from no recording', () => {
  assert.equal(timelineEmpty({lines: 12000}), 'No rounds in this window. Pick a wider one.');
  assert.equal(timelineEmpty({lines: 0}), 'The proxy appends one line per round; the first proxied request creates it.');
  assert.equal(timelineEmpty(null), '');
});

test('spanHours covers the window end to end, in either order', () => {
  const slots = [0, 1, 2].map(i => ({at: `2026-12-10T0${i}:00:00+08:00`}));
  assert.equal(spanHours(slots, 3600), 3);
  // A span is a magnitude: a reversed series must not report a negative one.
  assert.equal(spanHours(slots.slice().reverse(), 3600), 3);
  assert.equal(spanHours([], 600), 0);
});

test('tickLabelFormat widens with the window', () => {
  // A clock alone only identifies a moment inside one day.
  assert.equal(tickLabelFormat(1), 'clock');
  assert.equal(tickLabelFormat(24), 'clock');
  assert.equal(tickLabelFormat(36), 'clock');
  assert.equal(tickLabelFormat(168), 'day-clock');
  assert.equal(tickLabelFormat(720), 'date');
});

test('tickLabel states the date once the window spans days', () => {
  const at = '2026-11-18T16:00:00+08:00';
  assert.equal(tickLabel(at, 24), '16:00');
  assert.equal(tickLabel(at, 168), '11-18 16:00');
  // A 30d axis must not read as a series of afternoons: every tick carries the
  // day, so ticks days apart are not mistaken for ticks hours apart.
  assert.equal(tickLabel(at, 720), '11-18');
  assert.equal(tickLabel('2026-11-23T04:00:00+08:00', 720), '11-23');
  assert.notEqual(tickLabel('2026-11-18T04:00:00+08:00', 720), tickLabel('2026-11-23T04:00:00+08:00', 720));
});

test('tickLabel falls back to the raw value', () => {
  assert.equal(tickLabel('not-an-instant', 720), 'not-an-instant');
  assert.equal(tickLabel('', 24), '');
});
