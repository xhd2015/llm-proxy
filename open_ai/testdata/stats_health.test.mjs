import {test} from 'node:test';
import assert from 'node:assert/strict';
import {
  coverageLine, floorLine, healthPercent, healthTone, hasHealth, recentLine, ttftNote,
} from '../config_web/stats-view.mjs';
import {
  healthSeriesFor, healthSeriesSummary, orderedProviders, sparklineSegments,
} from '../config_web/stats-health.mjs';

test('healthPercent renders a figure, and a dash when it was withheld', () => {
  assert.equal(healthPercent({percent: 84.2}), '84%');
  assert.equal(healthPercent({percent: 0}), '0%');
  assert.equal(healthPercent({percent: 100}), '100%');
  // Withheld is the server's way of saying "not enough measured traffic". It
  // must not render as 0, which would read as a total outage.
  assert.equal(healthPercent({}), '—');
  assert.equal(healthPercent({percent: null}), '—');
  assert.equal(healthPercent(undefined), '—');
  assert.equal(healthPercent({percent: NaN}), '—');
});

test('healthTone separates unjudged from unhealthy', () => {
  assert.equal(healthTone({percent: 100}), 'good');
  assert.equal(healthTone({percent: 95}), 'good');
  assert.equal(healthTone({percent: 94}), 'mid');
  assert.equal(healthTone({percent: 80}), 'mid');
  assert.equal(healthTone({percent: 79}), 'bad');
  assert.equal(healthTone({percent: 0}), 'bad');
  // A gap in the data is its own tone: styling it red would send a reader
  // looking for a cause that does not exist.
  assert.equal(healthTone({}), 'none');
  assert.equal(healthTone({percent: null}), 'none');
});

test('coverageLine states the denominator the figure came from', () => {
  assert.equal(coverageLine({judged: 900, rounds: 1000, coverage: 90}),
    '900 of 1,000 measured · coverage 90%');
  // Zero rounds is a different sentence from zero coverage; "0 of 0 measured"
  // would read as a measurement that happened and came out empty.
  assert.equal(coverageLine({rounds: 0}), 'no rounds');
  assert.equal(coverageLine({judged: 0, rounds: 618, coverage: 0}),
    '0 of 618 measured · coverage 0%');
});

test('floorLine reads the diagnostic, and admits when there is none', () => {
  assert.equal(floorLine({floorMs: 52000}), 'floor 52.0s');
  assert.equal(floorLine({floorMs: 1100}), 'floor 1.1s');
  assert.equal(floorLine({floorMs: 0}), 'no floor measured');
  assert.equal(floorLine({}), 'no floor measured');
});

test('recentLine speaks only when the trailing window disagrees', () => {
  // 84% over the day and 0% in the last fifteen minutes is the whole point of
  // the field: a steady 84% must stay quiet.
  assert.equal(recentLine({percent: 84, recentPercent: 0, recentJudged: 12}), '▼ 0% now');
  assert.equal(recentLine({percent: 84, recentPercent: 84, recentJudged: 12}), '');
  assert.equal(recentLine({percent: 84, recentPercent: 89, recentJudged: 12}), '');
  assert.equal(recentLine({percent: 70, recentPercent: 95, recentJudged: 12}), '▲ 95% now');
  // Nothing recent measured: no claim either way.
  assert.equal(recentLine({percent: 84, recentPercent: 0, recentJudged: 0}), '');
  assert.equal(recentLine({percent: 84}), '');
});

test('ttftNote qualifies a healthy-looking pair with the over-budget share', () => {
  const note = ttftNote({
    rounds: 9155, judged: 9155, passed: 7682, coverage: 100,
    floorMs: 1100, waitBudgetMs: 30000,
  });
  // 9155 - 7682 = 1473 over budget, which is 16%.
  assert.equal(note, '16% over 30s · floor 1.1s');
});

test('ttftNote says "all within" when nothing broke the budget', () => {
  const note = ttftNote({
    rounds: 100, judged: 100, passed: 100, coverage: 100, floorMs: 2000, waitBudgetMs: 30000,
  });
  assert.equal(note, 'all within 30s · floor 2.0s');
});

test('ttftNote names thin coverage before it names a share', () => {
  const note = ttftNote({
    rounds: 10, judged: 4, passed: 2, coverage: 40, floorMs: 1000, waitBudgetMs: 30000,
  });
  // A 50% figure drawn from 4 of 10 rounds has to say so, or the reader takes
  // it for a statement about all ten.
  assert.equal(note, '40% measured · 50% over 30s · floor 1.0s');
});

test('ttftNote reports an unmeasurable row instead of leaving dashes bare', () => {
  assert.equal(ttftNote({rounds: 618, judged: 0, passed: 0, coverage: 0}),
    'not measured · coverage 0%');
  assert.equal(ttftNote({rounds: 0}), '');
  assert.equal(ttftNote(null), '');
});

