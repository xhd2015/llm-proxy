// The Stats tab's timeline: the selected window drawn as a fixed cadence of
// buckets, so a slow minute and a quiet hour look different on the page.
//
// Everything here is pure except renderTimeline, which owns DOM nodes; the
// scales, the tick text, and the break detection are separated so they can be
// asserted without a browser.

/** bucketLabel names a cadence: 600 -> "10-minute". */
export function bucketLabel(seconds) {
  const n = Number(seconds) || 0;
  if (n <= 0) return 'bucket';
  if (n % 3600 === 0) return `${n / 3600}-hour`;
  if (n % 60 === 0) return `${n / 60}-minute`;
  return `${n}-second`;
}

/** bucketCountLine is the hint under the heading. */
export function bucketCountLine(bucketSeconds, buckets) {
  const count = Number(buckets) || 0;
  if (!count) return '';
  return `${bucketLabel(bucketSeconds)} buckets · ${count} in this window`;
}

/** bucketStamp renders a bucket's start as a clock, not a full timestamp. */
export function bucketStamp(value) {
  const text = String(value || '');
  // RFC3339 with offset: "2026-12-10T08:50:00+08:00" -> "08:50".
  const match = text.match(/T(\d{2}:\d{2})/);
  return match ? match[1] : text;
}

/** spanHours is how much time a series covers, buckets included end to end. */
export function spanHours(series, bucketSeconds) {
  const slots = series || [];
  const size = Number(bucketSeconds) || 0;
  if (!slots.length) return 0;
  const first = Date.parse(slots[0]?.at);
  const last = Date.parse(slots[slots.length - 1]?.at);
  if (!Number.isFinite(first) || !Number.isFinite(last)) return 0;
  // Order-agnostic: the server writes oldest first, but a span is a magnitude
  // and must not turn negative if a caller ever passes the series reversed.
  return Math.abs(last - first) / 3_600_000 + size / 3600;
}

/**
 * tickLabelFormat picks how much of an instant a tick has to state.
 *
 * A clock time alone only identifies a moment inside one day. Over a month,
 * ticks land days apart and every one of them reads like an afternoon hour, so
 * the axis has to carry the date itself rather than depending on a single
 * place where the clock happened to wrap.
 */
export function tickLabelFormat(span) {
  const hours = Number(span) || 0;
  if (hours <= 36) return 'clock';
  if (hours <= 24 * 8) return 'day-clock';
  return 'date';
}

/** tickLabel renders one x-axis tick at the granularity its window needs. */
export function tickLabel(value, span) {
  const format = tickLabelFormat(span);
  const match = String(value || '').match(/^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})/);
  if (!match) return String(value || '');
  const [, , month, day, hour, minute] = match;
  if (format === 'clock') return `${hour}:${minute}`;
  if (format === 'date') return `${month}-${day}`;
  return `${month}-${day} ${hour}:00`;
}

/** axisTop rounds a scale's maximum up to a number a reader can divide. */
export function axisTop(max) {
  const value = Number(max) || 0;
  if (value <= 0) return 1;
  const magnitude = Math.pow(10, Math.floor(Math.log10(value)));
  for (const step of [1, 1.25, 1.5, 2, 2.5, 3, 3.5, 4, 5, 7.5, 10]) {
    if (value <= step * magnitude) return step * magnitude;
  }
  return 10 * magnitude;
}

/**
 * axisTopFor picks a scale for one panel.
 *
 * Throughput fits its maximum: those series are well behaved. Latency does not
 * — one 60-second stall would flatten every ordinary round into the baseline —
 * so it scales to p90 and lets the rare spike clip, which is why the renderer
 * marks clipped points instead of hiding them.
 */
