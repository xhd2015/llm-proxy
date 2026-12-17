import {webPath} from './asset-base.mjs';
import {
  bucketCountLine, medianRateSeries, rateSeries, renderTimeline, roundBars,
  timelineEmpty, tokenBars, waitSeries,
} from './stats-timeline.mjs';
import {healthSeriesFor, renderHealthStrip} from './stats-health.mjs';
import {
  accountLabel, filterGroups, hasRows, kfmt, latency, latencyPair, providerLine,
  isUnattributed, rate, rateCeiling, ratePercent, readAtLine, runnerLabel, seconds,
  sharePercent, sparkBars, streamingNote, ttftNote, UNATTRIBUTED_USER, userLabel,
} from './stats-view.mjs';

// The Stats tab renders one already-aggregated board. Nothing here writes: the
// dashboard describes what the proxy did, so it never touches the draft or the
// Save path.

const $ = (id) => document.getElementById(id);
const node = (tag, content, className) => {
  const el = document.createElement(tag);
  if (content !== undefined) el.textContent = content;
  if (className) el.className = className;
  return el;
};

let board = null;
let loading = false;
let error = '';
let token = 0;
// window and groupBy go to the server (they change what is read); the search
// box is applied here (it only hides rows already on the page).
let windowName = '24h';
let groupName = 'provider-model';
let runnerName = '';
let query = '';
let panelBound = false;
// onChange lets the editor write the panel's state into the URL without this
// module importing the editor's routing.
let onChange = () => {};

/** statsState is the deep-linkable slice of the panel.
 *
 * window, groupBy, and runner all change what the server aggregates, so they
 * are shareable. The search box only hides rows already on the page.
 */
export function statsState() {
  return {window: windowName, groupBy: groupName, runner: runnerName, q: query};
}

/** setStatsChangeHandler is called whenever a server-side control changes. */
export function setStatsChangeHandler(handler) {
  onChange = typeof handler === 'function' ? handler : () => {};
}

/** applyStatsState restores a deep link before the first fetch. */
export function applyStatsState(value) {
  if (!value) return;
  if (['1h', '24h', '7d', '30d'].includes(value.window)) windowName = value.window;
  if (['provider-model', 'provider', 'account', 'user'].includes(value.groupBy)) groupName = value.groupBy;
  // The stats tab has its own runner vocabulary (every runner the window saw,
  // including an empty "all"), so it reads statsRunner rather than the preview
  // runner that parseEditorURL also returns.
  runnerName = value.statsRunner || '';
  query = value.q || '';
}

/** openStatsPanel loads once per activation; a re-render must not refetch. */
export function openStatsPanel() {
  bindPanel();
  if (!board && !loading) void load();
  render();
}

/** refreshStats forces a reload, for the Refresh button. */
export async function refreshStats() {
  await load();
}

async function load() {
  const mine = ++token;
  loading = true;
  error = '';
  render();
  try {
    const response = await fetch(webPath('api/stats'), {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      // The runner filter changes the aggregate itself (KPI, groups, recent),
      // so it travels with the request like the other two controls.
      body: JSON.stringify({window: windowName, groupBy: groupName, runner: runnerName}),
    });
    if (!response.ok) {
      const detail = await response.json().catch(() => ({}));
      throw new Error(detail.error || `stats request failed (${response.status})`);
    }
    const value = await response.json();
    if (mine !== token) return; // a newer request won
    board = value;
  } catch (err) {
    if (mine !== token) return;
    error = err.message;
  } finally {
    if (mine === token) {
      loading = false;
      render();
    }
  }
}

function bindPanel() {
  if (panelBound) return;
  panelBound = true;
  $('stats-window').onclick = (event) => {
    const button = event.target.closest('button[data-window]');
    if (!button) return;
    windowName = button.dataset.window;
    onChange();
    void load();
  };
  $('stats-group').onchange = () => {
    groupName = $('stats-group').value;
    onChange();
    void load();
  };
  $('stats-runner').onchange = () => {
    runnerName = $('stats-runner').value;
    onChange();
    void load();
  };
  $('stats-search').oninput = () => {
    query = $('stats-search').value;
    render();
  };
  const refresh = () => {
    if (!loading) void load();
  };
  $('stats-refresh').onclick = refresh;
  $('stats-empty-refresh').onclick = refresh;
}

