import {test} from 'node:test';
import assert from 'node:assert/strict';
import {parseEditorURL, parseStatsURL, editorSearch, previewFileIndex} from '../config_web/url-state.mjs';

test('round-trips preview + runner + file', () => {
  const search = editorSearch({tab: 'preview', runner: 'codex', file: 'llm-proxy-codex.json'});
  assert.equal(search, '?tab=preview&runner=codex&file=llm-proxy-codex.json');
  assert.deepEqual(parseEditorURL(search), {tab: 'preview', runner: 'codex', file: 'llm-proxy-codex.json', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.deepEqual(parseEditorURL(search.slice(1)), {tab: 'preview', runner: 'codex', file: 'llm-proxy-codex.json', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

test('invalid tab and runner fall back to defaults', () => {
  assert.deepEqual(parseEditorURL('?tab=nope&runner=claude&file=x'), {tab: 'models', runner: 'dsh', file: 'x', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.deepEqual(parseEditorURL(''), {tab: 'models', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

test('omits runner and file unless tab is preview', () => {
  assert.equal(editorSearch({tab: 'models', runner: 'codex', file: 'llm-proxy-codex.json'}), '');
  assert.equal(editorSearch({tab: 'raw', runner: 'codex', file: 'x.json'}), '?tab=raw');
  assert.equal(editorSearch({tab: 'preview', runner: 'dsh', file: ''}), '?tab=preview');
  assert.equal(editorSearch({tab: 'preview', runner: 'grok', file: 'llm-proxy-grok.toml'}), '?tab=preview&runner=grok&file=llm-proxy-grok.toml');
});

test('preview file is selected by name, not index', () => {
  const files = [{name: 'llm-proxy-codex.toml'}, {name: 'llm-proxy-codex.json'}];
  assert.equal(previewFileIndex(files, 'llm-proxy-codex.json'), 1);
  assert.equal(previewFileIndex(files, 'missing'), 0);
  assert.equal(previewFileIndex([], 'llm-proxy-codex.json'), 0);
});

test('models tab carries model and edit=json', () => {
  const search = editorSearch({tab: 'models', model: 'grok-4.6', edit: 'json'});
  assert.equal(search, '?model=grok-4.6&edit=json');
  assert.deepEqual(parseEditorURL(search), {tab: 'models', runner: 'dsh', file: '', model: 'grok-4.6', edit: 'json', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'models', model: 'grok-4.6'}), '?model=grok-4.6');
  assert.deepEqual(parseEditorURL('?model=grok-4.6'), {tab: 'models', runner: 'dsh', file: '', model: 'grok-4.6', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

test('edit only accepts json, other tabs drop model and edit', () => {
  assert.equal(editorSearch({tab: 'models', edit: 'form'}), '');
  assert.equal(editorSearch({tab: 'preview', model: 'grok-4.6', edit: 'json'}), '?tab=preview');
  assert.equal(editorSearch({tab: 'raw', model: 'grok-4.6', edit: 'json'}), '?tab=raw');
  assert.equal(editorSearch({tab: 'providers', model: 'grok-4.6'}), '?tab=providers');
  assert.deepEqual(parseEditorURL('?tab=preview&model=grok-4.6&edit=json&runner=grok'), {tab: 'preview', runner: 'grok', file: '', model: 'grok-4.6', edit: 'json', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.deepEqual(parseEditorURL('?edit=form'), {tab: 'models', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

// The sync picker is deep-linkable: ?diff=1 opens the panel for the selected
// preview file, and every other tab drops the flag.
test('preview tab carries diff=1 only', () => {
  const search = editorSearch({tab: 'preview', file: 'llm-proxy-dsh.yaml', diff: '1'});
  assert.equal(search, '?tab=preview&file=llm-proxy-dsh.yaml&diff=1');
  assert.deepEqual(parseEditorURL(search), {tab: 'preview', runner: 'dsh', file: 'llm-proxy-dsh.yaml', model: '', edit: '', diff: '1', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'preview', file: 'llm-proxy-dsh.yaml'}), '?tab=preview&file=llm-proxy-dsh.yaml');
  assert.equal(editorSearch({tab: 'preview', file: 'llm-proxy-dsh.yaml', diff: '0'}), '?tab=preview&file=llm-proxy-dsh.yaml');
  assert.equal(editorSearch({tab: 'models', diff: '1'}), '');
  assert.equal(editorSearch({tab: 'preview', runner: 'grok', file: 'llm-proxy-grok.toml', diff: '1'}), '?tab=preview&runner=grok&file=llm-proxy-grok.toml&diff=1');
  assert.deepEqual(parseEditorURL('?diff=1'), {tab: 'models', runner: 'dsh', file: '', model: '', edit: '', diff: '1', provider: '', window: '', groupBy: '', statsRunner: ''});
});

// The compare tab is deep-linkable too, but its runner is one of the catalog
// kinds, so a preview runner must not leak into it.
test('compare tab carries the catalog runner', () => {
  const search = editorSearch({tab: 'compare', runner: 'grok'});
  assert.equal(search, '?tab=compare&runner=grok');
  assert.deepEqual(parseEditorURL(search), {tab: 'compare', runner: 'grok', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'compare', runner: 'commandcode'}), '?tab=compare&runner=commandcode');
  assert.deepEqual(parseEditorURL('?tab=compare'), {tab: 'compare', runner: 'codex', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.deepEqual(parseEditorURL('?tab=compare&runner=dsh'), {tab: 'compare', runner: 'codex', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.deepEqual(parseEditorURL('?tab=preview&runner=commandcode'), {tab: 'preview', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'compare', runner: 'dsh'}), '?tab=compare&runner=codex');
  assert.equal(editorSearch({tab: 'compare', runner: 'grok', file: 'x.json', diff: '1'}), '?tab=compare&runner=grok');
});

// A probed http-proxy provider is deep-linkable too: it replaces the runner, so
// the two never reach the same URL.
test('compare tab carries a probed provider instead of a runner', () => {
  const search = editorSearch({tab: 'compare', provider: 'gateway', runner: 'grok'});
  assert.equal(search, '?tab=compare&provider=gateway');
  assert.deepEqual(parseEditorURL(search), {tab: 'compare', runner: 'codex', file: '', model: '', edit: '', diff: '', provider: 'gateway', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'compare', provider: 'gateway', file: 'x.json'}), '?tab=compare&provider=gateway');
  assert.equal(editorSearch({tab: 'models', provider: 'gateway'}), '');
  assert.equal(editorSearch({tab: 'preview', provider: 'gateway'}), '?tab=preview');
  assert.deepEqual(parseEditorURL('?provider=gateway'), {tab: 'models', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

test('stats tab carries the window and grouping it reads', () => {
  assert.equal(editorSearch({tab: 'stats'}), '?tab=stats');
  assert.equal(editorSearch({tab: 'stats', window: '7d', groupBy: 'provider'}), '?tab=stats&window=7d&groupBy=provider');
  // Defaults stay out of the URL so the bare link is the common one, and the
  // preview runner's default never leaks in.
  assert.equal(editorSearch({tab: 'stats', window: '24h', groupBy: 'provider-model'}), '?tab=stats');
  assert.equal(editorSearch({tab: 'stats', runner: 'dsh'}), '?tab=stats');
  assert.equal(editorSearch({tab: 'stats', statsRunner: 'grok'}), '?tab=stats&runner=grok');
  assert.equal(parseEditorURL('?tab=stats&runner=grok').statsRunner, 'grok');
  assert.deepEqual(parseEditorURL('?tab=stats&window=30d&groupBy=account'), {tab: 'stats', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '30d', groupBy: 'account', statsRunner: ''});
  // A stats deep link must not leak the other tabs' controls.
  assert.deepEqual(parseEditorURL('?tab=stats'), {tab: 'stats', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
});

test('stats controls are dropped on other tabs', () => {
  assert.deepEqual(parseEditorURL('?window=7d&groupBy=account'), {tab: 'models', runner: 'dsh', file: '', model: '', edit: '', diff: '', provider: '', window: '', groupBy: '', statsRunner: ''});
  assert.equal(editorSearch({tab: 'models', window: '7d', groupBy: 'account'}), '');
});

test('parseStatsURL keeps the board controls without a tab parameter', () => {
  // The read-only board has no tabs, so its links carry no tab. Reading them as
  // an editor URL would default to "models" and discard window/groupBy.
  const state = parseStatsURL('?window=1h&groupBy=account&runner=dsh');
  assert.equal(state.tab, 'stats');
  assert.equal(state.window, '1h');
  assert.equal(state.groupBy, 'account');
  assert.equal(state.statsRunner, 'dsh');
});

test('parseStatsURL defaults the controls rather than inventing them', () => {
  const state = parseStatsURL('');
  assert.equal(state.tab, 'stats');
  assert.equal(state.window, '');
  assert.equal(state.groupBy, '');
  assert.equal(state.statsRunner, '');
});

test('stats tab carries the user grouping', () => {
  // A by-user board is a link someone shares ("who used this window"), so the
  // grouping has to survive the round trip like the other two.
  assert.equal(editorSearch({tab: 'stats', groupBy: 'user'}), '?tab=stats&groupBy=user');
  assert.equal(parseEditorURL('?tab=stats&groupBy=user').groupBy, 'user');
  assert.equal(parseStatsURL('?groupBy=user').groupBy, 'user');

  // This parse is deliberately not a validator: it reports what the URL says,
  // and the panel's allowlist (applyStatsState) is what refuses an unknown
  // grouping before it becomes a request. Asserting the pass-through keeps that
  // division of labour visible instead of implying a check that is not here.
  assert.equal(parseStatsURL('?groupBy=users').groupBy, 'users');
});