export function axisTopFor(kind, values) {
  const numbers = (values || []).filter(v => Number.isFinite(v) && v > 0).sort((a, b) => a - b);
  if (!numbers.length) return 1;
  if (kind !== 'ttft') return axisTop(numbers[numbers.length - 1]);
  // Latency is scaled so a few genuine stalls clip and get marked, but the
  // ceiling stays near the data instead of quadrupling for one outlier. Both
  // bounds matter: the median must leave the baseline, and the ceiling must not
  // clip so much that the line reads as broken.
  const median = numbers[Math.floor(numbers.length / 2)];
  const target = Math.max(numbers[Math.min(numbers.length - 1, Math.floor(numbers.length * 0.9))] * 1.6, median * 3);
  return axisTop(Math.max(Math.min(target, numbers[numbers.length - 1] * 2), 1));
}

/** axisLabel renders a tick, keeping halves honest: 12.5, never 13. */
export function axisLabel(value) {
  const n = Number(value) || 0;
  return Number.isInteger(n) ? String(n) : String(Math.round(n * 10) / 10);
}

/** axisTicks is the three gridlines a panel draws. */
export function axisTicks(top) {
  return [top, top / 2, 0];
}

/**
 * segments splits a series into runs of consecutive points, breaking wherever
 * a value is missing. A gap must not be bridged: joining across it would draw
 * a slope through hours in which nothing was served.
 *
 * A run of one point is returned too, not discarded. It is a real reading
 * between two gaps — in a quiet hour most buckets look like that — and a
 * renderer that could only draw polylines would silently drop every such
 * measurement while the volume bars beside it stayed visible. Returning it
 * lets the renderer draw a dot instead of a line.
 */
export function segments(values) {
  const runs = [];
  let run = [];
  const flush = () => {
    if (run.length) runs.push(run);
    run = [];
  };
  (values || []).forEach((value, index) => {
    if (value === null || value === undefined || !Number.isFinite(value)) {
      flush();
      return;
    }
    run.push({index, value});
  });
  flush();
  return runs;
}

/** isClipped reports whether a point rises above the panel's scale. */
export function isClipped(value, top) {
  return Number.isFinite(value) && Number.isFinite(top) && top > 0 && value > top;
}

/** rateSeries reads the throughput line from a board's series. */
export function rateSeries(series) {
  return (series || []).map(slot => (Number(slot?.rounds) > 0 ? Number(slot?.weighted) || 0 : null));
}

/** medianRateSeries reads the median round rate; a round without a window has none. */
export function medianRateSeries(series) {
  return (series || []).map(slot => (Number(slot?.rounds) > 0 ? Number(slot?.p50Rate) || 0 : null));
}

/** tokenBars reads bucket volume in thousands of tokens. */
export function tokenBars(series) {
  return (series || []).map(slot => (Number(slot?.tokens) || 0) / 1000);
}

/** waitSeries reads a latency line in seconds; 0 means unmeasured, so it breaks. */
export function waitSeries(series, percentile) {
  return (series || []).map(slot => {
    if (!(Number(slot?.rounds) > 0)) return null;
    const ms = Number(slot?.[percentile]) || 0;
    return ms > 0 ? ms / 1000 : null;
  });
}

/** roundBars reads bucket volume in rounds. */
export function roundBars(series) {
  return (series || []).map(slot => Number(slot?.rounds) || 0);
}

/**
 * xTicks chooses which buckets get a label, so the axis never collides.
 *
 * It also returns an anchor: labels repeat a clock time, so a 24h window that
 * starts at 09:10 labels a 03:10 tick, and the reader needs the day once to
 * place it. The anchor is the first tick whose hour is below the previous
 * tick's, i.e. where the date turned over.
 */
export function xTicks(series, limit) {
  const slots = series || [];
  const max = Math.max(1, Number(limit) || 5);
  if (slots.length === 0) return {indices: [], midnight: -1};
  const step = Math.max(1, Math.round(slots.length / max));
  const indices = [];
  for (let index = 0; index < slots.length; index += step) indices.push(index);
  let midnight = -1;
  let previousHour = -1;
  for (const index of indices) {
    const hour = Number(bucketStamp(slots[index]?.at).slice(0, 2));
    if (previousHour >= 0 && hour < previousHour && midnight < 0) midnight = index;
    previousHour = hour;
  }
  return {indices, midnight};
}

