import {test} from 'node:test';
import assert from 'node:assert/strict';
import {createHost, installDOM} from './svg_dom_shim.mjs';
import {renderTimeline, axisTopFor} from '../config_web/stats-timeline.mjs';

// The renderer talks to document.createElementNS; install the shim for the
// whole file and restore it after.
const restore = installDOM();
process.on('exit', restore);

/** bucket builds a server-shaped slot. */
function bucket(at, {rounds = 1, tokens = 1000, durationMs = 1000, weighted = 100, p50Rate = 100, firstTokenP50 = 1000, firstTokenP95 = 2000} = {}) {
  return {at, rounds, tokens, durationMs, weighted, p50Rate, firstTokenP50, firstTokenP95};
}

/** empty builds a gap: present in the series, no rounds. */
function empty(at) {
  return bucket(at, {rounds: 0, tokens: 0, durationMs: 0, weighted: 0, p50Rate: 0, firstTokenP50: 0, firstTokenP95: 0});
}

function minutes(n) {
  const base = Date.parse('2026-12-10T15:00:00+08:00');
  return new Date(base + n * 60_000).toISOString();
}

/** draw renders one panel and returns the host plus its svg root. */

/**
 * xAxisLabels returns the tick text in the bottom band of the panel. The y-axis
 * labels are end-anchored in the left gutter, so everything else is an x label;
 * deriving them that way keeps the test independent of the panel's height.
 */
function xAxisLabels(svg) {
  const height = Number(String(svg.getAttribute('viewBox')).split(' ').pop());
  return svg.all('text')
    .filter(t => Number(t.getAttribute('y')) > height - 12)
    .map(t => t.textContent);
}

function draw(panel, width = 900) {
  const host = createHost(width);
  renderTimeline(host, panel);
  return {host, svg: host.children[0]};
}

test('an isolated reading between two gaps is drawn, not dropped', () => {
  // One hour, one-minute buckets: three buckets have a reading and every
  // neighbour is empty, which is exactly the shape the verifier saw at 15:48,
  // 16:01 and 16:30. Each must appear on the chart.
  const series = [];
  for (let index = 0; index < 60; index += 1) series.push(empty(minutes(index)));
  series[15] = bucket(minutes(15), {weighted: 120, p50Rate: 130, firstTokenP50: 3200, firstTokenP95: 5000});
  series[40] = bucket(minutes(40), {weighted: 90, p50Rate: 95, firstTokenP50: 4100, firstTokenP95: 6100});

  const {svg} = draw({
    series, kind: 'rate', label: 'throughput', tall: true,
    lines: [
      {color: '#0969da', width: 2, values: series.map(s => (s.rounds > 0 ? s.weighted : null))},
      {color: '#79b8ff', width: 1.3, dash: '4 3', values: series.map(s => (s.rounds > 0 ? s.p50Rate : null))},
    ],
    bars: series.map(s => s.tokens / 1000),
    barColor: '#cfe3f7',
    bucketSeconds: 60,
  });

  // Two isolated points per line, so four dots: the aggregate and the median
  // each keep both readings.
  const dots = svg.all('circle');
  assert.equal(dots.length, 4, `expected 4 isolated-reading dots, got ${dots.length}`);
  for (const dot of dots) {
    assert.equal(dot.getAttribute('data-tl-isolated'), '1');
    assert.ok(Number(dot.getAttribute('r')) > 0);
    // A dot must sit inside the plot, not on the axis or off the canvas.
    const cy = Number(dot.getAttribute('cy'));
    assert.ok(cy >= 0 && cy <= 140, `dot cy ${cy} is outside the panel`);
  }

  // No polyline was drawn: two isolated points do not make a line, and joining
  // them across 25 empty minutes would invent traffic that never happened.
  const paths = svg.all('path');
  assert.equal(paths.length, 0, `expected no line paths, got ${paths.length}`);
});

