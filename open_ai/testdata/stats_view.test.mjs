import {test} from 'node:test';
import assert from 'node:assert/strict';
import {
  accountLabel, filterGroups, hasRows, kfmt, latency, latencyPair, providerLine,
  rate, rateCeiling, ratePercent, readAtLine, runnerLabel, seconds, sparkBars,
  stamp, streamingNote,
} from '../config_web/stats-view.mjs';

test('kfmt abbreviates token counts', () => {
  assert.equal(kfmt(0), '0');
  assert.equal(kfmt(999), '999');
  assert.equal(kfmt(1000), '1k');
  assert.equal(kfmt(926759), '926.8k');
  assert.equal(kfmt(1471000), '1.5M');
  assert.equal(kfmt(undefined), '0');
});

test('rate and seconds render absent values as a dash', () => {
  assert.equal(rate(0), '—');
  assert.equal(rate(116.7), '117');
  assert.equal(rate(undefined), '—');
  assert.equal(seconds(0), '—');
  assert.equal(seconds(5), '5.0s');
  assert.equal(seconds(5.25), '5.3s');
});

test('ratePercent maps onto the shared ceiling', () => {
  assert.equal(ratePercent(0, 200), 0);
  assert.equal(ratePercent(100, 200), 50);
  assert.equal(ratePercent(100, 0), 0);
  // A rate above the ceiling clips rather than overflowing the bar.
  assert.equal(ratePercent(400, 200), 100);
});

test('rateCeiling rounds up to a stable step', () => {
  // A stable ceiling keeps bar lengths comparable between renders.
  assert.equal(rateCeiling([{weighted: 118}, {weighted: 152}]), 200);
  assert.equal(rateCeiling([{weighted: 12}]), 20);
  assert.equal(rateCeiling([]), 1);
});

test('sparkBars skips empty bins and scales the rest', () => {
  const bars = sparkBars([0, 10, 0, 5]);
  assert.equal(bars.length, 2);
  assert.equal(bars[0].height, 22);
  assert.equal(bars[1].height, 11);
  assert.deepEqual(sparkBars([]), []);
  assert.deepEqual(sparkBars(undefined), []);
});

test('streamingNote separates streaming from buffered rounds', () => {
  assert.equal(streamingNote({rounds: 0}), 'no rounds in this window');
  assert.equal(streamingNote({rounds: 1583, streaming: 1213}), '1,213 streaming · 370 non-streaming');
});

test('providerLine pluralises the model count', () => {
  assert.equal(providerLine({tokens: 622100, weighted: 138, rows: [1, 2, 3, 4]}), '4 models · 622.1k tokens · weighted 138 tok/s');
  assert.equal(providerLine({tokens: 58000, weighted: 97, rows: [1]}), '1 model · 58k tokens · weighted 97 tok/s');
});

test('readAtLine reports the window it read', () => {
  assert.equal(
    readAtLine({readAt: '2026-12-08T17:42:03+08:00', files: 3, lines: 91204, skipped: 1}),
    'Read at 17:42:03 · 3 files · 91,204 lines · 1 malformed line skipped',
  );
  assert.equal(readAtLine({readAt: '2026-12-08T17:42:03+08:00'}), 'Read at 17:42:03 · no stats files yet');
  assert.equal(stamp('2026-12-08T17:42:03+08:00'), 'Read at 17:42:03');
  assert.equal(stamp(undefined), 'Read at —');
});

test('accountLabel names credentials or falls back to a single one', () => {
  assert.deepEqual(accountLabel({accounts: ['lukaz', 'xhd2015']}), ['lukaz', 'xhd2015']);
  assert.deepEqual(accountLabel({accounts: [], account: 'go'}), ['go']);
  assert.deepEqual(accountLabel({accounts: []}), []);
});

test('runnerLabel joins runners', () => {
  assert.equal(runnerLabel({runners: ['dsh', 'codex']}), 'dsh · codex');
  assert.equal(runnerLabel({runners: []}), 'unknown runner');
});

test('hasRows reads the round total', () => {
  assert.equal(hasRows({totals: {rounds: 0}}), false);
  assert.equal(hasRows({totals: {rounds: 3}}), true);
  assert.equal(hasRows(null), false);
});

test('filterGroups keeps matching rows and whole providers by name', () => {
  const groups = [
    {provider: 'commandcode', rows: [{model: 'deepseek-a', accounts: ['xhd2015']}, {model: 'glm-5.3', accounts: ['lukaz']}]},
    {provider: 'codex', rows: [{model: 'gpt-6-astra', accounts: []}]},
  ];
  assert.equal(filterGroups(groups, '').length, 2);
  const byModel = filterGroups(groups, 'glm');
  assert.equal(byModel.length, 1);
  assert.deepEqual(byModel[0].rows.map((row) => row.model), ['glm-5.3']);
  const byAccount = filterGroups(groups, 'xhd');
  assert.deepEqual(byAccount[0].rows.map((row) => row.model), ['deepseek-a']);
  const byProvider = filterGroups(groups, 'codex');
  assert.equal(byProvider.length, 1);
  assert.equal(byProvider[0].provider, 'codex');
  assert.equal(filterGroups(groups, 'nothing').length, 0);
});

test('ratePercent of the median places the bar marker', () => {
  // The marker sits inside the fill when the median is below the weighted rate,
  // which is the common shape: a few fast rounds lift the weighted figure.
  assert.equal(ratePercent(150, 200), 75);
  assert.equal(ratePercent(118, 200), 59);
  assert.ok(ratePercent(118, 200) < ratePercent(150, 200));
  // A median above the ceiling clips like the fill does, never overflows.
  assert.equal(ratePercent(300, 200), 100);
});

test('latency renders milliseconds, seconds, and "not measured"', () => {
  assert.equal(latency(0), '—');
  assert.equal(latency(undefined), '—');
  assert.equal(latency(412), '412ms');
  assert.equal(latency(999), '999ms');
  assert.equal(latency(1000), '1.0s');
  assert.equal(latency(1234), '1.2s');
  assert.equal(latency(12345), '12.3s');
});

test('latencyPair keeps a missing measurement a dash, never 0ms', () => {
  assert.equal(latencyPair(0, 0), '—');
  assert.equal(latencyPair(361, 809), '361ms / 809ms');
  assert.equal(latencyPair(1000, 2500), '1.0s / 2.5s');
  // p50 measured, p95 missing still renders the p50 rather than nothing.
  assert.equal(latencyPair(120, 0), '120ms / —');
});