/**
 * timelineEmpty explains an absent timeline. A window with no traffic and a
 * proxy that recorded nothing read the same on the page unless it says which.
 */
export function timelineEmpty(board) {
  if (!board) return '';
  const lines = Number(board.lines) || 0;
  if (lines > 0) return 'No rounds in this window. Pick a wider one.';
  return 'The proxy appends one line per round; the first proxied request creates it.';
}

const SVG_NS = 'http://www.w3.org/2000/svg';

function svg(tag, attrs) {
  const el = document.createElementNS(SVG_NS, tag);
  for (const [key, value] of Object.entries(attrs || {})) el.setAttribute(key, value);
  return el;
}

/**
 * renderTimeline draws one panel into host.
 *
 * Layout is responsive by construction: the viewBox is built from the host's
 * measured width, so the same markup works on a phone and on a desk without a
 * second layout.
 */
export function renderTimeline(host, panel) {
  if (!host) return;
  const series = panel.series || [];
  const width = Math.max(260, Math.round(host.clientWidth || host.getBoundingClientRect().width || 260));
  const compact = width < 420;
  const height = panel.tall ? (compact ? 96 : 132) : (compact ? 62 : 84);
  const left = compact ? 30 : 38;
  const right = 6;
  const top = 6;
  const bottom = 16;
  const plotWidth = Math.max(1, width - left - right);
  const plotHeight = Math.max(1, height - top - bottom);

  host.replaceChildren();
  if (!series.length) {
    const note = document.createElement('p');
    note.className = 'tl-empty';
    note.textContent = panel.emptyNote || 'No rounds in this window.';
    host.append(note);
    return;
  }

  const x = index => left + (series.length === 1 ? plotWidth / 2 : (plotWidth * index) / (series.length - 1));
  // A panel with no line has only its bars to scale against; deriving the axis
  // from the (empty) line list would pin it to 1 and squash every bar. The bars
  // and the gridlines then share one scale, which is what makes a bar's height
  // readable off the axis.
  const scale = panel.lines.length
    ? axisTopFor(panel.kind, panel.lines.flatMap(line => line.values))
    : axisTop(Math.max(0, ...(panel.bars || [0]), 0));
  const y = value => top + plotHeight - (Math.max(0, Math.min(value, scale)) / scale) * plotHeight;

  // Bars are only readable off the left axis when that axis is theirs. In a
  // mixed panel the axis measures the line (tok/s) while the bars measure
  // volume (ktok), so drawing them on the line's scale would compress every
  // bar against a number it does not mean — 500 tokens against a 500 tok/s
  // axis is 1% of the plot, which reads as "no traffic". A mixed panel scales
  // its bars on their own values; a bar-only panel keeps the shared mapping.
  const barTop = panel.lines.length
    ? axisTop(Math.max(0, ...(panel.bars || []), 0))
    : scale;
  const barY = value => top + plotHeight - (Math.max(0, Math.min(value, barTop)) / (barTop || 1)) * plotHeight;

  const root = svg('svg', {
    viewBox: `0 0 ${width} ${height}`,
    role: 'img',
    'aria-label': panel.label,
  });

  const clipID = `tl-clip-${panel.kind}`;
  const defs = svg('defs');
  const clip = svg('clipPath', {id: clipID});
  clip.append(svg('rect', {x: left, y: top - 2, width: plotWidth, height: plotHeight + 2}));
  defs.append(clip);
  root.append(defs);

  for (const tick of axisTicks(scale)) {
    const tickY = top + plotHeight - (tick / scale) * plotHeight;
    root.append(svg('line', {
      x1: left, y1: tickY, x2: left + plotWidth, y2: tickY,
      stroke: tick === 0 ? '#c9c9c9' : '#eeeeee', 'stroke-width': 1,
    }));
    const label = svg('text', {
      x: left - 5, y: tickY + 3, 'text-anchor': 'end', 'font-size': compact ? 8 : 9, fill: '#8c959f',
    });
    label.textContent = axisLabel(tick);
    root.append(label);
  }

  if (panel.bars) {
    const barWidth = Math.max(1.2, (plotWidth / series.length) * 0.62);
    // barsShareAxis is what a render test can read back: true only when the
    // left axis is the bars' own scale.
    const barsShareAxis = !panel.lines.length;
    panel.bars.forEach((value, index) => {
      if (!(value > 0)) return;
      const topY = barY(value);
      root.append(svg('rect', {
        'clip-path': `url(#${clipID})`,
        x: x(index) - barWidth / 2, y: topY,
        width: barWidth, height: Math.max(1, top + plotHeight - topY),
        fill: panel.barColor || '#cfe3f7',
        'data-tl-bars-share-axis': barsShareAxis ? '1' : '0',
      }));
    });
  }

  for (const line of panel.lines) {
    for (const run of segments(line.values)) {
      if (run.length === 1) {
        // A reading with empty buckets on both sides: draw the measurement
        // itself. No line exists to draw, and omitting it would hide a round
        // that the volume bars beside it still show.
        const point = run[0];
        root.append(svg('circle', {
          'clip-path': `url(#${clipID})`,
          cx: x(point.index).toFixed(1), cy: y(point.value).toFixed(1),
          r: Math.max(1.8, (line.width || 2) * 1.1),
          fill: line.color,
          'data-tl-isolated': '1',
        }));
        continue;
      }
      const points = run.map(point => `${x(point.index).toFixed(1)} ${y(point.value).toFixed(1)}`).join('L');
      root.append(svg('path', {
        'clip-path': `url(#${clipID})`,
        d: `M${points}`,
        fill: 'none',
        stroke: line.color,
        'stroke-width': line.width || 2,
        'stroke-linejoin': 'round',
        'stroke-linecap': 'round',
        ...(line.dash ? {'stroke-dasharray': line.dash} : {}),
      }));
    }
    // Clipped peaks get a triangle: a point above the scale is a real reading,
    // so it must read as "went higher", not as a silently truncated line.
    line.values.forEach((value, index) => {
      if (!isClipped(value, scale)) return;
      const cx = x(index);
      root.append(svg('path', {
        d: `M${(cx - 2.4).toFixed(1)} ${top + 3.6}L${(cx + 2.4).toFixed(1)} ${top + 3.6}L${cx.toFixed(1)} ${top}Z`,
        fill: line.color,
      }));
    });
  }

  const span = spanHours(series, panel.bucketSeconds);
  const ticks = xTicks(series, compact ? 4 : 6);
  // A multi-day axis states the date on every tick, so "11-18" and "11-23" read
  // as days apart instead of as two afternoons.
  const clockAxis = tickLabelFormat(span) === 'clock';
  ticks.indices.forEach(index => {
    const label = svg('text', {
      x: x(index), y: height - 3,
      // The first and last labels would otherwise hang past the plot; the ends
      // are anchored inward and the rest stay centred.
      'text-anchor': index === 0 ? 'start' : (index === series.length - 1 ? 'end' : 'middle'),
      'font-size': compact ? 8 : 9, fill: '#8c959f',
    });
    label.textContent = tickLabel(series[index]?.at, span);
    root.append(label);
  });
  if (clockAxis && ticks.midnight >= 0) {
    // On a clock axis the date appears once, where the clock wrapped; without
    // it a 24h axis reads as times repeating within one day.
    const day = String(series[ticks.midnight]?.at || '').slice(5, 10);
    const label = svg('text', {
      x: x(ticks.midnight) + (compact ? 15 : 18), y: height - 3, 'text-anchor': 'start',
      'font-size': compact ? 8 : 9, fill: '#8c959f', 'font-weight': 600,
    });
    label.textContent = day;
    root.append(label);
  }

  host.append(root);
}
