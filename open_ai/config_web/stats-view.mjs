const THOUSAND = 1000;

/** kfmt abbreviates a token count the way the KPI cards show it. */
export function kfmt(value) {
  const n = Number(value) || 0;
  if (Math.abs(n) >= 1000 * THOUSAND) return trim(n / (1000 * THOUSAND)) + 'M';
  if (Math.abs(n) >= THOUSAND) return trim(n / THOUSAND) + 'k';
  return String(Math.round(n));
}

function trim(n) {
  // One decimal, dropped when it carries nothing: "926.8k", "1.5M", "1k".
  return String(Math.round(n * 10) / 10);
}

/** rate formats a tokens-per-second figure. Zero means "no window". */
export function rate(value) {
  const n = Number(value) || 0;
  return n > 0 ? String(Math.round(n)) : '—';
}

/** seconds formats a token window length. */
export function seconds(value) {
  const n = Number(value) || 0;
  if (n <= 0) return '—';
  return (Math.round(n * 10) / 10).toFixed(1) + 's';
}

/** latency renders a first-token wait in ms, switching to seconds above 1s. */
export function latency(value) {
  const n = Number(value) || 0;
  // 0 means "not measured", never a zero-length wait.
  if (n <= 0) return '—';
  if (n >= 1000) return (Math.round(n / 100) / 10).toFixed(1) + 's';
  return Math.round(n) + 'ms';
}

/** latencyPair renders the p50/p95 wait, or a dash when nothing measured one. */
export function latencyPair(p50, p95) {
  const a = Number(p50) || 0;
  const b = Number(p95) || 0;
  if (a <= 0) return '—';
  return latency(a) + ' / ' + latency(b);
}

/** ratePercent maps a rate onto the bar width, 0..100. */
export function ratePercent(value, ceiling) {
  const cap = Number(ceiling) || 0;
  const n = Number(value) || 0;
  // Without a scale there is no bar to draw; a zero-width one is honest.
  if (n <= 0 || cap <= 0) return 0;
  return Math.min(100, Math.round((n / cap) * 1000) / 10);
}

/** rateCeiling is the bar's scale: the fastest row, rounded up. */
export function rateCeiling(rows) {
  let max = 0;
  for (const row of rows || []) max = Math.max(max, Number(row?.weighted) || 0);
  if (max <= 0) return 1;
  // Round up to a round number so the bar lengths stay comparable between
  // renders instead of rescaling on every data point.
  const step = max > 200 ? 100 : max > 50 ? 50 : 10;
  return Math.ceil(max / step) * step;
}

/** sparkPath renders a histogram as SVG rect elements. */
export function sparkBars(values, {width = 104, height = 22} = {}) {
  const bins = Array.isArray(values) ? values : [];
  if (!bins.length) return [];
  const max = Math.max(...bins, 1);
  const binWidth = width / bins.length;
  const bars = [];
  bins.forEach((value, index) => {
    const n = Number(value) || 0;
    if (n <= 0) return;
    const h = Math.max(2, (n / max) * height);
    bars.push({
      x: round(index * binWidth + 0.8),
      y: round(height - h),
      width: round(Math.max(1.6, binWidth - 1.6)),
      height: round(h),
    });
  });
  return bars;
}

function round(n) {
  return Math.round(n * 10) / 10;
}

/**
 * formatCount renders a round count with its rate window note.
 *
 * attributed is passed separately from totals because it describes identity,
 * not streaming: "0 attributed" is what tells a reader the proxy accepted no
 * identities this window, which the other numbers cannot say.
 */
export function streamingNote(totals, attributed = 0) {
  const streaming = Number(totals?.streaming) || 0;
  const rounds = Number(totals?.rounds) || 0;
  const buffered = Math.max(0, rounds - streaming);
  if (!rounds) return 'no rounds in this window';
  const named = Number(attributed) || 0;
  const line = `${streaming.toLocaleString()} streaming · ${buffered} non-streaming`;
  return named > 0 ? `${line} · ${named.toLocaleString()} attributed` : line;
}