test('a real run still draws a line and gains no dots', () => {
  const series = [];
  for (let index = 0; index < 30; index += 1) series.push(empty(minutes(index)));
  for (let index = 10; index < 14; index += 1) series.push(bucket(minutes(index)));
  series.length = 30;
  series[10] = bucket(minutes(10));
  series[11] = bucket(minutes(11));
  series[12] = bucket(minutes(12));
  series[13] = bucket(minutes(13));

  const {svg} = draw({
    series, kind: 'rate', label: 'throughput',
    lines: [{color: '#0969da', width: 2, values: series.map(s => (s.rounds > 0 ? s.weighted : null))}],
    bucketSeconds: 60,
  });

  assert.equal(svg.all('circle').length, 0, 'a continuous run must not be dotted');
  const paths = svg.all('path').filter(p => p.getAttribute('d')?.includes('L'));
  assert.equal(paths.length, 1, 'the four consecutive buckets draw one polyline');
  // The line starts at the first bucket of the run.
  const d = paths[0].getAttribute('d');
  assert.match(d, /^M/);
  assert.equal(d.split('L').length, 4, `expected 4 points, got ${d.split('L').length}`);
});

test('gaps break the line instead of bridging them', () => {
  const series = [];
  for (let index = 0; index < 20; index += 1) series.push(empty(minutes(index)));
  series[2] = bucket(minutes(2));
  series[3] = bucket(minutes(3));
  series[10] = bucket(minutes(10));
  series[11] = bucket(minutes(11));

  const {svg} = draw({
    series, kind: 'rate', label: 'throughput',
    lines: [{color: '#0969da', width: 2, values: series.map(s => (s.rounds > 0 ? s.weighted : null))}],
    bucketSeconds: 60,
  });

  const polylines = svg.all('path').filter(p => p.getAttribute('d')?.includes('L'));
  assert.equal(polylines.length, 2, 'two runs must be two paths, not one bridged path');
});

test('a round bar reaches the gridline that names its value', () => {
  // One hour where every non-empty bucket has exactly one round: the axis tops
  // out at 1, so a bar for one round must end exactly on that gridline. The
  // verifier caught the bar sitting at 0.9 of it.
  const series = [];
  for (let index = 0; index < 10; index += 1) series.push(empty(minutes(index)));
  series[3] = bucket(minutes(3), {rounds: 1});
  series[6] = bucket(minutes(6), {rounds: 1});

  const {svg} = draw({
    series, kind: 'rounds', label: 'round volume', lines: [],
    bars: series.map(s => s.rounds), barColor: '#7fae7f', bucketSeconds: 60,
  }, 400);

  const top = axisTopFor('rounds', []);
  assert.equal(top, 1, 'the axis for a one-round maximum is 1');

  // Find the gridline the axis drew for 1 and the bars themselves.
  const gridlines = svg.all('line');
  const baseline = gridlines.find(l => Math.abs(Number(l.getAttribute('y1')) - Number(l.getAttribute('y2'))) < 0.01 && Number(l.getAttribute('y1')) > 20);
  assert.ok(baseline, 'the panel must draw a baseline');

  const bars = svg.all('rect').filter(r => Number(r.getAttribute('height')) > 0 && r.getAttribute('fill'));
  assert.equal(bars.length, 2, `expected two bars, got ${bars.length}`);
  const plotTop = Math.min(...gridlines.map(l => Number(l.getAttribute('y1'))));
  const base = Math.max(...gridlines.map(l => Number(l.getAttribute('y1'))));
  for (const bar of bars) {
    // One round is the axis maximum, so the bar spans the whole plot exactly.
    const barTop = Number(bar.getAttribute('y'));
    const barHeight = Number(bar.getAttribute('height'));
    assert.ok(Math.abs(barTop - plotTop) < 0.01, `bar top ${barTop} should be the gridline ${plotTop}`);
    assert.ok(Math.abs(barTop + barHeight - base) < 0.01, 'the bar must sit on the baseline');
  }
});