function render() {
  $('stats-window').querySelectorAll('button[data-window]').forEach((button) => {
    button.setAttribute('aria-pressed', String(button.dataset.window === windowName));
  });
  $('stats-group').value = groupName;
  $('stats-runner').value = runnerName;
  $('stats-refresh').disabled = loading;
  $('stats-status').textContent = loading ? 'Reading the stats files…' : error ? error : board ? readAtLine(board) : '';
  $('stats-status').className = error ? 'stats-status error' : 'stats-status';

  renderRunnerOptions();
  // The KPI cards and the tables are a fixed skeleton in index.html: only the
  // dynamic lists are replaced, so a first render before data arrives must not
  // wipe the containers the later render fills.
  if (error) {
    clearLists();
    $('stats-empty').hidden = true;
    $('stats-body').hidden = true;
    return;
  }
  if (!board) {
    clearLists();
    $('stats-empty').hidden = true;
    $('stats-body').hidden = true;
    return;
  }
  renderKpis();
  const empty = !hasRows(board);
  $('stats-empty').hidden = !empty;
  $('stats-body').hidden = empty;
  if (empty) {
    clearLists();
    renderEmpty();
    return;
  }
  renderHealth();
  renderGroups(filterGroups(board.groups, query));
  drawTimeline();
  renderUsers();
  renderAccounts();
  renderRunners();
  renderRecent();
}

/**
 * buildTimeline describes the board's series as the panels the renderer draws.
 *
 * The board carries a series only when it is grouped by provider+model; the
 * other groupings have no single line to plot, so the card stays hidden rather
 * than showing an empty frame. Returns null when there is nothing to draw.
 */
function buildTimeline() {
  const series = Array.isArray(board.series) ? board.series : [];
  const card = $('stats-timeline-card');
  if (card) card.hidden = series.length === 0;
  if (!series.length) return null;
  const hint = $('stats-timeline-hint');
  if (hint) {
    // Say why the edge buckets can look low: they are clipped by the window, not
    // by a drop in traffic. The bucket count is one more than the nominal
    // window/size whenever the window starts or ends inside a bucket, and that
    // extra bucket is kept rather than trimmed so no round is dropped.
    const partial = series.filter(slot => slot.partial).length;
    // Say what is actually true of the edge buckets: they cover less time. Do
    // not infer lower traffic from that — a short bucket can be busier than a
    // full one, and the chart would then be blamed for a dip it did not cause.
    const edge = partial
      ? ' The first and last buckets each cover less than a full bucket of time, because the window starts and ends inside them.'
      : '';
    hint.textContent = `The selected window split into ${bucketCountLine(board.bucketSeconds, series.length)}. `
      + 'A rate is the bucket\u2019s tokens divided by its own streaming time; a bucket with no rounds '
      + `breaks the line instead of drawing a false zero.${edge}`;
  }
  return [
    {
      host: $('stats-timeline-rate'),
      series,
      kind: 'rate',
      label: 'throughput over the window',
      tall: true,
      lines: [
        {color: '#0969da', width: 2, values: rateSeries(series)},
        {color: '#79b8ff', width: 1.3, dash: '4 3', values: medianRateSeries(series)},
      ],
      bars: tokenBars(series),
      barColor: '#cfe3f7',
      emptyNote: timelineEmpty(board),
    },
    {
      host: $('stats-timeline-ttft'),
      series,
      kind: 'ttft',
      label: 'first token latency over the window',
      lines: [
        {color: '#d4a72c', width: 1.4, values: waitSeries(series, 'firstTokenP95')},
        {color: '#cf222e', width: 2, values: waitSeries(series, 'firstTokenP50')},
      ],
      emptyNote: timelineEmpty(board),
    },
    {
      host: $('stats-timeline-rounds'),
      series,
      kind: 'rounds',
      label: 'round volume over the window',
      lines: [],
      bars: roundBars(series),
      barColor: '#7fae7f',
      emptyNote: timelineEmpty(board),
    },
  ];
}

/**
 * drawTimeline renders every panel from the current board. It is separate from
 * buildTimeline so a resize can redraw without re-aggregating or refetching.
 */
function drawTimeline() {
  const panels = buildTimeline();
  for (const panel of panels || []) renderTimeline(panel.host, panel);
}

/** redrawStatsTimeline re-renders the timeline at the current width. */
export function redrawStatsTimeline() {
  if (board) drawTimeline();
}