test('hasHealth is false for a board written before the field existed', () => {
  assert.equal(hasHealth({health: {rounds: 10}}), true);
  assert.equal(hasHealth({health: {rounds: 0}}), false);
  assert.equal(hasHealth({}), false);
  assert.equal(hasHealth(null), false);
});

test('sparklineSegments breaks the line where nothing was measured', () => {
  // A gap in measurement and a collapse in health look identical on a chart
  // that fills them, so the gap must cut the line instead.
  const segments = sparklineSegments({
    judged: [10, 10, 0, 10, 10],
    passed: [10, 5, 0, 10, 5],
  });
  assert.equal(segments.length, 2);
  assert.equal(segments[0].length, 2);
  assert.equal(segments[1].length, 2);
});

test('sparklineSegments puts a full pass rate on the top edge', () => {
  const [segment] = sparklineSegments({judged: [5, 5], passed: [5, 5]}, {height: 24});
  // y=0 is the top of the box, so a perfect provider rides the top edge.
  assert.deepEqual(segment, ['0,0', '96,0']);
});

test('sparklineSegments puts a total failure on the baseline', () => {
  const [segment] = sparklineSegments({judged: [5, 5], passed: [0, 0]}, {height: 24});
  assert.deepEqual(segment, ['0,24', '96,24']);
});

test('sparklineSegments keeps a single measured slot visible', () => {
  // One point has no length, so a polyline of one duplicate is the only way
  // the renderer can draw it at all. Dropping it would hide a real reading.
  const segments = sparklineSegments({judged: [0, 3, 0], passed: [0, 3, 0]});
  assert.equal(segments.length, 1);
  assert.equal(segments[0].length, 2);
  assert.equal(segments[0][0], segments[0][1]);
});

test('sparklineSegments returns nothing when the series is empty', () => {
  assert.deepEqual(sparklineSegments(null), []);
  assert.deepEqual(sparklineSegments({}), []);
  assert.deepEqual(sparklineSegments({judged: [], passed: []}), []);
});

test('sparklineSegments uses the shorter of the two arrays', () => {
  // A truncated payload must not draw a pass rate from an index with no
  // denominator.
  const segments = sparklineSegments({judged: [5, 5], passed: [5]}, {height: 24});
  assert.equal(segments.length, 1);
  // One surviving slot still has no length, so it is drawn as a doubled point
  // rather than dropped.
  assert.equal(segments[0].length, 2);
  assert.equal(segments[0][0], segments[0][1]);
});

test('healthSeriesSummary states the budget the percentages were judged against', () => {
  const line = healthSeriesSummary({
    healthBudgetMs: 30000, healthMinRate: 20, healthMinCoverage: 80,
  });
  assert.match(line, /within 30\.0s/);
  assert.match(line, /at least 20 tok\/s/);
  assert.match(line, /Below 80% coverage/);
});

test('healthSeriesSummary omits the rate clause when no floor is set', () => {
  const line = healthSeriesSummary({healthBudgetMs: 30000, healthMinRate: 0, healthMinCoverage: 0});
  assert.equal(line, 'A round passed when its first token arrived within 30.0s.');
});

test('healthSeriesSummary is empty for a board that carries no budget', () => {
  assert.equal(healthSeriesSummary({}), '');
  assert.equal(healthSeriesSummary(null), '');
});

test('orderedProviders keeps every row and invents none', () => {
  const board = {
    providerHealth: [
      {provider: 'commandcode', rounds: 9155},
      {provider: 'codex', rounds: 618},
    ],
  };
  assert.deepEqual(orderedProviders(board).map((row) => row.provider),
    ['commandcode', 'codex']);
  // A provider with no traffic is absent from the payload, not zero-valued:
  // synthesising a row would claim it was measured and came out empty.
  assert.deepEqual(orderedProviders({providerHealth: []}), []);
  assert.deepEqual(orderedProviders({}), []);
});

test('orderedProviders drops entries that are not providers', () => {
  const board = {providerHealth: [{provider: 'ok'}, null, {provider: ''}, {}]};
  assert.deepEqual(orderedProviders(board).map((row) => row.provider), ['ok']);
});

test('healthSeriesFor finds one provider slice, or nothing', () => {
  const board = {
    healthSeries: [
      {provider: 'commandcode', judged: [1, 2], passed: [1, 1]},
      {provider: 'opencode', judged: [3], passed: [3]},
    ],
  };
  assert.deepEqual(healthSeriesFor(board, 'opencode').judged, [3]);
  assert.equal(healthSeriesFor(board, 'missing'), null);
  assert.equal(healthSeriesFor({}, 'opencode'), null);
});