test('bar height is proportional to the tick scale', () => {
  // Four rounds against an axis of four: the bar for two must end halfway, which
  // is where the middle gridline is.
  const series = [];
  for (let index = 0; index < 8; index += 1) series.push(empty(minutes(index)));
  series[1] = bucket(minutes(1), {rounds: 4});
  series[5] = bucket(minutes(5), {rounds: 2});

  const {svg} = draw({
    series, kind: 'rounds', label: 'round volume', lines: [],
    bars: series.map(s => s.rounds), barColor: '#7fae7f', bucketSeconds: 60,
  }, 400);

  const bars = svg.all('rect').filter(r => Number(r.getAttribute('height')) > 0 && r.getAttribute('fill'));
  assert.equal(bars.length, 2, `expected two bars, got ${bars.length}`);
  const [full, half] = bars.sort((a, b) => Number(a.getAttribute('y')) - Number(b.getAttribute('y')));
  const fullTop = Number(full.getAttribute('y'));
  const halfTop = Number(half.getAttribute('y'));
  const base = Number(full.getAttribute('y')) + Number(full.getAttribute('height'));
  // Half the value sits halfway up the plot, within a rounding pixel.
  const expectedHalf = fullTop + (base - fullTop) / 2;
  assert.ok(Math.abs(halfTop - expectedHalf) <= 1, `half bar top ${halfTop} should be ${expectedHalf}`);
});

test('a 30d axis labels each tick with its date', () => {
  // 180 four-hour buckets across ~30 days. At 400px the verifier saw only clock
  // times and a single date, which reads as hours apart.
  const series = [];
  const start = Date.parse('2026-11-10T16:00:00+08:00');
  for (let index = 0; index < 180; index += 1) {
    series.push(bucket(new Date(start + index * 4 * 3_600_000).toISOString()));
  }

  const {svg} = draw({
    series, kind: 'rate', label: 'throughput',
    lines: [{color: '#0969da', width: 2, values: series.map(() => 100)}],
    bucketSeconds: 4 * 3600,
  }, 400);

  const axis = xAxisLabels(svg);
  assert.ok(axis.length >= 3, `expected several x labels, got ${axis.join(',')}`);
  for (const label of axis) {
    assert.match(label, /^\d{2}-\d{2}$/, `a 30d tick must carry its date, got "${label}"`);
  }
  // Distinct days must produce distinct labels; repeated clock times are the bug.
  assert.equal(new Set(axis).size, axis.length, `ticks repeated: ${axis.join(',')}`);
});

test('a 24h axis stays on clock times', () => {
  const series = [];
  const start = Date.parse('2026-12-09T16:00:00+08:00');
  for (let index = 0; index < 144; index += 1) {
    series.push(bucket(new Date(start + index * 600_000).toISOString()));
  }
  const {svg} = draw({
    series, kind: 'rate', label: 'throughput',
    lines: [{color: '#0969da', width: 2, values: series.map(() => 100)}],
    bucketSeconds: 600,
  }, 400);

  const axis = xAxisLabels(svg);
  assert.ok(axis.length > 0, 'the axis must label its ticks');
  // A 24h clock axis names the date once, where the clock wrapped; that anchor
  // is the one label allowed to be a date.
  const anchors = axis.filter(label => /^\d{2}-\d{2}$/.test(label));
  const clocks = axis.filter(label => /^\d{2}:\d{2}$/.test(label));
  assert.ok(clocks.length >= 3, `expected clock ticks, got ${axis.join(',')}`);
  assert.ok(anchors.length <= 1, `at most one date anchor, got ${axis.join(',')}`);
  for (const label of axis) {
    assert.ok(/^\d{2}:\d{2}$/.test(label) || /^\d{2}-\d{2}$/.test(label), `unexpected 24h tick "${label}"`);
  }
});