/** clearLists drops the rendered rows without touching the static skeleton. */
function clearLists() {
  for (const id of ['stats-groups', 'stats-users', 'stats-accounts', 'stats-runners', 'stats-recent', 'stats-health-rows']) {
    const host = $(id);
    if (host) host.replaceChildren();
  }
  $('stats-users-card').hidden = true;
  $('stats-accounts-card').hidden = true;
  $('stats-recent-card').hidden = true;
  // The health card hides with the rest: a stale strip beside an error message
  // would describe a window the page is no longer showing.
  $('stats-health-card').hidden = true;
}

function renderRunnerOptions() {
  const select = $('stats-runner');
  const current = runnerName;
  // The server reports every runner in the window (runnerOptions), not only the
  // filtered ones, so selecting one keeps the others selectable.
  const names = new Set(['']);
  for (const name of board?.runnerOptions || []) names.add(name || '');
  names.add(current);
  const options = [node('option', 'all runners')];
  options[0].value = '';
  for (const name of [...names].sort()) {
    if (!name) continue;
    const option = node('option', name);
    option.value = name;
    options.push(option);
  }
  select.replaceChildren(...options);
  select.value = names.has(current) ? current : '';
  if (select.value !== runnerName) {
    // The chosen runner disappeared from this window: fall back to all rather
    // than filtering everything out and reporting an empty board.
    runnerName = select.value;
  }
}

function renderKpis() {
  const totals = board.totals || {};
  $('stats-rounds').textContent = (Number(totals.rounds) || 0).toLocaleString();
  $('stats-rounds-note').textContent = streamingNote(totals, board.attributed);
  $('stats-tokens').textContent = kfmt(totals.tokens);
  $('stats-weighted').textContent = rate(totals.weighted);
  $('stats-p50').textContent = rate(totals.p50);
  $('stats-weighted-note').textContent = 'Σcount ÷ Σduration, all models';
  // The wait is shown under the rate it competes with, not as a fifth card:
  // a 4-up grid stays 2x2 on a phone.
  $('stats-firsttoken').textContent = latencyPair(totals.firstTokenP50, totals.firstTokenP95);
  $('stats-p50-note').textContent = `p50 across ${(Number(totals.streaming) || 0).toLocaleString()} streaming rounds`;
}

/**
 * renderHealth draws the provider strip and attaches each provider's timeline
 * slice to its row.
 *
 * The slice is attached here rather than fetched per row: the board carries one
 * HealthSeries per provider, and a row that looked it up by name would make the
 * renderer depend on the two lists agreeing by index.
 */
function renderHealth() {
  const rows = (board?.providerHealth || []).map((row) => ({
    ...row,
    healthSeries: healthSeriesFor(board, row.provider),
  }));
  renderHealthStrip({...board, providerHealth: rows});
}

function renderEmpty() {
  const notes = board.notes || [];
  let note;
  if (notes.length) {
    note = notes.join(' ');
  } else if (Number(board.lines) > 0) {
    // The files exist and were read; this window just holds nothing. Saying so
    // is the difference between "no traffic" and "wrong window".
    const lines = Number(board.lines) || 0;
    note = `The file holds ${lines.toLocaleString()} round${lines === 1 ? '' : 's'}, but none in this ${windowName} window. Pick a wider window.`;
  } else {
    note = 'The proxy appends one jsonl line per request round; the first proxied request creates it.';
  }
  $('stats-empty-note').textContent = note;
  $('stats-empty-path').textContent = board.dir || '';
}

function renderGroups(groups) {
  const ceiling = rateCeiling((board.groups || []).flatMap((group) => group.rows || []));
  const sections = groups.map((group) => {
    const section = node('section', undefined, 'stats-group');
    const head = node('header', undefined, 'stats-group-head');
    const meta = node('p', providerLine(group), 'stats-group-meta');
    if (Number(group.firstTokenP50) > 0) {
      // The separator rides inside the clause so the line reads as one thought.
      meta.append(node('span', ' · TTFT p50 ' + latency(group.firstTokenP50), 'stats-meta-extra'));
    }
    head.append(node('h3', group.provider), meta);
    const list = node('ul', undefined, 'stats-rows');
    for (const row of group.rows || []) list.append(modelRow(row, ceiling));
    section.append(head, list);
    return section;
  });
  if (!sections.length) {
    sections.push(node('p', 'No model matches the filter.', 'hint'));
  }
  $('stats-groups').replaceChildren(...sections);
}

