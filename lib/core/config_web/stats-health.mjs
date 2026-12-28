// The Stats tab's provider health strip: one line per upstream, judged against
// a fixed budget.
//
// The board's rate and percentile columns describe how fast tokens flowed once
// they started. They cannot say whether an answer arrived in time, and an
// average cannot either: a provider that answered in 3s all morning and 58s all
// afternoon reports one comfortable p50 while being unusable. This panel is
// that missing question.
//
// Everything except renderHealthStrip is pure, so the figures can be asserted
// without a browser.

import {healthPercent, healthTone, latency} from './stats-view.mjs';

const $ = (id) => document.getElementById(id);

const node = (tag, content, className) => {
  const el = document.createElement(tag);
  if (content !== undefined) el.textContent = content;
  if (className) el.className = className;
  return el;
};

/**
 * sparklineSegments maps a health series onto SVG polyline point lists.
 *
 * A slot with no judged round has no pass rate, so it breaks the line instead
 * of drawing a zero: a gap in measurement and a collapse in health look
 * identical on a chart that fills them, and only one of them is a problem.
 *
 * The result is one entry per unbroken run, because a single polyline would
 * draw a straight segment across a gap and invent a reading that was never
 * taken.
 */
export function sparklineSegments(series, {width = 96, height = 24} = {}) {
  const judged = Array.isArray(series?.judged) ? series.judged : [];
  const passed = Array.isArray(series?.passed) ? series.passed : [];
  const count = Math.min(judged.length, passed.length);
  if (!count) return [];
  const step = count > 1 ? width / (count - 1) : 0;
  const segments = [];
  let run = [];
  const flush = () => {
    if (run.length > 1) segments.push(run);
    else if (run.length === 1) {
      // A single measured slot still deserves a mark; duplicate it so a
      // one-point polyline has length and the renderer draws something rather
      // than letting the point vanish.
      segments.push([run[0], run[0]]);
    }
    run = [];
  };
  for (let index = 0; index < count; index += 1) {
    const base = Number(judged[index]) || 0;
    if (base <= 0) {
      flush();
      continue;
    }
    const share = Math.min(1, Math.max(0, (Number(passed[index]) || 0) / base));
    // y=0 is the top of the box, so a full pass rate rides the top edge.
    const x = round(index * step);
    const y = round(height - share * height);
    run.push(`${x},${y}`);
  }
  flush();
  return segments;
}

/**
 * healthSeriesSummary is the strip's caption: what counts as passing.
 *
 * It states the budget in the same units a reader acts on, because a percentage
 * without its threshold is not interpretable — 84% healthy against 30 seconds
 * and 84% against 5 minutes are different claims about the same day.
 */
export function healthSeriesSummary(board) {
  const budgetMs = Number(board?.healthBudgetMs) || 0;
  const minRate = Number(board?.healthMinRate) || 0;
  const minCoverage = Number(board?.healthMinCoverage) || 0;
  if (!budgetMs) return '';
  const budget = latency(budgetMs);
  const rate = minRate > 0 ? `${Math.round(minRate)} tok/s` : '';
  const base = rate
    ? `A round passed when its first token arrived within ${budget} and it then emitted at least ${rate}.`
    : `A round passed when its first token arrived within ${budget}.`;
  const guard = minCoverage > 0
    ? ` Below ${Math.round(minCoverage)}% coverage the figure reads — instead of a guess.`
    : '';
  return base + guard;
}

/**
 * providerHealthRows orders the strip and drops nothing.
 *
 * The server already sorts by traffic, but a caller that filtered the board
 * must not lose a row: a provider with no round in the window is absent from
 * the payload, not zero, and inventing one would claim it was measured.
 */
export function orderedProviders(board) {
  const rows = Array.isArray(board?.providerHealth) ? board.providerHealth : [];
  // A blank name is not a provider: the server omits the entry rather than
  // sending one, so an empty string here means a malformed row, and drawing it
  // would put an unnamed line at the top of the strip.
  return rows.filter((row) => row && typeof row.provider === 'string' && row.provider.trim() !== '');
}

/** healthSeriesFor finds one provider's slice of the timeline. */
export function healthSeriesFor(board, provider) {
  const all = Array.isArray(board?.healthSeries) ? board.healthSeries : [];
  return all.find((entry) => entry?.provider === provider) || null;
}