test('an empty series renders its explanation, not a blank box', () => {
  const host = createHost(600);
  renderTimeline(host, {
    series: [], kind: 'rate', label: 'throughput', lines: [],
    emptyNote: 'No rounds in this window. Pick a wider one.',
  });
  assert.equal(host.children.length, 1);
  assert.equal(host.children[0].textContent, 'No rounds in this window. Pick a wider one.');
});

test('a mixed rate+ktok panel scales its volume bars on their own values', () => {
  // The throughput panel draws tok/s lines over ktok bars. Before this was its
  // own scale, the bars were measured against the rate axis: 500 tokens against
  // a 500 tok/s top is 1% of the plot, so 43 / 150 / 350 / 500 tokens all
  // collapsed into the same 1px minimum bar and the volume information was gone.
  const series = [];
  for (let index = 0; index < 12; index += 1) series.push(empty(minutes(index)));
  const volumes = [43, 150, 350, 500];
  [2, 4, 6, 8].forEach((slot, i) => {
    series[slot] = bucket(minutes(slot), {tokens: volumes[i] * 1000, weighted: 120});
  });

  const {svg} = draw({
    series, kind: 'rate', label: 'throughput', tall: true,
    lines: [{color: '#0969da', width: 2, values: series.map(s => (s.rounds > 0 ? s.weighted : null))}],
    bars: series.map(s => s.tokens / 1000),
    barColor: '#cfe3f7',
    bucketSeconds: 60,
  }, 900);

  const bars = svg.all('rect').filter(r => r.getAttribute('fill'));
  assert.equal(bars.length, 4, `expected four volume bars, got ${bars.length}`);

  // Every bar must declare that it is not sharing the rate axis.
  for (const bar of bars) {
    assert.equal(bar.getAttribute('data-tl-bars-share-axis'), '0');
  }

  // Heights must be distinct and ordered by volume: the whole point is that
  // 43 and 500 are told apart.
  const heights = bars.map(b => Number(b.getAttribute('height')));
  assert.equal(new Set(heights.map(h => Math.round(h))).size, 4, `bars share a height: ${heights.join(',')}`);
  for (let i = 1; i < heights.length; i += 1) {
    assert.ok(heights[i] > heights[i - 1], `bar ${i} (${heights[i]}) should be taller than ${heights[i - 1]}`);
  }
  // The tallest bar reaches the top of the plot rather than being crushed by
  // the rate ceiling.
  const tallest = Math.max(...heights);
  const plotHeight = Number(String(svg.getAttribute('viewBox')).split(' ').pop()) - 6 - 16;
  assert.ok(tallest > plotHeight * 0.8, `tallest bar ${tallest} should reach near the plot top ${plotHeight}`);
  // And the smallest is a real bar, not the 1px floor.
  assert.ok(Math.min(...heights) > 2, `smallest bar ${Math.min(...heights)} should be a visible bar`);
});

test('a bar-only panel still shares the axis it is labelled by', () => {
  // The round-volume panel has no line, so its bars are what the left axis
  // measures: 1 round must end exactly on the "1" gridline.
  const series = [];
  for (let index = 0; index < 6; index += 1) series.push(empty(minutes(index)));
  series[1] = bucket(minutes(1), {rounds: 1});
  series[4] = bucket(minutes(4), {rounds: 1});

  const {svg} = draw({
    series, kind: 'rounds', label: 'round volume', lines: [],
    bars: series.map(s => s.rounds), barColor: '#7fae7f', bucketSeconds: 60,
  }, 400);

  const bars = svg.all('rect').filter(r => r.getAttribute('fill'));
  assert.equal(bars.length, 2);
  for (const bar of bars) {
    assert.equal(bar.getAttribute('data-tl-bars-share-axis'), '1');
  }
  // The top of a one-round bar is the top gridline.
  const gridTop = Math.min(...svg.all('line').map(l => Number(l.getAttribute('y1'))));
  for (const bar of bars) {
    assert.ok(Math.abs(Number(bar.getAttribute('y')) - gridTop) < 0.01,
      `bar top ${bar.getAttribute('y')} should be the gridline ${gridTop}`);
  }
});