/** totalsLine is the small print under a provider's heading. */
export function providerLine(group) {
  const models = (group?.rows || []).length;
  const label = models === 1 ? 'model' : 'models';
  return `${models} ${label} · ${kfmt(group?.tokens)} tokens · weighted ${rate(group?.weighted)} tok/s`;
}

/** readAtLine is the "when was this read" strip under the toolbar. */
export function readAtLine(board) {
  const parts = [stamp(board?.readAt)];
  const files = Number(board?.files) || 0;
  if (files) parts.push(`${files} file${files === 1 ? '' : 's'}`);
  const lines = Number(board?.lines) || 0;
  if (lines) parts.push(`${lines.toLocaleString()} lines`);
  const skipped = Number(board?.skipped) || 0;
  if (skipped) parts.push(`${skipped} malformed line${skipped === 1 ? '' : 's'} skipped`);
  if (!files) parts.push('no stats files yet');
  return parts.join(' · ');
}

/** stamp renders the read instant as a clock, not a full timestamp. */
export function stamp(value) {
  const match = /T(\d{2}:\d{2}:\d{2})/.exec(String(value || ''));
  return match ? 'Read at ' + match[1] : 'Read at —';
}

/** accountLabel names the credential, or says the provider has only one. */
export function accountLabel(row) {
  const accounts = Array.isArray(row?.accounts) ? row.accounts.filter(Boolean) : [];
  if (accounts.length) return accounts;
  return row?.account ? [row.account] : [];
}

/**
 * userLabel names the identities that hit a row.
 *
 * The server sends the unattributed bucket as a real name, so this only has to
 * decide how a row with no identities at all reads: an empty list means the
 * field predates the by-user table, not that nobody used it.
 */
export function userLabel(row) {
  const users = Array.isArray(row?.users) ? row.users.filter(Boolean) : [];
  return users;
}

/** isUnattributed reports whether a by-user row stands for the signed-out rounds. */
export function isUnattributed(row) {
  return String(row?.user || '') === UNATTRIBUTED_USER;
}

/** UNATTRIBUTED_USER mirrors the server's key for rounds with no identity. */
export const UNATTRIBUTED_USER = '(unattributed)';

/** sharePercent is a row's token share of the whole window, 0..100. */
export function sharePercent(tokens, total) {
  const part = Number(tokens) || 0;
  const whole = Number(total) || 0;
  if (part <= 0 || whole <= 0) return 0;
  return Math.min(100, Math.round((part / whole) * 1000) / 10);
}

/** runnerLabel joins the agent runners a model served. */
export function runnerLabel(row) {
  const runners = Array.isArray(row?.runners) ? row.runners.filter(Boolean) : [];
  return runners.length ? runners.join(' · ') : 'unknown runner';
}

/** hasRows reports whether the board has anything to draw. */
export function hasRows(board) {
  return (Number(board?.totals?.rounds) || 0) > 0;
}

/** filterGroups applies the search box to the already-grouped board. */
export function filterGroups(groups, query) {
  const needle = String(query || '').trim().toLowerCase();
  if (!needle) return groups || [];
  const out = [];
  for (const group of groups || []) {
    const rows = (group.rows || []).filter((row) => matches(row, needle));
    if (rows.length || String(group.provider || '').toLowerCase().includes(needle)) {
      out.push({...group, rows});
    }
  }
  return out;
}

function matches(row, needle) {
  if (String(row?.model || '').toLowerCase().includes(needle)) return true;
  if (String(row?.provider || '').toLowerCase().includes(needle)) return true;
  const accounts = Array.isArray(row?.accounts) ? row.accounts : row?.account ? [row.account] : [];
  if (accounts.some((name) => String(name || '').toLowerCase().includes(needle))) return true;
  // A model row names its users, so "who used this" is answerable from the
  // same search box as "which model". Without this the box silently ignored
  // the user chips it renders.
  const users = Array.isArray(row?.users) ? row.users : [];
  return users.some((name) => String(name || '').toLowerCase().includes(needle));
}
