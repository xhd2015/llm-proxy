export const editorTabs = ['models', 'providers', 'stats', 'raw', 'preview', 'compare'];
export const editorRunners = ['dsh', 'codex', 'grok'];
// The compare tab reads agent-runner catalogs rather than previewing a DSH
// export, so its runner set is the catalog kinds, not the preview runners.
export const compareRunners = ['codex', 'grok', 'commandcode'];

export function parseEditorURL(search) {
  const query = String(search || '');
  const params = new URLSearchParams(query.startsWith('?') ? query.slice(1) : query);
  return parseEditorParams(params, editorTabs.includes(params.get('tab')) ? params.get('tab') : 'models');
}

/**
 * parseStatsURL reads the controls of the read-only board.
 *
 * The board is one page with one tab, so it never has to infer a tab from the
 * URL — and inferring one first would throw its window and grouping away,
 * because the editor only keeps those for tab=stats.
 */
export function parseStatsURL(search) {
  const query = String(search || '');
  const params = new URLSearchParams(query.startsWith('?') ? query.slice(1) : query);
  return parseEditorParams(params, 'stats');
}

function parseEditorParams(params, tab) {
  const runners = tab === 'compare' ? compareRunners : editorRunners;
  const runner = runners.includes(params.get('runner')) ? params.get('runner') : runners[0];
  const file = params.get('file') || '';
  const model = params.get('model') || '';
  const edit = params.get('edit') === 'json' ? 'json' : '';
  const diff = params.get('diff') === '1' ? '1' : '';
  // A probed provider is compared by endpoint, so the compare tab can carry one
  // instead of a catalog runner.
  const provider = tab === 'compare' ? params.get('provider') || '' : '';
  const window = tab === 'stats' ? params.get('window') || '' : '';
  const groupBy = tab === 'stats' ? params.get('groupBy') || '' : '';
  const statsRunner = tab === 'stats' ? params.get('runner') || '' : '';
  return {tab, runner, file, model, edit, diff, provider, window, groupBy, statsRunner};
}

export function editorSearch({tab = 'models', runner = 'dsh', provider = '', file = '', model = '', edit = '', diff = '', window = '', groupBy = '', statsRunner = ''} = {}) {
  const params = new URLSearchParams();
  if (tab && tab !== 'models') params.set('tab', tab);
  if (tab === 'models') {
    if (model) params.set('model', model);
    if (edit === 'json') params.set('edit', 'json');
  }
  if (tab === 'compare') {
    if (provider) params.set('provider', provider);
    else params.set('runner', compareRunners.includes(runner) ? runner : compareRunners[0]);
  }
  if (tab === 'preview') {
    if (runner && runner !== 'dsh') params.set('runner', runner);
    if (file) params.set('file', file);
    if (diff === '1') params.set('diff', '1');
  }
  // The Stats tab carries the two server-side controls, so a shared link opens
  // the same window and grouping. The runner filter and search box are local
  // and stay out of the URL.
  if (tab === 'stats') {
    if (window && window !== '24h') params.set('window', window);
    if (groupBy && groupBy !== 'provider-model') params.set('groupBy', groupBy);
    // The runner filter changes the aggregate on the server, so a shared link
    // must carry it too. It is its own parameter: the preview runner defaults to
    // dsh, which would otherwise leak into every stats link.
    if (statsRunner) params.set('runner', statsRunner);
  }
  const encoded = params.toString();
  return encoded ? '?' + encoded : '';
}

export function previewFileIndex(files, name) {
  if (!name || !Array.isArray(files)) return 0;
  const index = files.findIndex(file => file && file.name === name);
  return index >= 0 ? index : 0;
}