function round(n) {
  return Math.round(n * 10) / 10;
}

/**
 * renderHealthStrip draws the panel, or hides it when the board carries none.
 *
 * A board read from a stats file written before this field existed has no
 * providerHealth at all; the card stays hidden rather than drawing an empty
 * frame, which would read as "every provider is fine".
 */
export function renderHealthStrip(board) {
  const card = $('stats-health-card');
  if (!card) return;
  const rows = orderedProviders(board);
  card.hidden = rows.length === 0;
  if (!rows.length) return;

  const summary = $('stats-health-summary');
  if (summary) summary.textContent = healthSeriesSummary(board);

  const list = $('stats-health-rows');
  if (!list) return;
  list.replaceChildren(...rows.map(healthRow));
}

/** healthRow renders one provider's line. */
export function healthRow(row) {
  const item = node('div', undefined, 'stats-health-row');

  item.append(node('span', row.provider, 'stats-health-name'));

  const badge = node('span', healthPercent(row), 'stats-health-badge ' + healthTone(row));
  // The badge's own title says what the number is over, so a reader who hovers
  // learns the denominator without hunting for the definition.
  badge.title = `${Number(row.passed) || 0} of ${Number(row.judged) || 0} measured rounds passed`;
  item.append(badge);

  const spark = node('span', undefined, 'stats-health-spark');
  const segments = sparklineSegments(row.healthSeries || null);
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 96 24');
  svg.setAttribute('width', '96');
  svg.setAttribute('height', '24');
  svg.setAttribute('aria-hidden', 'true');
  if (segments.length) {
    const tone = healthTone(row);
    const color = tone === 'good' ? '#1a7f37' : tone === 'mid' ? '#9a6700' : tone === 'bad' ? '#cf222e' : '#8c959f';
    for (const segment of segments) {
      const line = document.createElementNS('http://www.w3.org/2000/svg', 'polyline');
      line.setAttribute('fill', 'none');
      line.setAttribute('stroke', color);
      line.setAttribute('stroke-width', '1.6');
      line.setAttribute('points', segment.join(' '));
      svg.append(line);
    }
  } else {
    const rule = document.createElementNS('http://www.w3.org/2000/svg', 'line');
    rule.setAttribute('x1', '0');
    rule.setAttribute('y1', '12');
    rule.setAttribute('x2', '96');
    rule.setAttribute('y2', '12');
    rule.setAttribute('stroke', '#8c959f');
    rule.setAttribute('stroke-dasharray', '3 3');
    svg.append(rule);
  }
  spark.append(svg);
  item.append(spark);

  const meta = node('span', undefined, 'stats-health-meta');
  meta.append(document.createTextNode(`${(Number(row.rounds) || 0).toLocaleString()} rounds · `));
  // The floor is the diagnostic, so it is emphasised; coverage follows because
  // a floor drawn from 3 of 900 rounds is not the same claim as one drawn from
  // all of them.
  const floor = Number(row.floorMs) || 0;
  if (floor > 0) meta.append(node('b', 'floor ' + latency(floor)));
  else meta.append(node('b', 'floor —'));
  meta.append(document.createTextNode(
    ` · ${coverageLabel(row)} · coverage ${Math.round(Number(row.coverage) || 0)}%`,
  ));
  item.append(meta);

  const now = node('span', recentLabel(row), 'stats-health-now');
  item.append(now);
  return item;
}

/** coverageLabel says how much traffic the ratio was drawn from. */
function coverageLabel(row) {
  const judged = Number(row.judged) || 0;
  const rounds = Number(row.rounds) || 0;
  if (!rounds) return 'no rounds';
  return `${judged.toLocaleString()} of ${rounds.toLocaleString()} measured`;
}

/** recentLabel is the trailing-window figure, empty when it agrees. */
function recentLabel(row) {
  const now = row.recentPercent;
  if (typeof now !== 'number' || !Number.isFinite(now)) {
    // Nothing measurable lately is a fact worth stating: silence there would
    // look like agreement with the window figure.
    return Number(row.rounds) > 0 && Number(row.judged) === 0 ? 'unmeasured' : '';
  }
  const window = typeof row.percent === 'number' ? row.percent : now;
  if (Math.abs(now - window) < 20) return Math.round(now) + '% now';
  const arrow = now < window ? '▼' : '▲';
  return `${arrow} ${Math.round(now)}% now`;
}