function modelRow(row, ceiling) {
  const item = node('li', undefined, 'stats-row');

  const model = node('div', undefined, 'stats-model');
  model.append(node('span', row.model, 'stats-model-name'), node('span', `median token window ${seconds(row.medianWindowSeconds)}`, 'stats-model-sub'));

  const accounts = node('div', undefined, 'stats-accounts');
  const names = accountLabel(row);
  if (names.length) {
    for (const name of names) accounts.append(node('span', name, 'tag account'));
  } else {
    accounts.append(node('span', 'single credential', 'stats-none'));
  }

  // Users ride under the model name instead of joining the account chips. That
  // column is capped at 190px, and a second chip group there squeezes the model
  // name into one letter per line at the board's own width. A separate line
  // costs vertical space and nothing else.
  const userNames = userLabel(row);
  if (userNames.length) {
    const users = node('div', undefined, 'stats-users');
    users.append(node('span', 'users', 'stats-users-label'));
    for (const name of userNames) {
      const unattributed = name === UNATTRIBUTED_USER;
      users.append(node('span', name, unattributed ? 'tag stats-tag-unattr' : 'tag user'));
    }
    model.append(users);
  }

  const rounds = metric(String(row.rounds), 'rounds', 'stats-rounds-cell');
  const tokens = metric(kfmt(row.tokens), 'tokens', 'stats-tokens-cell');

  const rateCell = node('div', undefined, 'stats-rate');
  const bar = node('span', undefined, 'stats-bar');
  // The fill is the token-weighted rate; the marker is the median round, so a
  // bar much longer than its marker says "a few fast rounds carry this model".
  bar.title = `weighted ${rate(row.weighted)} tok/s · p50 ${rate(row.p50)} tok/s`;
  const fill = node('span', undefined, 'stats-bar-fill');
  fill.style.width = ratePercent(row.weighted, ceiling) + '%';
  const marker = node('span', undefined, 'stats-bar-marker');
  marker.style.left = ratePercent(row.p50, ceiling) + '%';
  bar.append(fill, marker);
  const number = node('span', undefined, 'stats-rate-number');
  number.append(document.createTextNode(rate(row.weighted)), node('i', 'tok/s'));
  rateCell.append(bar, number);

  const pcts = node('div', undefined, 'stats-pcts');
  pcts.append(node('b', rate(row.p50)), node('small', 'p50'), node('span', '/', 'stats-sep'), node('b', rate(row.p95)), node('small', 'p95'));

  const ttft = node('div', undefined, 'stats-metric stats-ttft');
  ttft.append(
    node('span', 'TTFT', 'stats-ttft-key'),
    node('b', latency(row.firstTokenP50)),
    node('span', '/', 'stats-sep'),
    node('b', latency(row.firstTokenP95), 'stats-muted'),
    node('small', 'p50/p95'),
  );
  // The note is the only thing on this row that says how much of the tail was
  // over budget, or that the provider could not be measured at all. Without it
  // "4.9s / 65.3s" reads as a healthy model with a fat tail.
  const note = ttftNote(row.health);
  if (note) {
    const measured = Number(row.health?.judged) || 0;
    const rounds = Number(row.health?.rounds) || 0;
    const unmeasured = rounds > 0 && measured === 0;
    const overBudget = measured > 0 && measured - (Number(row.health?.passed) || 0) > 0;
    const className = unmeasured || overBudget ? 'stats-ttft-note alert' : 'stats-ttft-note';
    ttft.append(node('span', note, className));
  }

  const spark = node('div', undefined, 'stats-spark');
  spark.append(sparkline(row.hourly));

  const runner = node('div', runnerLabel(row), 'stats-runner');

  item.append(model, accounts, rounds, tokens, rateCell, pcts, ttft, spark, runner);
  return item;
}

function metric(value, label, className) {
  const cell = node('div', undefined, 'stats-metric ' + (className || ''));
  cell.append(node('b', value), node('small', label));
  return cell;
}

function sparkline(values) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 104 22');
  svg.setAttribute('width', '104');
  svg.setAttribute('height', '22');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('class', 'stats-spark-svg');
  for (const bar of sparkBars(values)) {
    const rect = document.createElementNS('http://www.w3.org/2000/svg', 'rect');
    rect.setAttribute('x', String(bar.x));
    rect.setAttribute('y', String(bar.y));
    rect.setAttribute('width', String(bar.width));
    rect.setAttribute('height', String(bar.height));
    rect.setAttribute('rx', '0.5');
    svg.append(rect);
  }
  return svg;
}

/**
 * renderUsers draws the By user table.
 *
 * The card is always shown when there is data, even if every round is
 * unattributed: "nobody signed" is an answer, and hiding the card would leave a
 * reader unable to tell it apart from a board that cannot attribute at all. The
 * server has already ordered the rows and pinned (unattributed) last.
 */
function renderUsers() {
  const rows = board.users || [];
  $('stats-users-card').hidden = rows.length === 0;
  const total = Number(board?.totals?.tokens) || 0;
  const body = $('stats-users');
  body.replaceChildren(...rows.map((row) => {
    const tr = node('tr');
    if (isUnattributed(row)) tr.className = 'stats-row-unattr';

    const who = node('td');
    if (isUnattributed(row)) {
      // Dashed and unaccented: a real number, but not a person.
      who.append(node('span', row.user, 'tag stats-tag-unattr'));
      who.title = 'Rounds whose request carried no X-Llm-Proxy-User identity.';
    } else {
      who.append(node('span', row.user, 'tag user'));
    }

    const share = node('td', undefined, 'stats-num stats-share');
    const bar = node('span', undefined, 'stats-share-bar' + (isUnattributed(row) ? ' unattr' : ''));
    const fill = node('span', undefined, 'stats-share-fill');
    fill.style.width = sharePercent(row.tokens, total) + '%';
    bar.append(fill);
    share.append(bar, document.createTextNode(' ' + sharePercent(row.tokens, total) + '%'));

    tr.append(
      who,
      node('td', String(row.rounds), 'stats-num'),
      node('td', kfmt(row.tokens), 'stats-num'),
      share,
      node('td', rate(row.weighted), 'stats-num stats-strong'),
      percentileCell(row, 'stats-col-pct'),
      node('td', latency(row.firstTokenP50), 'stats-num stats-muted stats-col-ttft'),
      node('td', String(Number(row.sessions) || 0), 'stats-num stats-muted stats-col-sessions'),
    );
    return tr;
  }));
}

/** percentileCell renders p50 / p95 in one cell, shared by the two tables. */
function percentileCell(row, className) {
  const cell = node('td', undefined, 'stats-num ' + (className || ''));
  cell.append(
    node('b', rate(row.p50)),
    document.createTextNode(' / '),
    node('span', rate(row.p95), 'stats-muted'),
  );
  return cell;
}

function renderAccounts() {
  const rows = board.accounts || [];
  $('stats-accounts-card').hidden = rows.length === 0;
  const body = $('stats-accounts');
  body.replaceChildren(...rows.map((row) => {
    const tr = node('tr');
    tr.append(
      node('td', row.provider, 'stats-provider'),
      node('td', row.account || '—', 'stats-mono'),
      node('td', String(row.rounds), 'stats-num'),
      node('td', kfmt(row.tokens), 'stats-num'),
      node('td', rate(row.weighted), 'stats-num stats-strong'),
      node('td', rate(row.p95), 'stats-num stats-muted'),
    );
    return tr;
  }));
}

function renderRunners() {
  const rows = board.runners || [];
  $('stats-runners').replaceChildren(...rows.map((row) => {
    const name = row.runner || 'unknown';
    return node('span', `${name} · ${row.rounds}`, 'tag');
  }));
}

function renderRecent() {
  const rows = board.recent || [];
  $('stats-recent-card').hidden = rows.length === 0;
  const body = $('stats-recent');
  body.replaceChildren(...rows.map((row) => {
    const tr = node('tr');
    tr.append(
      node('td', clock(row.firstAt), 'stats-mono'),
      node('td', clock(row.lastAt), 'stats-mono'),
      node('td', String(row.count), 'stats-num'),
      node('td', rate(row.rate), 'stats-num'),
      node('td', latency(row.firstTokenMs), 'stats-num'),
      node('td', row.durationMs ? String(row.durationMs) : '—', 'stats-num stats-muted'),
      node('td', row.account || '—', 'stats-mono'),
      node('td', row.agentRunner || row['agent-runner'] || '—', 'stats-mono'),
      node('td', row.sessionId || row['session-id'] || '—', 'stats-mono stats-muted'),
      node('td', row.model, 'stats-model-cell'),
    );
    return tr;
  }));
}

/** clock reduces an RFC3339 stamp to its local clock time. */
function clock(value) {
  const match = /T(\d{2}:\d{2}:\d{2})/.exec(String(value || ''));
  return match ? match[1] : '—';
}
