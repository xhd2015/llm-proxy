import {createConfirmModal} from './confirm-modal.mjs';
import {bindOnDiskSave, jsonFoldingOptions, updateDiffOptions} from './editor-controls.mjs';
import {modelGroups, filterModelGroups, modelTitle} from './tree.mjs';
import {parseEditorURL, parseStatsURL, editorSearch, previewFileIndex} from './url-state.mjs';
import {modelRunSummary, modelRunNotice} from './model-run.mjs';
import {applyStatsState, openStatsPanel, redrawStatsTimeline, setStatsChangeHandler, statsState} from './stats-panel.mjs';
import {webPath} from './asset-base.mjs';

const $ = (id) => document.getElementById(id);
const confirmations = createConfirmModal($('confirm-dialog'), {fallbackFocus: () => document.querySelector('nav button[aria-pressed=true]')});
const confirmAction = confirmations.confirm;
// The same document serves the editor and the read-only stats board. The
// server marks the board with data-mode="stats"; everything below treats that
// as "no draft, no Save, no Monaco" rather than as a second application.
const statsMode = document.body.dataset.mode === 'stats';
// The board parses its own URL: the editor only keeps window/groupBy for
// tab=stats, so reading it as an editor page would discard them.
const initialUI = statsMode ? parseStatsURL(location.search) : parseEditorURL(location.search);
applyStatsState(initialUI);
if (statsMode) {
  document.documentElement.classList.add('stats-mode');
  // A read-only board is not a config editor, and it never reads /api/config,
  // so the editor's "Connecting…" placeholder would never be replaced. Set
  // both lines from what this page is and where its data comes from.
  document.title = 'llm-proxy · Stats';
  $('page-title').textContent = 'Stats';
  $('path').textContent = 'Read-only · per-round token statistics';
}
let text = '', saved = '', revision = '', tab = initialUI.tab, selected = 0, report = null;
let previewRunner = initialUI.runner, previewFile = 0, previewFileName = initialUI.file;
let editJSON = initialUI.edit === 'json';
let compareRunner = initialUI.tab === 'compare' ? initialUI.runner : 'codex';
// An http-proxy provider is compared instead of a runner when the URL names one.
let compareProvider = initialUI.tab === 'compare' ? initialUI.provider : '', compareLabel = '', compareProtocol = '';
const mergeNativeStorageKey = 'llm-proxy.merge-native';
function mergeNativeEnabled() {
  try { return localStorage.getItem(mergeNativeStorageKey) !== '0'; } catch { return true; }
}
let selectedVariant = -1, selectedProvider = -1;
const collapsedProviders = new Set(), expandedModels = new Set();
let generation = 0, timer, busy = false;
const fieldErrors = new Map();
const object = (value) => value !== null && typeof value === 'object' && !Array.isArray(value);
const node = (tag, content, className) => {
  const el = document.createElement(tag);
  if (content !== undefined) el.textContent = content;
  if (className) el.className = className;
  return el;
};
const button = (label, action, className) => {
  const el = node('button', label, className);
  el.onclick = action;
  return el;
};
function message(value) { $('message').textContent = value; }
function state() {
  $('status').textContent = busy ? 'Saving…' : text === saved ? 'Saved' : 'Unsaved changes';
  $('save').disabled = busy || text === saved || !report?.valid || fieldErrors.size > 0;
  $('copy').disabled = $('download').disabled = !report?.previews?.[previewRunner]?.content;
  renderPreview();
  $('reload').disabled = $('validate').disabled = busy;
  document.querySelector('main').inert = busy;
  document.querySelector('nav').inert = busy;
  syncURL();
}
// The timeline's viewBox is built from the host's measured width, and the Stats
// tab is hidden until it is opened, so a resize has to redraw it. One observer
// for the whole page: the panels all change width together.
let timelineResize, timelineResizeTimer;
if (typeof ResizeObserver === 'function') {
  timelineResize = new ResizeObserver(() => {
    clearTimeout(timelineResizeTimer);
    timelineResizeTimer = setTimeout(() => { if (tab === 'stats') redrawStatsTimeline(); }, 80);
  });
}
function observeTimeline() {
  const card = $('stats-timeline-card');
  if (card && timelineResize) timelineResize.observe(card);
}
function syncURL() {
  if (statsMode) {
    // The board is one document with three server-side controls; writing an
    // editor tab into the URL would misdescribe the page.
    const current = statsState();
    const params = new URLSearchParams();
    if (current.window && current.window !== '24h') params.set('window', current.window);
    if (current.groupBy && current.groupBy !== 'provider-model') params.set('groupBy', current.groupBy);
    if (current.runner) params.set('runner', current.runner);
    const encoded = params.toString();
    const next = location.pathname + (encoded ? '?' + encoded : '');
    if (next !== location.pathname + location.search) history.replaceState(null, '', next);
    return;
  }
  const file = tab === 'preview' ? (selectedPreviewFile()?.name || previewFileName) : '';
  const open = tab === 'models' ? openModelRoute() : null;
  const stats = tab === 'stats' ? statsState() : null;
  const search = editorSearch({tab, runner: tab === 'compare' ? compareRunner : previewRunner, provider: tab === 'compare' ? compareProvider : '', file, model: open?.name || '', edit: editJSON && tab === 'models' ? 'json' : '', diff: tab === 'preview' && syncOpen ? '1' : '', window: stats?.window || '', groupBy: stats?.groupBy || '', statsRunner: stats?.runner || ''});
  const next = location.pathname + search + location.hash;
  if (next !== location.pathname + location.search + location.hash) history.replaceState(null, '', next);
}
async function api(path, body) {
  const response = await fetch(webPath(`api/${path}`), {
    method: body === undefined ? 'GET' : 'POST',
    headers: body === undefined ? {} : {'Content-Type': 'application/json'},
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!response.ok) {
    const raw = await response.text();
    if (response.status === 422) {
      let value = null;
      try { value = JSON.parse(raw); } catch {}
      if (value && Array.isArray(value.diagnostics)) { showReport(value); throw new Error('Fix validation errors before saving.'); }
    }
    throw new Error(raw);
  }
  return response.json();
}
function previewFiles() {
  const preview = report?.previews?.[previewRunner];
  if (Array.isArray(preview?.files) && preview.files.length) return preview.files;
  return preview?.content ? [{name: `llm-proxy-${previewRunner}.${preview.format}`, format: preview.format, content: preview.content}] : [];
}
function selectedPreviewFile() {
  const files = previewFiles();
  previewFile = previewFileIndex(files, previewFileName);
  return files[previewFile];
}
function previewFileLabel(file) {
  if (file.targetState === 'missing') return file.name + ' · new';
  if (file.targetState === 'differ') return file.name + ' · changed';
  return file.name;
}
function showCatalogDiff(preview, file) {
  if (preview?.error || previewRunner !== 'codex' || file?.name !== 'llm-proxy-codex.json') return false;
  if (file.targetState === 'missing') return true;
  return file.targetState === 'differ' && typeof file.targetContent === 'string';
}
function catalogStatus(file) {
  if (previewRunner !== 'codex' || file?.name !== 'llm-proxy-codex.json') return '';
  if (file.targetState === 'missing') return `Not installed. Create writes ${file.targetPath}.`;
  if (file.targetState === 'same') return 'Installed file matches this preview.';
  if (file.targetState === 'differ' && typeof file.targetContent === 'string') return `Update will replace ${file.targetPath}.`;
  if (file.targetState === 'differ' && file.note) return file.note;
  return '';
}

// Editable diff state for fragment targets (the DSH settings block). The left
// pane is the preview; the right pane is the runner file and is editable, so
// Save writes exactly what the reader sees there. The submitted text is
// re-derived from the runner file by the server: the client never names a path.
let syncOpen = initialUI.diff === '1', syncData = null, syncToken = 0, syncPending = false;
let syncDirty = false, syncConflict = '';
const isFragmentFile = (file) => file?.targetKind === 'fragment';
// A compare-only target (Grok) has a located region but no Save: its [model.*]
// tables are shared with other tools, and the same model id can point at a
// different proxy in the file than in the export.
const isCompareOnly = (file) => isFragmentFile(file) && !file.targetEditable;
// syncWritable reports whether the editor may save this file, which is what
// decides if /api/diff (and so the editable panes) apply at all.
const syncWritable = (file) => isFragmentFile(file) && !!file.targetEditable;
function showFragmentDiff(file) {
  return syncOpen && tab === 'preview' && syncWritable(file) && !!syncData;
}
// showReadOnlyDiff renders both panes from the report: no /api/diff round trip
// and no hash, because nothing on this target can be written.
function showReadOnlyDiff(file) {
  return syncOpen && tab === 'preview' && isCompareOnly(file) && typeof file.targetContent === 'string';
}
// compareStatus explains a compare-only diff, leading with the shared keys that
// differ: that is the decision the reader actually has to make.
function compareStatus(file, preview) {
  if (!isCompareOnly(file)) return '';
  if (file.targetState === 'unreadable') return file.note || `Could not read ${file.targetPath}.`;
  if (file.targetState === 'missing') return file.note || `No [model.*] tables in ${file.targetPath}.`;
  const summary = modelRunSummary(file.targetPreview || preview, file.targetContent);
  const notice = `${modelRunNotice(summary)} · ${file.targetPath}`;
  if (!summary.different.length) return notice;
  return `${notice}\nshared keys differ: ${summary.different.join(', ')} — your file points these at another proxy, so this comparison is read-only.`;
}
function fragmentStatus(file) {
  if (!isFragmentFile(file) || isCompareOnly(file)) return '';
  if (file.targetState === 'unreadable') return file.note || `Could not read ${file.targetPath}.`;
  if (file.targetState === 'missing') return `Not in ${file.targetPath} yet; saving adds the block.`;
  if (file.targetState === 'same') return `Up to date with ${file.targetPath}.`;
  const count = file.targetChanges || 0;
  return `${count} ${count === 1 ? 'line differs' : 'lines differ'} from ${file.targetPath}.`;
}
// The pane the reader can edit: the Monaco model, or the textarea fallback when
// the editor bundle is unavailable.
function syncPaneValue() {
  if (syncData && diffEditor) return diffModified.getValue();
  return $('disk-text').value;
}
function syncSetDirty(value) {
  syncDirty = !!syncData && value !== (syncData.disk || '');
}
async function syncRefresh(prompt) {
  const file = selectedPreviewFile();
  if (syncDirty && (!prompt || confirmations.pending)) return;
  if (!syncOpen || !syncWritable(file)) {
    syncData = null;
    syncConflict = '';
    syncDirty = false;
    renderSyncPane();
    return;
  }
  if (syncDirty && prompt && !(await confirmAction({title: 'Reload on-disk file?', message: 'Discard the edits in the on-disk pane and reload the file?', confirmLabel: 'Discard and reload'}))) return;
  const token = ++syncToken;
  syncPending = true;
  renderSyncPane();
  api('diff', {text, runner: previewRunner, file: file.name, mergeNative: mergeNativeEnabled()}).then(value => {
    if (token !== syncToken) return;
    if (confirmations.pending && syncDirty) { syncPending = false; renderSyncPane(); return; }
    syncData = value;
    syncPending = false;
    syncConflict = '';
    syncDirty = false;
    if (diffEditor) {
      if (diffOriginal.getValue() !== (value.preview || '')) diffOriginal.setValue(value.preview || '');
      diffModified.setValue(value.disk || '');
    }
    $('disk-text').value = value.disk || '';
    state();
  }).catch(err => {
    if (token !== syncToken) return;
    syncData = null;
    syncPending = false;
    message(err.message);
    state();
  });
}
// renderSyncPane shows the label strip and keeps Save honest: enabled only when
// the pane differs from the file that was loaded and no conflict is pending.
function renderSyncPane() {
  const file = selectedPreviewFile();
  const strip = $('pane-strip');
  const show = tab === 'preview' && isFragmentFile(file) && syncOpen;
  if (!show) {
    strip.hidden = true;
    return;
  }
  strip.hidden = !!$('preview-diff').hidden && !!$('disk-text').hidden;
  const writable = syncWritable(file);
  $('pane-actions').hidden = !writable;
  $('pane-target').textContent = writable
    ? `${file.targetPath} · editable — only the ${file.targetKey} block is saved`
    : `${file.targetPath} · read-only — shared with other tools`;
  if (!writable) return;
  $('sync-save').disabled = busy || syncPending || !syncData || !syncDirty || !!syncConflict;
  $('sync-save').textContent = syncConflict ? 'Save blocked' : 'Save';
  $('sync-reload').disabled = busy || syncPending;
}
async function syncSave() {
  const file = selectedPreviewFile();
  if (busy || syncPending || !syncDirty || !syncWritable(file) || !isFragmentFile(file) || !syncData || syncConflict) return;
  const region = syncPaneValue();
  busy = true;
  state();
  try {
    const value = await api('sync', {text, runner: previewRunner, file: file.name, mergeNative: mergeNativeEnabled(), hash: syncData.target?.targetHash || '', region});
    syncDirty = false;
    const outcome = value.result === 'unchanged'
      ? 'No file changes.'
      : `Saved ${value.path}` + (value.backup ? `\nBackup: ${value.backup}` : '') + `\n${previewRunner.toUpperCase()} reloads its settings without a restart.`;
    message(outcome + (value.ignoredOutside ? `\nText outside the ${file.targetKey} entry was ignored.` : ''));
    await validate();
    syncRefresh(false);
  } catch (err) {
    // A stale revision means someone else wrote the file: block Save and tell
    // the reader to reload rather than overwriting their change.
    if (/changed on disk/.test(err.message)) {
      syncConflict = err.message;
      message(`${err.message}\nReload the file to continue; the edits in this pane will be discarded.`);
    } else {
      message(err.message);
    }
  } finally {
    busy = false;
    state();
  }
}
// mayDiscardSync guards every way out of the pane that would lose edits.
async function mayDiscardSync() {
  if (!syncDirty) return true;
  if (!(await confirmAction({title: 'Discard unsaved edits?', message: 'The edits in the on-disk pane have not been saved. Leave this pane and discard them?', confirmLabel: 'Discard edits'}))) return false;
  syncDirty = false;
  if (syncData && diffModified) diffModified.setValue(syncData.disk || '');
  $('disk-text').value = syncData?.disk || '';
  return true;
}
$('sync-save').onclick = syncSave;
$('sync-reload').onclick = () => syncRefresh(true);
$('disk-text').oninput = () => {
  syncSetDirty($('disk-text').value);
  renderSyncPane();
};
const previewSideBySide = window.matchMedia('(min-width: 761px)');
let diffEditor, diffOriginal, diffModified, diffLanguage = '', diffToken = 0, monacoLoad;
previewSideBySide.addEventListener('change', () => {
  if (diffEditor) updateDiffOptions(diffEditor, {renderSideBySide: previewSideBySide.matches}, diffLanguage);
});
function loadMonaco() {
  if (!monacoLoad) {
    window.MonacoEnvironment = {
      getWorker(_id, label) {
        const url = webPath(label === 'json' ? 'vs/language/json/json.worker.js' : 'vs/editor/editor.worker.js');
        return new Worker(url, { type: 'module', name: label });
      },
    };
    const cssHref = webPath('vs/editor/editor.main.css');
    if (!document.querySelector(`link[data-monaco-css="${cssHref}"]`)) {
      const link = document.createElement('link');
      link.rel = 'stylesheet';
      link.href = cssHref;
      link.dataset.monacoCss = cssHref;
      document.head.append(link);
    }
    // A URL, not a literal specifier: the module graph has to resolve against
    // the mount point, and a bare string would always resolve to "/vs/...".
    monacoLoad = import(webPath('vs/editor/editor.main.js')).then(mod => mod.default);
  }
  return monacoLoad;
}
// The vendored bundle registers yaml but has no toml tokenizer, so TOML panes
// stay plain text rather than being mislabelled as another language.
function diffLanguageFor(format) {
  if (format === 'yaml') return 'yaml';
  if (format === 'json') return 'json';
  return 'plaintext';
}
// ensureDiffEditor points the shared diff editor at two texts. The native
// revert affordances stay off: this editor is a reader, and a block is applied
// through the picker so the server, not the pane, decides the written bytes.
// ensureDiffEditor points the shared diff editor at the two panes. The original
// (left) side is the read-only preview; the modified (right) side is the runner
// file and is editable, so Save can write back what the reader sees. The native
// revert icons stay off: this build renders none for a read-only original, and
// an editable right pane would otherwise offer a revert gesture whose direction
// contradicts Save.
function ensureDiffEditor(monaco, originalText, modifiedText, language, editable) {
  if (diffEditor && diffLanguage !== language) {
    diffEditor.dispose();
    diffEditor = null;
    diffOriginal?.dispose();
    diffModified?.dispose();
    diffOriginal = diffModified = null;
  }
  if (!diffEditor) {
    diffEditor = monaco.editor.createDiffEditor($('preview-diff'), {
      editContext: false, // Match the stable input pipeline used by the model JSON editor.
      readOnly: !editable,
      originalEditable: false,
      renderMarginRevertIcon: false,
      renderGutterMenu: false,
      // Keep the panes truly side by side: the labels claim left/right, and
      // Monaco would otherwise switch to the inline view at its 900px default.
      useInlineViewWhenSpaceIsLimited: false,
      renderSideBySide: previewSideBySide.matches,
      originalAriaLabel: 'Preview, generated from the config, read-only',
      modifiedAriaLabel: editable ? 'On-disk runner file, editable' : 'On-disk runner file, read-only',
      automaticLayout: true,
      scrollBeyondLastLine: false,
      minimap: { enabled: false },
      wordWrap: 'on',
    });
    bindOnDiskSave(diffEditor.getModifiedEditor(), $('sync-save'),
      () => tab === 'preview' && syncOpen && syncWritable(selectedPreviewFile()));
    diffOriginal = monaco.editor.createModel(originalText, language);
    diffModified = monaco.editor.createModel(modifiedText, language);
    diffEditor.setModel({ original: diffOriginal, modified: diffModified });
    // Editing the right pane is the whole point: track it for Save and for the
    // unsaved-changes guards.
    diffModified.onDidChangeContent(() => {
      syncSetDirty(diffModified.getValue());
      renderSyncPane();
    });
    diffLanguage = language;
  } else {
    if (diffOriginal.getValue() !== originalText) diffOriginal.setValue(originalText);
    if (diffModified.getValue() !== modifiedText) diffModified.setValue(modifiedText);
  }
  updateDiffOptions(diffEditor, {renderSideBySide: previewSideBySide.matches, readOnly: !editable}, language);
  diffEditor.layout();
}
function ensureCatalogDiff(monaco, file) {
  // Left is the installed catalog, right is the generated one. Read-only: this
  // file installs through its own Create/Update flow, not through Save.
  const originalText = file.targetState === 'missing' ? '' : file.targetContent;
  const modifiedText = file.content || '';
  ensureDiffEditor(monaco, originalText, modifiedText, diffLanguageFor(file.format), false);
}

// The model JSON editor edits exactly one model or variant object. Its Monaco
// models use dedicated inmemory URIs so the schema registration below never
// applies to the preview diff models on the same page.
const modelEditURIPrefix = 'inmemory://llm-proxy/model-edit/';
let jsonEditor, jsonModel, jsonModelKey = '', jsonInvalid = false, jsonApplying = false, schemaLoad, jsonApplyTimer, jsonPoll, jsonAppliedText = '';
const canonicalJSON = (text) => JSON.stringify(sortJSON(JSON.parse(text)));
function sortJSON(value) {
  if (Array.isArray(value)) return value.map(sortJSON);
  if (object(value)) {
    const out = {};
    for (const key of Object.keys(value).sort()) out[key] = sortJSON(value[key]);
    return out;
  }
  return value;
}
function loadModelSchema(monaco) {
  if (!schemaLoad) {
    schemaLoad = fetch(webPath('model.schema.json')).then(response => {
      if (!response.ok) throw new Error('model schema HTTP ' + response.status);
      return response.json();
    }).then(schemaDoc => {
      // The vendored bundle exports the JSON feature's jsonDefaults singleton
      // directly (Monaco 0.56 has no languages.json namespace). The served
      // document keeps model/variant under definitions (mirroring the Go
      // structs); each editor kind gets a plain root schema built from its
      // definition so the worker needs no top-level $ref resolution. Nested
      // $refs (inputs, reasoning, variants) resolve inside the same document.
      const root = def => ({...def, definitions: schemaDoc.definitions, $schema: schemaDoc.$schema});
      monaco.jsonDefaults?.setDiagnosticsOptions({
        validate: true,
        allowComments: false,
        enableSchemaRequest: false,
        schemaValidation: 'error',
        schemas: [
          {uri: schemaFileURI('#model'), fileMatch: ['model-edit/model'], schema: root(schemaDoc.definitions.model)},
          {uri: schemaFileURI('#variant'), fileMatch: ['model-edit/variant'], schema: root(schemaDoc.definitions.variant)},
        ],
      });
    });
  }
  return schemaLoad;
}
function schemaFileURI(fragment) {
  return 'inmemory://llm-proxy/model.schema.json' + fragment;
}
function currentModelSlot(doc) {
  if (tab !== 'models' || !doc || selectedProvider >= 0) return null;
  const base = doc.models?.[selected];
  if (!object(base)) return null;
  if (selectedVariant >= 0) {
    return Array.isArray(base.variants) && object(base.variants[selectedVariant]) ? {list: base.variants, index: selectedVariant, kind: 'variant'} : null;
  }
  return {list: doc.models, index: selected, kind: 'model'};
}
function routeNameOf(item, kind) {
  if (!object(item)) return '';
  return kind === 'variant' ? String(item.clientModelName || '') : String(item.clientModelName || item.providerModelName || '');
}
function openModelRoute() {
  const slot = currentModelSlot(parsed());
  return slot ? {name: routeNameOf(slot.list[slot.index], slot.kind), kind: slot.kind} : null;
}
function findRoute(doc, name) {
  if (!name || !Array.isArray(doc?.models)) return null;
  for (const [index, model] of doc.models.entries()) {
    if (!object(model)) continue;
    if (routeNameOf(model, 'model') === name) return {index, variant: -1};
    if (Array.isArray(model.variants)) {
      const variant = model.variants.findIndex(v => object(v) && routeNameOf(v, 'variant') === name);
      if (variant >= 0) return {index, variant};
    }
  }
  return null;
}
function syncJSONValue(item) {
  if (!jsonModel || jsonModel.isDisposed()) return;
  const pretty = JSON.stringify(item, null, 2) + '\n';
  const current = jsonModel.getValue();
  let same = current === pretty;
  if (!same) {
    try { same = canonicalJSON(current) === canonicalJSON(pretty); } catch { same = false; }
  }
  if (same) return;
  jsonApplying = true;
  try { jsonModel.setValue(pretty); } finally { jsonApplying = false; }
  jsonAppliedText = pretty;
  jsonInvalid = false;
}
// Typing reaches the model through the native input pipeline, which can apply
// the tail of an input burst to the model without emitting further change
// events, so change events alone are not a reliable signal that the content
// has settled. The draft therefore converges to the editor through a periodic
// poll that pushes the editor text into the draft slot only when it differs
// from the last text this editor applied (jsonAppliedText keeps the direction
// one-way: editor -> draft). flushJSONToDraft runs the same propagation
// synchronously before anything can change which model slot is open.
function onJSONContent() {
  if (jsonApplying) return;
  clearTimeout(jsonApplyTimer);
  jsonApplyTimer = setTimeout(applyJSONToDraft, 180);
}
function applyJSONToDraft() {
  clearTimeout(jsonApplyTimer);
  jsonApplyTimer = null;
  if (jsonApplying || !jsonModel || jsonModel.isDisposed() || !editJSON || tab !== 'models') return;
  const editorText = jsonModel.getValue();
  if (editorText === jsonAppliedText) return;
  const doc = parsed();
  const slot = currentModelSlot(doc);
  if (!slot) return;
  let value;
  try { value = JSON.parse(editorText); } catch { jsonInvalid = true; return; }
  if (!object(value)) { jsonInvalid = true; return; }
  jsonInvalid = false;
  jsonAppliedText = editorText;
  jsonApplying = true;
  try {
    slot.list[slot.index] = value;
    changeObject(doc);
    renderList(doc);
  } finally { jsonApplying = false; }
}
function flushJSONToDraft() {
  if (jsonApplyTimer) applyJSONToDraft();
}
function openJSONEditor(doc, item, kind) {
  loadMonaco().then(monaco => {
    const slot = currentModelSlot(doc);
    if (!slot || tab !== 'models' || !editJSON || !object(item)) return;
    return loadModelSchema(monaco).then(() => {
      if (!jsonEditor) {
        jsonEditor = monaco.editor.create($('json-editor'), {
          ...jsonFoldingOptions,
          // Monaco's new native EditContext input pipeline can leave the text
          // buffer inconsistent with the model's lines while typing; the
          // classic textarea pipeline keeps getValue() reliable.
          editContext: false,
          automaticLayout: true,
          minimap: {enabled: false},
          scrollBeyondLastLine: false,
          wordWrap: 'on',
          fontSize: 13,
          tabSize: 2,
          renderLineHighlight: 'none',
        });
      }
      const key = kind + ':' + selected + ':' + selectedVariant;
      if (jsonModelKey !== key || !jsonModel || jsonModel.isDisposed() || jsonModel.uri.toString() !== modelEditURIPrefix + kind) {
        jsonApplying = true;
        try {
          jsonModel?.dispose();
          jsonModel = monaco.editor.createModel(JSON.stringify(item, null, 2) + '\n', 'json', monaco.Uri.parse(modelEditURIPrefix + kind));
          jsonAppliedText = jsonModel.getValue();
          jsonModel.onDidChangeContent(onJSONContent);
          jsonEditor.setModel(jsonModel);
        } finally { jsonApplying = false; }
        jsonModelKey = key;
        jsonInvalid = false;
      } else {
        syncJSONValue(item);
      }
      if (!jsonPoll) jsonPoll = setInterval(applyJSONToDraft, 400);
      jsonEditor.layout();
    });
  }).catch(err => { message(err.message || 'Could not load the JSON editor.'); });
}
// The Models tab ends with one row per agent runner whose model catalog can be
// compared with this config. Comparing generates a provider-only fragment from
// the runner's own catalog (the Codex and Grok CLIs keep a models cache, the
// Command Code catalog is compiled into llm-proxy) and diffs it against the
// routes that provider already serves here, so the reader reviews the additions
// and proposed metadata updates before any of them reach the draft.
const compareRunnerNames = {codex: 'Codex', grok: 'Grok', commandcode: 'Command Code'};
let catalogRows = null, catalogError = '', catalogsLoading = false, catalogsToken = 0, catalogShown = null;
// A runner whose catalog cache is missing offers its own fetch command, so the
// reader can create the file from here instead of a terminal.
let catalogRefreshing = '', catalogRefreshNotes = {};
// http-proxy providers are probed on demand: the row is listed from the config
// alone, and only a click reads GET /models from that endpoint.
let catalogProbes = {}, catalogProbing = '', catalogProbeErrors = {};
// Explicit, page-local choices. Never seed these from the configured models.
const catalogProtocols = new Map();
let compareData = null, compareError = '', compareLoading = false, compareToken = 0;
// The right pane is editable, so the view owns the same three states as the
// previews' on-disk pane: edited here, blocked by a stale file, and in flight.
let compareDirty = false, compareConflict = '', comparePending = false, compareSaving = false;
const plural = (count, word) => `${count} ${word}${count === 1 ? '' : 's'}`;
const runnerName = (runner) => compareRunnerNames[runner] || runner;
// A probed provider is named by its endpoint, never by its config key.
const rowName = (row) => row.label || runnerName(row.runner);
const clock = (value) => {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : date.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
};
function catalogDelta(row) {
  const parts = [];
  if (row.kind === 'http-proxy') {
    if (row.protocol !== catalogProtocols.get(row.runner)) return parts;
    if (row.idsAdded) parts.push(['add', `+${row.idsAdded} /models`]);
    if (row.changed) parts.push(['change', `${row.changed} different`]);
    if (row.same) parts.push(['same', `${row.same} in sync`]);
    if (row.kept) parts.push(['same', `${row.kept} on-disk only`]);
    if (row.conflicts) parts.push(['warn', `${row.conflicts} name conflicts`]);
    return parts;
  }
  const stats = row;
  if (stats.added) parts.push(['add', `+${stats.added} new`]);
  if (stats.changed) parts.push(['change', `${stats.changed} window update${stats.changed === 1 ? '' : 's'}`]);
  if (stats.same) parts.push(['same', `${stats.same} in sync`]);
  if (stats.kept) parts.push(['same', `${stats.kept} kept`]);
  if (stats.conflicts) parts.push(['warn', `${stats.conflicts} skipped`]);
  return parts;
}
function catalogSummaryText(row) {
  if (row.error) return row.error;
  const bits = [];
  if (row.kind === 'http-proxy') {
    const protocol = catalogProtocols.get(row.runner) || '';
    const probe = catalogProbes[row.runner]?.protocol === protocol ? catalogProbes[row.runner] : null;
    bits.push(protocol || 'choose a protocol explicitly');
    bits.push(probe ? `${plural(probe.models.length, 'model')} advertised` : 'probe the endpoint to list its models');
    bits.push(`${plural(row.draft, 'route')} here`);
    if (probe?.fetchedAt) bits.push('probed ' + clock(probe.fetchedAt));
    if (probe?.auth) bits.push(`auth: ${probe.auth === 'none' ? 'none' : probe.auth + ' from the credential'}`);
    return bits.join(' · ');
  }
  if (row.version) bits.push(row.version);
  bits.push(plural(row.visible, 'visible model') + (row.hidden ? `, ${row.hidden} hidden` : ''));
  bits.push(`${plural(row.draft, 'route')} here`);
  if (row.fetchedAt) bits.push('fetched ' + row.fetchedAt.slice(0, 10));
  return bits.join(' · ');
}
function catalogRow(row) {
  const wrap = node('div', undefined, 'runner-row' + (row.error ? ' is-error' : '') + (row.missing ? ' is-missing' : ''));
  const main = node('div', undefined, 'runner-main');
  const title = node('div', undefined, 'runner-title');
  title.append(node('span', rowName(row), 'runner-name'));
  if (row.kind === 'http-proxy') {
    title.append(node('span', 'http-proxy', 'tag kind'));
  }
  if (row.source) title.append(node('code', row.source, 'runner-source'));
  main.append(title, node('p', catalogSummaryText(row), row.error ? 'runner-error' : 'runner-meta'));
  if (row.kind === 'http-proxy') {
    const note = row.protocol === catalogProtocols.get(row.runner) ? row.note || '' : '';
    if (note) main.append(node('p', note, 'runner-note'));
  } else if (row.note) main.append(node('p', row.note, 'runner-note'));
  const refreshNote = catalogRefreshNotes[row.runner];
  if (refreshNote) main.append(node('p', refreshNote, 'runner-error runner-refresh-note'));
  wrap.append(main);
  const stats = node('div', undefined, 'runner-stats');
  for (const [kind, label] of catalogDelta(row)) stats.append(node('span', label, `tag ${kind}`));
  wrap.append(stats);
  const actions = node('div', undefined, 'runner-actions');
  if (row.kind === 'http-proxy') {
    const select = node('select');
    select.setAttribute('aria-label', `Protocol for ${rowName(row)}`);
    for (const value of ['', 'openai-responses', 'anthropic-messages']) {
      const option = node('option', value || 'Choose protocol…');
      option.value = value;
      select.append(option);
    }
    select.value = catalogProtocols.get(row.runner) || '';
    select.disabled = !!catalogProbing;
    select.onchange = () => {
      catalogProtocols.set(row.runner, select.value);
      delete catalogProbeErrors[row.runner];
      delete catalogRefreshNotes[row.runner];
      catalogRows = null; catalogShown = null;
      renderCatalogs();
    };
    actions.append(select);
    const probing = catalogProbing === row.runner;
    const probe = button(probing ? 'Probing /models…' : 'Probe /models', () => probeCatalog(row.runner), 'go');
    probe.disabled = !!catalogProbing || !!row.error || !catalogProtocols.get(row.runner);
    actions.append(probe);
  } else if (row.refresh) {
    const running = catalogRefreshing === row.runner;
    // Missing cache means the command has to run at least once, so that action
    // carries the primary weight; an existing cache only offers a re-fetch.
    const run = button(running ? `Running ${row.refresh}…` : `Run ${row.refresh}`, () => refreshCatalog(row.runner), 'go' + (row.missing && !running ? ' primary' : ''));
    run.disabled = !!catalogRefreshing;
    actions.append(run);
  }
  const go = button(row.error ? 'Unavailable' : 'Compare', () => openCompare(row), 'go');
  go.disabled = !!row.error || !!catalogProbeErrors[row.runner] || (row.kind === 'http-proxy' && !catalogProtocols.get(row.runner));
  actions.append(go);
  wrap.append(actions);
  return wrap;
}
// refreshCatalog runs the runner's catalog fetch command server-side, then
// swaps that one row for the freshly read catalog.
async function refreshCatalog(runner) {
  if (catalogRefreshing) return;
  catalogRefreshing = runner;
  delete catalogRefreshNotes[runner];
  renderCatalogs();
  try {
    const response = await fetch(webPath('api/catalog-refresh'), {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({text, runner}),
    });
    let value = null;
    try { value = await response.json(); } catch {}
    if (value && value.row) {
      const rows = Array.isArray(catalogRows) ? catalogRows : catalogShown || [];
      catalogRows = rows.map((row) => (row.runner === runner ? value.row : row));
    }
    if (!response.ok) {
      const detail = [value?.error || `HTTP ${response.status}`, (value?.output || '').trim()].filter(Boolean).join('\n');
      catalogRefreshNotes[runner] = detail;
    }
  } catch (err) {
    catalogRefreshNotes[runner] = err.message || 'Could not run the catalog refresh.';
  } finally {
    catalogRefreshing = '';
    renderCatalogs();
  }
}
// probeCatalog reads GET /models from one endpoint and swaps that row for the
// probed one. It is the only action that touches the network besides Compare.
async function probeCatalog(provider) {
  const protocol = catalogProtocols.get(provider);
  if (catalogProbing || !protocol) return;
  catalogProbing = provider;
  delete catalogRefreshNotes[provider];
  renderCatalogs();
  try {
    const response = await fetch(webPath('api/catalog-probe'), {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({text, provider, protocol, mergeNative: mergeNativeEnabled()}),
    });
    const raw = await response.text();
    let value = null;
    try { value = JSON.parse(raw); } catch {}
    if (value?.probe) catalogProbes[provider] = value.probe;
    if (value?.row) {
      const rows = Array.isArray(catalogRows) ? catalogRows : catalogShown || [];
      catalogRows = rows.map(row => (row.kind === 'http-proxy' && row.runner === provider ? value.row : row));
    }
    if (!response.ok) {
      catalogProbeErrors[provider] = true;
      catalogRefreshNotes[provider] = value?.error || raw.trim() || `Could not probe /models (HTTP ${response.status}).`;
    } else {
      delete catalogProbeErrors[provider];
    }
  } catch (err) {
    catalogProbeErrors[provider] = true;
    catalogRefreshNotes[provider] = err.message || 'Could not probe /models.';
  } finally {
    catalogProbing = '';
    renderCatalogs();
  }
}
function renderCatalogs() {
  const box = $('catalogs');
  box.hidden = tab !== 'models';
  if (box.hidden) return;
  const list = $('catalog-rows');
  if (catalogError) {
    catalogShown = null;
    list.replaceChildren(node('p', catalogError, 'runner-error'));
    return;
  }
  // While a refetch is in flight, keep the previous rows on screen so that a
  // draft edit does not flash the whole section back to its loading state.
  const rows = Array.isArray(catalogRows) ? catalogRows : catalogShown;
  if (!rows) {
    if (!catalogsLoading) loadCatalogs();
    if (!list.childElementCount) list.replaceChildren(node('p', 'Reading the runner catalogs…', 'hint'));
    return;
  }
  catalogShown = rows;
  list.replaceChildren(...rows.map(catalogRow));
}
async function loadCatalogs() {
  const token = ++catalogsToken;
  catalogsLoading = true;
  catalogError = '';
  try {
    const value = await api('catalog-summary', {text, mergeNative: mergeNativeEnabled()});
    if (token !== catalogsToken) return;
    catalogRows = Array.isArray(value.runners) ? value.runners : [];
  } catch (err) {
    if (token !== catalogsToken) return;
    catalogRows = null;
    catalogShown = null;
    catalogError = err.message;
  } finally {
    if (token === catalogsToken) { catalogsLoading = false; renderCatalogs(); }
  }
}
async function openCompare(row) {
  if (!(await mayDiscardFields()) || !(await mayDiscardCompare())) return;
  flushJSONToDraft();
  tab = 'compare';
  // A probed provider replaces the runner for this visit; the runner stays in
  // the state so going back restores the last catalog.
  compareProvider = row.kind === 'http-proxy' ? row.runner : '';
  compareProtocol = compareProvider ? catalogProtocols.get(compareProvider) || '' : '';
  compareRunner = row.kind === 'http-proxy' ? compareRunner : row.runner;
  compareLabel = rowName(row);
  compareData = null;
  compareError = '';
  compareDirty = false;
  compareConflict = '';
  render();
  state();
}
// openComparePanel is the render() hook for the compare tab: it paints the
// shell first, then reads the source once per visit so a reload does not repeat
// the file reads.
function openComparePanel() {
  renderCompare();
  if (!compareData && !compareLoading && !compareError && (!compareProvider || compareProtocol)) loadCompare();
}
async function loadCompare() {
  if (compareProvider && !compareProtocol) return;
  const token = ++compareToken;
  compareLoading = true;
  compareError = '';
  renderCompare();
  try {
    const value = await api('catalog-compare', {text, runner: compareProvider ? '' : compareRunner, provider: compareProvider, protocol: compareProvider ? compareProtocol : '', mergeNative: mergeNativeEnabled()});
    if (token !== compareToken) return;
    compareData = value;
    compareDirty = false;
    compareConflict = '';
  } catch (err) {
    if (token !== compareToken) return;
    compareData = null;
    compareError = err.message;
  } finally {
    if (token === compareToken) { compareLoading = false; if (tab === 'compare') renderCompare(); }
  }
}
// compareStatusText states how the two files differ, not what a button would
// do: the panes are the proposal, and the reader saves the right one.
function compareStatusText(data) {
  const stats = data.stats || {};
  if (compareProvider) {
    const parts = [`${plural(stats.draft, 'route')} on disk`];
    if (stats.added) parts.push(`${stats.added} missing from this config`);
    if (stats.changed) parts.push(`${stats.changed} routes differ`);
    if (stats.same) parts.push(`${stats.same} in sync`);
    if (stats.kept) parts.push(`${stats.kept} on-disk only`);
    if (stats.conflicts) parts.push(`${stats.conflicts} name conflicts`);
    return parts.join(' · ');
  }
  const parts = [`${plural(stats.total, 'model')} in the catalog`];
  parts.push(`${stats.visible} visible` + (stats.hidden ? `, ${stats.hidden} hidden` : ''));
  parts.push(`${plural(stats.draft, 'route')} on disk`);
  if (stats.added) parts.push(`${stats.added} missing from this config`);
  if (stats.changed) parts.push(`${stats.changed} context window${stats.changed === 1 ? '' : 's'} differ`);
  if (stats.same) parts.push(`${stats.same} in sync`);
  if (stats.kept) parts.push(`${stats.kept} not in the catalog, kept`);
  if (stats.conflicts) parts.push(`${stats.conflicts} not generated`);
  return parts.join(' · ');
}
function renderCompare() {
  const name = compareProvider ? (compareData?.title || compareLabel || 'http-proxy') : runnerName(compareRunner);
  $('compare-runner').textContent = name;
  const data = compareData;
  $('compare-protocol-controls').hidden = !compareProvider;
  $('compare-protocol').value = compareProtocol;
  $('compare-protocol').disabled = busy || compareLoading || comparePending || compareSaving;
  const description = $('compare-description');
  description.dataset.runnerText ||= description.textContent;
  description.textContent = compareProvider
    ? 'The left pane is generated only from /models, in upstream order, using the explicitly selected protocol and fixed defaults. Existing names, fields and on-disk-only routes are not merged into it. The right pane contains this provider’s current models and is editable. Save writes only the edited right pane back through the existing validation, backup and revision checks.'
    : description.dataset.runnerText;
  $('compare-title').textContent = data ? `Generated ${name} config` : `${name} catalog`;
  $('compare-copy').disabled = !data;
  const save = $('compare-save');
  save.disabled = !data || busy || compareLoading || comparePending || compareSaving || !compareDirty || !!compareConflict;
  save.textContent = compareConflict ? 'Save blocked' : 'Save';
  $('compare-reload').disabled = busy || compareLoading || comparePending || compareSaving || (!!compareProvider && !compareProtocol);
  $('compare-left-name').textContent = data
    ? (compareProvider ? 'config.http-proxy.generated.json · proposed' : `config.${data.provider}.generated.json · proposed`)
    : 'generated';
  $('compare-right-name').textContent = data
    ? (compareProvider ? 'config.json · models for this provider' : `config.json · models where provider=${data.provider}`)
    : 'config.json';
  $('compare-note').hidden = !data?.note;
  $('compare-note').textContent = data?.note || '';
  const status = $('compare-status');
  status.hidden = false;
  status.className = compareError || compareConflict ? 'runner-error' : 'hint';
  status.textContent = compareLoading || comparePending ? `Reading ${name}'s models…`
    : compareError ? compareError
    : compareConflict ? `${compareConflict} Reload to continue; the edits in this pane will be discarded.`
    : compareProvider && !compareProtocol ? 'Choose a protocol explicitly; it is not inferred from existing models.'
    : data ? [compareStatusText(data), compareDirty ? 'edited here, not saved' : ''].filter(Boolean).join(' · ')
    : '';
  $('compare-files').hidden = !data;
  $('compare-diff').hidden = !data;
  if (!data) { $('compare-text').hidden = true; return; }
  const token = ++compareDiffToken;
  loadMonaco().then(monaco => {
    if (token !== compareDiffToken || tab !== 'compare') return;
    ensureCompareDiff(monaco, data.generated, data.draft);
  }).catch(err => {
    if (token !== compareDiffToken) return;
    $('compare-diff').hidden = true;
    status.hidden = false;
    status.className = 'runner-error';
    status.textContent = err.message || 'Could not load the diff editor.';
    if (!compareDirty) $('compare-text').value = data.draft;
    $('compare-text').hidden = false;
  });
}
let compareDiff, compareLeft, compareRight, compareDiffToken = 0;
previewSideBySide.addEventListener('change', () => {
  if (compareDiff) updateDiffOptions(compareDiff, {renderSideBySide: previewSideBySide.matches}, 'json');
});
// comparePaneValue is the editable side: the modified model of the diff editor,
// or the fallback textarea when Monaco is unavailable.
function comparePaneValue() {
  return compareDiff ? compareRight.getValue() : $('compare-text').value;
}
function compareSetDirty(value) {
  compareDirty = !!compareData && value !== (compareData.draft || '');
}
function compareChanged() {
  compareSetDirty(comparePaneValue());
  renderCompare();
  state();
}
// The panes follow the previews: the generated file fills the read-only left
// pane, this config fills the editable right pane, so additions read as lines
// the left side has and the config does not.
function ensureCompareDiff(monaco, generatedText, draftText) {
  if (!compareDiff) {
    compareDiff = monaco.editor.createDiffEditor($('compare-diff'), {
      editContext: false,
      readOnly: false,
      originalEditable: false,
      renderMarginRevertIcon: false,
      renderGutterMenu: false,
      useInlineViewWhenSpaceIsLimited: false,
      renderSideBySide: previewSideBySide.matches,
      originalAriaLabel: `Generated ${compareData?.title || 'routes'}, read-only`,
      modifiedAriaLabel: `On-disk ${compareData?.title || 'routes'}, editable`,
      automaticLayout: true,
      scrollBeyondLastLine: false,
      minimap: {enabled: false},
      wordWrap: 'on',
    });
    bindOnDiskSave(compareDiff.getModifiedEditor(), $('compare-save'),
      () => tab === 'compare' && !!compareData);
    compareLeft = monaco.editor.createModel(generatedText, 'json');
    compareRight = monaco.editor.createModel(draftText, 'json');
    compareRight.onDidChangeContent(() => compareChanged());
    compareDiff.setModel({original: compareLeft, modified: compareRight});
    $('compare-text').hidden = true;
  } else {
    if (compareLeft.getValue() !== generatedText) compareLeft.setValue(generatedText);
    // A reload replaces the pane; edits made here are never overwritten by a
    // re-render against the same data.
    if (!compareDirty && compareRight.getValue() !== draftText) compareRight.setValue(draftText);
  }
  updateDiffOptions(compareDiff, {renderSideBySide: previewSideBySide.matches}, 'json');
  compareDiff.layout();
}
// compareSave writes the right pane back through the ordinary draft Save: the
// pane's entries replace every route of this provider in the draft, so a
// deletion is a deletion and an addition is an addition, and /api/save then
// writes config.json with the same revision guard and backup as Save config.
async function compareSave() {
  if (busy || !compareData || compareLoading || comparePending || compareSaving || !compareDirty || compareConflict) return;
  const provider = compareData.provider;
  // Provider-facing text names the endpoint, not the config key, so a probed
  // provider never leaks its key into a dialog.
  const label = compareProvider ? (compareData.title || compareLabel || 'this provider') : provider;
  let entries;
  try {
    const value = JSON.parse(comparePaneValue());
    if (!value || typeof value !== 'object' || Array.isArray(value) || !Array.isArray(value.models)) {
      throw new Error('the pane must be an object with a models array');
    }
    for (const entry of value.models) {
      if (!entry || typeof entry !== 'object' || Array.isArray(entry)) throw new Error('every models[] entry must be an object');
      if (entry.provider !== provider) throw new Error(`every entry must set provider=${provider}`);
    }
    entries = value.models;
  } catch (err) {
    message(`Cannot save this pane: ${err.message}.`);
    return;
  }
  const doc = parsed();
  if (!doc || !Array.isArray(doc.models)) { message('Repair the JSON first.'); return; }
  const key = (model) => model && (model.clientModelName || model.providerModelName || '');
  const beforeKeys = doc.models.filter(model => model && model.provider === provider).map(key);
  const afterKeys = entries.map(key);
  const removed = beforeKeys.filter(key => !afterKeys.includes(key));
  const added = afterKeys.filter(key => !beforeKeys.includes(key));
  const returnFocus = document.activeElement;
  compareSaving = true;
  renderCompare();
  try {
    if (removed.length && !(await confirmAction({
      title: `Save changes and remove ${plural(removed.length, 'route')}?`,
      message: 'These existing client names will be removed by this save. Review the list before continuing.',
      details: `Provider: ${label}`, items: removed,
      confirmLabel: `Save and remove ${plural(removed.length, 'route')}`, returnFocus,
    }))) return;
    const remaining = [];
    for (const model of doc.models) {
      if (model && model.provider === provider) continue;
      remaining.push(model);
    }
    // Keep the block where this provider already had it; a provider with no
    // routes yet lands at the end of models[].
    const first = doc.models.findIndex(model => model && model.provider === provider);
    const at = first < 0 ? remaining.length : doc.models.slice(0, first).filter(model => !(model && model.provider === provider)).length;
    remaining.splice(at, 0, ...entries);
    changeObject({...doc, models: remaining});
    await validate();
    if (!report?.valid) { message('Fix the validation errors before saving.'); return; }
    const result = await save();
    if (!result.ok) {
      // A stale revision means someone else wrote config.json: block Save and
      // ask for a reload instead of overwriting their change.
      if (/changed on disk/.test(result.error)) compareConflict = result.error;
      return;
    }
    message(`${result.value.backup ? `Saved. Backup: ${result.value.backup}` : 'No file changes.'}` +
      `\n${plural(entries.length, 'route')} for ${label} written` +
      (added.length ? `, ${added.length} added` : '') + (removed.length ? `, ${removed.length} removed` : '') + '.' +
      `\nRestart the proxy separately to apply changes.`);
    compareData = null;
    compareDirty = false;
    await loadCompare();
  } finally {
    compareSaving = false;
    renderCompare();
    state();
  }
}
// compareReload re-reads both sides: config.json (so the editable pane and the
// revision Save guards with are current) and the runner's catalog. It also
// works when the catalog is unavailable, which is the only way out of a stale
// conflict.
async function compareReload() {
  if (busy || compareLoading || comparePending || compareSaving) return;
  if (compareDirty && !(await confirmAction({title: 'Reload on-disk models?', message: 'Discard the edits in the on-disk pane and reload?', confirmLabel: 'Discard and reload'}))) return;
  comparePending = true;
  compareConflict = '';
  renderCompare();
  try {
    const value = await api(`config?mergeNative=${mergeNativeEnabled() ? 'true' : 'false'}`);
    clearTimeout(timer); generation++; fieldErrors.clear();
    text = saved = value.text; revision = value.revision;
    $('path').textContent = value.path;
    $('raw').value = text;
    selected = 0;
    selectedVariant = selectedProvider = -1;
    expandedModels.clear();
    compareData = null;
    compareDirty = false;
    showReport(value.report);
    await loadCompare();
  } catch (err) {
    message(err.message);
  } finally {
    comparePending = false;
    renderCompare();
    state();
  }
}
// mayDiscardCompare guards every way out of the pane that would lose edits.
async function mayDiscardCompare() {
  if (!compareDirty) return true;
  if (!(await confirmAction({title: 'Discard unsaved edits?', message: 'The edits in the on-disk pane have not been saved. Leave this pane and discard them?', confirmLabel: 'Discard edits'}))) return false;
  compareDirty = false;
  if (compareData && compareRight) compareRight.setValue(compareData.draft || '');
  $('compare-text').value = compareData?.draft || '';
  return true;
}
$('catalog-refresh').onclick = () => { catalogRows = null; catalogError = ''; renderCatalogs(); };
$('compare-back').onclick = async () => { if (!(await mayDiscardFields()) || !(await mayDiscardCompare())) return; tab = 'models'; render(); state(); validate(); };
$('compare-reload').onclick = compareReload;
$('compare-protocol').onchange = async () => {
  const protocol = $('compare-protocol').value;
  if (!(await mayDiscardCompare())) { $('compare-protocol').value = compareProtocol; return; }
  compareProtocol = protocol;
  catalogProtocols.set(compareProvider, compareProtocol);
  compareData = null; compareDirty = false; compareConflict = ''; compareError = '';
  renderCompare();
  loadCompare();
};
$('compare-save').onclick = compareSave;
$('compare-text').oninput = () => { compareChanged(); };
$('compare-copy').onclick = async () => {
  if (!compareData) return;
  try { await navigator.clipboard.writeText(compareData.generated); message('Generated routes copied.'); }
  catch (err) { message(err.message); }
};

function renderPreview() {
  const preview = report?.previews?.[previewRunner];
  const name = previewRunner === 'dsh' ? 'DSH' : previewRunner === 'codex' ? 'Codex' : 'Grok';
  $('preview-title').textContent = name + (previewRunner === 'dsh' ? ' YAML export' : ' TOML snippet');
  $('merge-native-wrap').hidden = previewRunner !== 'codex';
  $('preview-target').textContent = previewRunner === 'dsh' ? 'Merge into DSH settings.' : previewRunner === 'codex' ? 'Merge into ~/.codex/config.toml; this is not a complete replacement file. The .json file is the Codex model catalog for the /model picker; select it and use Update to install it.' : `Merge into ~/.${previewRunner}/config.toml; this is not a complete replacement file.`;
  document.querySelectorAll('[data-runner]').forEach(el => el.setAttribute('aria-pressed', String(el.dataset.runner === previewRunner)));
  const files = previewFiles();
  previewFile = previewFileIndex(files, previewFileName);
  const nav = $('preview-files');
  nav.hidden = files.length < 2;
  nav.replaceChildren(...files.map((file, index) => {
    const el = button(previewFileLabel(file), async () => {
      if (!(await mayDiscardSync())) return;
      previewFileName = file.name;
      syncData = null;
      syncDirty = false;
      state();
      if (syncOpen) syncRefresh(false);
    });
    el.setAttribute('aria-pressed', String(index === Math.min(previewFile, files.length - 1)));
    return el;
  }));
  const file = selectedPreviewFile();
  const catalogCompare = showCatalogDiff(preview, file);
  const readOnlyCompare = showReadOnlyDiff(file);
  const fragmentCompare = showFragmentDiff(file);
  const compare = catalogCompare || readOnlyCompare || fragmentCompare;
  // The Diff button belongs to files the editor knows how to sync into a
  // runner file; the Codex catalog keeps its own Create/Update flow.
  const diffButton = $('diff');
  diffButton.hidden = tab !== 'preview' || !isFragmentFile(file);
  diffButton.textContent = file?.targetChanges ? `Diff · ${file.targetChanges}` : 'Diff';
  diffButton.setAttribute('aria-pressed', String(syncOpen));
  const status = catalogStatus(file) || compareStatus(file, preview?.content || '') || fragmentStatus(file);
  $('preview-status').hidden = !status;
  $('preview-status').textContent = status;
  $('preview-content').textContent = preview?.error || file?.content || (report ? 'Preview unavailable. Check diagnostics below.' : 'Validate the current draft to preview it.');
  $('preview-content').hidden = compare;
  $('preview-diff').hidden = !compare;
  $('disk-text').hidden = true;
  renderSyncPane();
  const token = ++diffToken;
  if (compare) {
    // Without the editor bundle the right pane still has to be editable, so the
    // on-disk text falls back to a plain textarea and Save keeps working.
    const finish = (err) => {
      if (token !== diffToken) return;
      if (catalogCompare) {
        $('preview-diff').hidden = true;
        $('preview-content').hidden = false;
        $('preview-status').hidden = false;
        $('preview-status').textContent = err.message || 'Could not load the diff editor.';
        return;
      }
      $('preview-diff').hidden = true;
      const area = $('disk-text');
      const current = selectedPreviewFile();
      const writable = syncWritable(current);
      area.readOnly = !writable;
      area.value = writable ? (syncData?.disk || '') : (current?.targetContent || '');
      area.hidden = false;
      $('preview-status').hidden = false;
      $('preview-status').textContent = (err.message || 'Could not load the diff editor.')
        + (writable ? ' Edit the on-disk text below; Save still works.' : ' Showing the on-disk side only; this comparison is read-only.');
      renderSyncPane();
    };
    loadMonaco().then(monaco => {
      if (token !== diffToken) return;
      if (catalogCompare) {
        const current = selectedPreviewFile();
        if (!showCatalogDiff(report?.previews?.[previewRunner], current)) return;
        ensureCatalogDiff(monaco, current);
        return;
      }
      // A compare-only target renders both panes from the report; nothing here
      // can be saved, so neither side is editable.
      if (readOnlyCompare) {
        const current = selectedPreviewFile();
        ensureDiffEditor(monaco, current?.targetPreview || '', current?.targetContent || '', diffLanguageFor(current?.format), false);
        renderSyncPane();
        return;
      }
      // Fragment panes come from /api/diff: the server reduced both sides to the
      // one block, so the reader edits the file's own lines on the right.
      if (!syncData) return;
      // Async confirmation does not pause validation. Re-render the edited text,
      // not the loaded snapshot, until an explicit reload replaces the pane.
      ensureDiffEditor(monaco, syncData.preview || '', syncDirty ? syncPaneValue() : (syncData.disk || ''), diffLanguageFor(selectedPreviewFile()?.format), true);
      syncSetDirty(diffModified.getValue());
      renderSyncPane();
    }).catch(finish);
  }
  renderCodexConfigWarnings(preview);
  renderDSHCredentials(preview);
  updateCatalogInstall();
}
function renderCodexConfigWarnings(preview) {
  const list = $('codex-config-warnings');
  const warnings = previewRunner === 'codex' && Array.isArray(preview?.warnings) ? preview.warnings.slice(0, 2) : [];
  list.hidden = warnings.length === 0;
  list.replaceChildren(...warnings.map(warning => {
    const message = warning && warning.message ? warning.message : String(warning || '');
    return node('li', message, 'warning');
  }));
}
function renderDSHCredentials(preview) {
  const banner = $('dsh-credentials-banner');
  const add = $('dsh-credentials-add');
  const creds = previewRunner === 'dsh' ? preview?.credentials : null;
  const missing = Array.isArray(creds?.missing) ? creds.missing : [];
  const warnings = previewRunner === 'dsh' && Array.isArray(preview?.warnings) ? preview.warnings : [];
  banner.hidden = warnings.length === 0;
  $('dsh-credentials-warnings').replaceChildren(...warnings.map(warning => {
    const message = warning && warning.message ? warning.message : String(warning || '');
    return node('li', message, 'warning');
  }));
  add.hidden = previewRunner !== 'dsh' || missing.length === 0 || creds?.writable === false;
  add.disabled = busy || missing.length === 0;
  add.textContent = missing.length ? `Add placeholders (${missing.length})` : 'Add placeholders';
}
function updateCatalogInstall() {
  const install = $('catalog-install');
  const file = selectedPreviewFile();
  const show = previewRunner === 'codex' && file?.name === 'llm-proxy-codex.json' && !!file?.targetState;
  install.hidden = !show;
  if (!show) return;
  install.textContent = file.targetState === 'missing' ? 'Create' : file.targetState === 'same' ? 'Updated' : 'Update';
  install.disabled = file.targetState === 'same';
}
document.querySelectorAll('[data-runner]').forEach(el => el.onclick = async () => {
  if (!(await mayDiscardSync())) return;
  previewRunner = el.dataset.runner;
  previewFileName = '';
  syncData = null;
  syncDirty = false;
  state();
  if (syncOpen) syncRefresh(false);
});
$('merge-native').checked = mergeNativeEnabled();
$('merge-native').onchange = () => {
  try { localStorage.setItem(mergeNativeStorageKey, $('merge-native').checked ? '1' : '0'); } catch {}
  validate();
};
function showReport(value) {
  report = value;
  $('diagnostics').replaceChildren();
  const all = [...value.diagnostics, ...[...fieldErrors.values()].map(message => ({severity: 'error', path: 'form', message}))];
  $('diagnostic-count').textContent = all.length ? `· ${all.length}` : '';
  for (const d of all) $('diagnostics').append(node('li', `${d.severity === 'error' ? 'Error' : 'Warning'}: ${d.path}: ${d.message}`, d.severity));
  if (!all.length) $('diagnostics').append(node('li', 'Config valid.'));
  state();
  // An open pane follows the draft: a right side rendered against older text
  // would offer a Save the reader did not review. A compare-only diff renders
  // from the report, so it only needs a re-render.
  if (syncOpen) {
    if (syncWritable(selectedPreviewFile())) syncRefresh(false);
    else renderPreview();
  }
}
async function validate() {
  clearTimeout(timer);
  const requestGeneration = ++generation;
  try {
    const value = await api('validate', {text, mergeNative: mergeNativeEnabled()});
    if (requestGeneration === generation) {
      showReport(value);
      catalogRows = null;
      if (tab === 'models') renderCatalogs();
    }
  } catch (err) { if (requestGeneration === generation) { report = null; state(); message(err.message); } }
}
function changed() {
  generation++;
  report = null;
  state();
  clearTimeout(timer);
  timer = setTimeout(validate, 250);
}
function changeObject(doc) { text = JSON.stringify(doc, null, 2) + '\n'; $('raw').value = text; changed(); }
function parsed() { try { const doc = JSON.parse(text); return object(doc) ? doc : null; } catch { return null; } }
async function mayDiscardFields() {
  if (!fieldErrors.size) return true;
  if (!(await confirmAction({title: 'Discard incomplete fields?', message: 'The last valid values will remain in the draft. Incomplete field input will be discarded.', confirmLabel: 'Discard fields'}))) return false;
  fieldErrors.clear();
  return true;
}
async function load() {
  if ((text !== saved || fieldErrors.size) && !(await confirmAction({title: 'Reload configuration?', message: 'Reload from disk and discard unsaved changes?', confirmLabel: 'Discard and reload'}))) return;
  clearTimeout(jsonApplyTimer); jsonApplyTimer = null;
  try {
    const value = await api(`config?mergeNative=${mergeNativeEnabled() ? 'true' : 'false'}`);
    const urlState = parseEditorURL(location.search);
    clearTimeout(timer); generation++; fieldErrors.clear();
    text = saved = value.text; revision = value.revision;
    $('path').textContent = value.path;
    $('raw').value = text;
    selected = 0;
    selectedVariant = selectedProvider = -1;
    collapsedProviders.clear(); expandedModels.clear();
    const doc = parsed();
    if (!doc) tab = 'raw';
    else {
      // A ?model= deep link selects that base model or variant and expands its
      // branch; a name that is no longer in the file keeps the first model and
      // syncURL rewrites the address bar to it.
      const entry = findRoute(doc, urlState.model);
      if (entry) {
        selected = entry.index;
        selectedVariant = entry.variant;
        expandedModels.add(entry.index);
        const group = modelGroups(doc).find(g => g.models.some(m => m.index === entry.index));
        if (group) collapsedProviders.delete(group.key);
      }
      editJSON = urlState.edit === 'json';
      syncOpen = urlState.diff === '1';
      if (urlState.tab === 'compare') compareRunner = urlState.runner;
    }
    render(); showReport(value.report); message('');
  } catch (err) { message(err.message); }
}
// save reports its outcome so a caller that prepared the draft (the compare
// pane) can tell a written file from a rejected one.
async function save() {
  if (busy || fieldErrors.size) return {ok: false, error: 'Fix the pending fields before saving.'};
  busy = true; state();
  const submitted = text;
  try {
    const value = await api('save', {text: submitted, revision, mergeNative: mergeNativeEnabled()});
    saved = submitted; revision = value.revision;
    if (text === submitted) showReport(value.report);
    message(value.backup ? `Saved. Backup: ${value.backup}\nRestart the proxy separately to apply changes.` : 'No file changes.');
    return {ok: true, value, submitted};
  } catch (err) { message(err.message); return {ok: false, error: err.message}; }
  finally { busy = false; state(); }
}
function field(parent, doc, target, key, label, kind = 'text', choices = null) {
  const wrap = node('label', undefined, `field${kind === 'json' ? ' wide' : ''}`);
  wrap.append(node('span', label));
  let input;
  if (choices || kind === 'bool') {
    input = node('select');
    const values = kind === 'bool' ? [['', 'Omitted / inherit'], ['null', 'Null'], ['true', 'Yes'], ['false', 'No']] : [['', 'Omitted / inherit'], ...choices.map(v => [v, v])];
    const current = target[key] === undefined ? '' : String(target[key]);
    if (!values.some(([v]) => v === current)) values.push([current, current]);
    for (const [value, title] of values) { const option = node('option', title); option.value = value; input.append(option); }
    input.value = current;
  } else {
    input = node(kind === 'json' ? 'textarea' : 'input');
    input.value = target[key] === undefined ? '' : kind === 'json' ? JSON.stringify(target[key], null, 2) : String(target[key]);
    if (kind === 'number') input.type = 'number';
    if (key === 'dummyToken' || key === 'token') input.type = 'password';
    input.spellcheck = false;
  }
  input.onchange = () => {
    const errorKey = input;
    try {
      if (input.value === '') delete target[key];
      else if (kind === 'json' || kind === 'bool') target[key] = JSON.parse(input.value);
      else if (kind === 'number') target[key] = Number(input.value);
      else target[key] = input.value;
      fieldErrors.delete(errorKey);
      input.setCustomValidity('');
      input.removeAttribute('aria-invalid');
      changeObject(doc);
      if (['displayName', 'clientModelName', 'providerModelName', 'provider', 'name'].includes(key)) renderList(doc);
    } catch {
      fieldErrors.set(errorKey, `${label}: invalid JSON`);
      input.setCustomValidity('Enter valid JSON');
      input.setAttribute('aria-invalid', 'true');
      generation++; clearTimeout(timer); report = null;
      state(); message(`${label}: invalid JSON. Fix this field before saving.`);
    }
  };
  input.oninput = input.onchange;
  wrap.append(input); parent.append(wrap);
}
function credentialsForm(parent, doc, provider) {
  const box = node('fieldset');
  box.append(node('legend', 'Credentials'));
  box.append(node('p', 'First selected wins; if none are selected, the first entry is used. Restart the proxy after changing selection. Paths are editable; this editor never reads their contents.', 'hint'));
  (provider.credentials || []).forEach((cred, index) => {
    const row = node('div', undefined, 'credential');
    const title = node('h3', cred.name || `Credential ${index + 1}`);
    const selected = node('label');
    const radio = node('input');
    radio.type = 'radio';
    radio.name = 'provider-credential';
    radio.checked = !!cred.selected || (!provider.credentials.some(c => c.selected) && index === 0);
    radio.onchange = () => {
      provider.credentials.forEach((item, i) => {
        if (i === index) item.selected = true;
        else delete item.selected;
      });
      changeObject(doc);
      renderForm(doc);
    };
    selected.append(radio, document.createTextNode(' Selected'));
    row.append(title, selected);
    const fields = node('div', undefined, 'fields');
    field(fields, doc, cred, 'name', 'Name');
    for (const [key, label] of [['baseUrl', 'Base URL'], ['home', 'Home directory'], ['authFile', 'Auth file path'], ['token', 'Token'], ['tokenFile', 'Token file'], ['dummyToken', 'Dummy token']]) field(fields, doc, cred, key, label);
    row.append(fields);
    row.append(button('Delete credential', async () => {
      if (!(await confirmAction({title: 'Delete credential?', message: 'Remove this credential from the draft? The file is not changed until you save the configuration.', confirmLabel: 'Delete credential'})) || !(await mayDiscardFields())) return;
      provider.credentials.splice(index, 1);
      if (!provider.credentials.length) delete provider.credentials;
      changeObject(doc);
      renderForm(doc);
    }, 'danger'));
    box.append(row);
  });
  box.append(button('+ Add credential', async () => {
    if (!(await mayDiscardFields())) return;
    if (!Array.isArray(provider.credentials)) provider.credentials = [];
    const cred = {};
    if (!provider.credentials.length) cred.selected = true;
    provider.credentials.push(cred);
    changeObject(doc);
    renderForm(doc);
  }));
  parent.append(box);
}
function inputsForm(parent, doc, target, variant) {
  const box = node('fieldset'); box.append(node('legend', 'Inputs'));
  const wrap = node('label', undefined, 'field'); wrap.append(node('span', 'Input mode'));
  const select = node('select');
  for (const [value, title] of [['omit', variant ? 'Inherit base inputs (omitted)' : 'Text + image (omitted)'], ['null', variant ? 'Inherit base inputs (null)' : 'Text + image (null)'], ['both', 'Text + image (empty list)'], ['custom', 'Explicit capabilities']]) {
    const opt = node('option', title); opt.value = value; select.append(opt);
  }
  select.value = target.inputs === undefined ? 'omit' : target.inputs === null ? 'null' : Array.isArray(target.inputs) && !target.inputs.length ? 'both' : 'custom';
  const previousMode = select.value;
  select.onchange = async () => {
    const value = select.value;
    if (!(await mayDiscardFields())) { select.value = previousMode; return; }
    if (value === 'omit') delete target.inputs;
    else target.inputs = value === 'null' ? null : value === 'both' ? [] : [{type:'text'}, {type:'image'}];
    changeObject(doc); renderForm(doc);
  };
  wrap.append(select); box.append(wrap);
  if (select.value === 'custom') {
    const checks = node('div', undefined, 'checks');
    for (const type of ['text', 'image']) {
      const label = node('label'); const check = node('input'); check.type = 'checkbox';
      check.checked = Array.isArray(target.inputs) && target.inputs.some(i => object(i) && i.type === type && i.disabled !== true);
      check.onchange = () => {
        if (!Array.isArray(target.inputs)) target.inputs = [];
        const entry = target.inputs.find(i => object(i) && i.type === type);
        if (entry) entry.disabled = !check.checked;
        else target.inputs.push({type, disabled:!check.checked});
        changeObject(doc);
      };
      label.append(check, node('span', type)); checks.append(label);
    }
    box.append(checks);
  }
  parent.append(box);
}
function reasoningForm(parent, doc, target, variant) {
  const box = node('fieldset'); box.append(node('legend', 'Reasoning'));
  const label = node('label', undefined, 'field'); label.append(node('span', 'Reasoning mode'));
  const select = node('select');
  for (const [value, title] of [['omit', variant ? 'Inherit (omitted)' : 'Missing — required'], ['null', variant ? 'Inherit (null)' : 'Null — required'], ['disabled', 'Disabled'], ['enabled', 'Enabled']]) {
    const option = node('option', title); option.value = value; select.append(option);
  }
  select.value = target.reasoning === undefined ? 'omit' : target.reasoning === null ? 'null' : target.reasoning.disabled ? 'disabled' : 'enabled';
  const previousMode = select.value;
  select.onchange = async () => {
    const value = select.value;
    if (!(await mayDiscardFields())) { select.value = previousMode; return; }
    if (value === 'omit') delete target.reasoning;
    else target.reasoning = value === 'null' ? null : value === 'disabled' ? {disabled:true} : {disabled:false, defaultEffort:'high', effortsMapping:{high:'high'}};
    changeObject(doc); renderForm(doc);
  };
  label.append(select); box.append(label);
  if (object(target.reasoning) && !target.reasoning.disabled) {
    const fields = node('div', undefined, 'fields');
    field(fields,doc,target.reasoning,'defaultEffort','Default effort','text',['low','medium','high','xhigh','max','ultra']);
    field(fields,doc,target.reasoning,'effortsMapping','Effort mappings (JSON)','json'); box.append(fields);
  }
  parent.append(box);
}
// modelProtocolOf resolves the upstream protocol a variant inherits from its
// base model (variant objects themselves carry no protocol field).
function modelProtocolOf(doc, variant) {
  const index = (doc.models || []).findIndex(m => Array.isArray(m.variants) && m.variants.includes(variant));
  const base = index >= 0 ? doc.models[index] : null;
  return object(base) ? base.protocol : '';
}

function modelFields(parent, doc, model, variant = false) {
  const fields = node('div', undefined, 'fields'); parent.append(fields);
  if (!variant) {
    field(fields,doc,model,'provider','Provider','text',(Array.isArray(doc.providers) ? doc.providers : []).filter(object).map(p=>p.name).filter(v=>typeof v==='string'));
    field(fields,doc,model,'protocol','Protocol','text',['openai-responses','anthropic-messages']);
    field(fields,doc,model,'providerModelName','Upstream model');
  }  field(fields,doc,model,'clientModelName','Client name');
  field(fields,doc,model,'displayName','Display name');
  if ((variant ? modelProtocolOf(doc, model) : model.protocol) === 'anthropic-messages') {
    field(fields,doc,model,'protocolAdapter','Protocol adapter (client surface)','text',['anthropic2openai']);
  }
  if (variant) field(fields,doc,model,'agentRunners','Agent runners (JSON; empty means all)','json');
  field(fields,doc,model,'contextWindow','Context window','number');
  field(fields,doc,model,'maxTokens','Max output tokens','number');
  inputsForm(parent,doc,model,variant); reasoningForm(parent,doc,model,variant);
  const advanced = node('details'); advanced.append(node('summary','Advanced transformations and compatibility'));
  const extra = node('div',undefined,'fields'); advanced.append(extra);
  for (const [key,label] of [['noImage','Strip images'],['adjustUsageForDSH','Adjust DSH usage'],['feedToGrokCli','Grok CLI stream filtering']]) field(extra,doc,model,key,label,'bool');
  field(extra,doc,model,'compat','Compatibility (JSON)','json');
  field(extra,doc,model,'effortMapping','Upstream effort mapping (JSON)','json'); parent.append(advanced);
}
async function selectModel(index, variant = -1) {
  if (!(await mayDiscardFields())) return;
  flushJSONToDraft();
  selected = index; selectedVariant = variant; selectedProvider = -1;
  if (variant >= 0 && !$('search').value.trim()) expandedModels.add(index);
  render(); state();
}
async function selectProvider(index) {
  if (!(await mayDiscardFields())) return;
  flushJSONToDraft();
  selectedProvider = index; selectedVariant = -1;
  if (tab === 'providers') selected = index;
  render(); state();
}
async function addModel(doc, providerName = '') {
  if (!(await mayDiscardFields())) return;
  flushJSONToDraft();
  if (!Array.isArray(doc.models)) doc.models = [];
  const provider = (Array.isArray(doc.providers) ? doc.providers : []).find(p => object(p) && p.name === providerName);
  const protocol = provider?.kind === 'commandcode' ? 'anthropic-messages' : 'openai-responses';
  doc.models.push({provider:providerName, protocol, providerModelName:'new-model', reasoning:{disabled:true}});
  selected = doc.models.length - 1; selectedVariant = selectedProvider = -1;
  $('search').value = '';
  const group = modelGroups(doc).find(g => g.name === providerName);
  if (group) collapsedProviders.delete(group.key);
  changeObject(doc); render();
}
async function addVariant(doc, base) {
  if (!(await mayDiscardFields())) return;
  flushJSONToDraft();
  if (!Array.isArray(base.variants)) base.variants = [];
  base.variants.push({clientModelName:(base.clientModelName || base.providerModelName || 'model') + '-variant'});
  selectedVariant = base.variants.length - 1;
  expandedModels.add(selected); $('search').value = '';
  changeObject(doc); render();
}
function modeToggle() {
  const wrap = node('div', undefined, 'mode-toggle');
  wrap.setAttribute('role', 'group');
  wrap.setAttribute('aria-label', 'Editor mode');
  const formButton = button('Form', () => {
    if (!editJSON) return;
    flushJSONToDraft();
    if (jsonInvalid) { message('Fix the JSON errors before returning to the form. The draft still holds the last valid model.'); return; }
    editJSON = false; render(); state();
  });
  const jsonButton = button('JSON', async () => {
    if (editJSON || !(await mayDiscardFields())) return;
    editJSON = true; render(); state();
  });
  formButton.setAttribute('aria-pressed', String(!editJSON));
  jsonButton.setAttribute('aria-pressed', String(editJSON));
  wrap.append(formButton, jsonButton);
  return wrap;
}function renderForm(doc) {
  const form = $('form'); form.replaceChildren();
  $('json-editor').hidden = true;
  if (!doc) { form.append(node('p','Use Raw JSON to repair the config before editing forms.')); return; }
  const providerView = tab === 'providers' || selectedProvider >= 0;
  const providerIndex = tab === 'providers' ? selected : selectedProvider;
  const base = doc.models?.[selected];
  const variantView = !providerView && selectedVariant >= 0;
  const list = providerView ? doc.providers : variantView ? base?.variants : doc.models;
  const index = providerView ? providerIndex : variantView ? selectedVariant : selected;
  const item = Array.isArray(list) ? list[index] : null;
  if (!object(item)) { form.append(node('p','Select an entry, or use Raw JSON to repair an invalid entry.')); return; }
  if (!providerView) {
    const crumb = node('div', undefined, 'breadcrumb');
    const provider = (Array.isArray(doc.providers) ? doc.providers : []).findIndex(p => object(p) && p.name === base.provider);
    crumb.append(provider >= 0 ? button(base.provider, () => selectProvider(provider)) : node('span',base.provider || 'Missing provider'));
    if (variantView) { crumb.append(node('span',' / '), button(modelTitle(base), () => selectModel(selected)), node('span',' / Variant')); }
    else crumb.append(node('span',' / Base model'));
    form.append(crumb);
  }
  const heading = node('div',undefined,'actions');
  heading.append(node('h2', providerView ? item.name || 'New provider' : modelTitle(item, variantView ? 'Unnamed variant' : 'New model')));
  if (!providerView) heading.append(modeToggle());
  heading.append(button(variantView ? 'Duplicate variant' : 'Duplicate',async()=>{
    if(!(await mayDiscardFields()))return;
    flushJSONToDraft();
    list.push(structuredClone(item));
    if (providerView) { if(tab === 'providers') selected = list.length-1; else selectedProvider = list.length-1; }
    else if (variantView) selectedVariant = list.length-1;
    else { selected = list.length-1; selectedVariant = -1; }
    changeObject(doc); render();
  }));
  heading.append(button(variantView ? 'Delete variant' : 'Delete',async()=>{
    if(!(await confirmAction({title: variantView ? 'Delete variant?' : 'Delete entry?', message: 'Remove this item from the draft? The file is not changed until you save the configuration.', confirmLabel: variantView ? 'Delete variant' : 'Delete entry'})) || !(await mayDiscardFields()))return;
    flushJSONToDraft();
    list.splice(index,1);
    if (providerView) { selected = Math.max(0,index-1); selectedProvider = tab === 'models' && list.length ? selected : -1; }
    else if (variantView) selectedVariant = -1;
    else { selected = Math.max(0,index-1); expandedModels.clear(); }
    changeObject(doc); render();
  },'danger'));
  form.append(heading);
  if (!providerView && editJSON) {
    // JSON mode replaces the field grid with one editor over the whole model
    // (or variant) object; the variant links are inside the JSON itself.
    $('json-editor').hidden = false;
    openJSONEditor(doc, item, variantView ? 'variant' : 'model');
    return;
  }
  if (providerView) {
    const fields=node('div',undefined,'fields');form.append(fields);
    field(fields,doc,item,'name','Provider name');field(fields,doc,item,'kind','Kind','text',['codex','commandcode','grok','http-proxy']);
    field(fields,doc,item,'subscription','Subscription','bool');
    field(fields,doc,item,'version','Client version');
    const useCredentials = Array.isArray(item.credentials) && item.credentials.length;
    if (!useCredentials) {
      for(const [key,label] of [['baseUrl','Base URL'],['home','Home directory'],['authFile','Auth file path'],['token','Token'],['tokenFile','Token file'],['dummyToken','Dummy token']]) field(fields,doc,item,key,label);
      form.append(node('p','Use only one of token, tokenFile, and dummyToken. Paths are editable; this editor never reads their contents.','hint'));
      form.append(button('Move into credentials list',async()=>{
        if(!(await mayDiscardFields()))return;
        const cred={selected:true};
        for (const key of ['home','authFile','baseUrl','token','tokenFile','dummyToken']) {
          if (item[key] !== undefined && item[key] !== '') { cred[key]=item[key]; delete item[key]; }
        }
        item.credentials=[cred];
        changeObject(doc); renderForm(doc);
      }));
    } else {
      credentialsForm(form,doc,item);
    }
  } else {
    if (variantView) form.append(node('p','Omitted fields inherit from the base model.','hint'));
    modelFields(form,doc,item,variantView);
    if (!variantView) {
      const section=node('fieldset');section.append(node('legend','Variants'));
      if(Array.isArray(base.variants)) base.variants.forEach((variant,i)=>{
        section.append(button(modelTitle(variant,`Variant ${i+1}`),()=>selectModel(selected,i),'variant-link'));
      });
      section.append(button('+ Add variant',()=>addVariant(doc,base)));form.append(section);
    }
  }
}
function renderList(doc) {
  const entries = $('entries'); entries.replaceChildren();
  entries.setAttribute('aria-label',tab === 'models' ? 'Models by provider' : 'Providers');
  if (tab === 'providers') {
    (Array.isArray(doc?.providers) ? doc.providers : []).forEach((item,index)=>{
      const title = object(item) ? item.name || `Provider ${index+1}` : 'Invalid provider';
      if(!title.toLowerCase().includes($('search').value.toLowerCase()))return;
      const el=button(title,()=>selectProvider(index),'entry');
      el.setAttribute('aria-pressed',String(selected===index)); entries.append(el);
    });
    return;
  }
  const searching = Boolean($('search').value.trim());
  const groups = filterModelGroups(modelGroups(doc),$('search').value);
  const tree = node('ul',undefined,'model-tree'); entries.append(tree);
  for (const group of groups) {
    const branch = node('li'); branch.dataset.level = 'provider';
    const row = node('div',undefined,'tree-row');
    const children = node('ul');
    const open = searching || !collapsedProviders.has(group.key);
    const toggle = button(open ? '▾' : '▸',async()=>{
      if (searching) return;
      if (open) collapsedProviders.add(group.key); else collapsedProviders.delete(group.key);
      renderList(parsed());
    },'tree-toggle');
    toggle.setAttribute('aria-label',`${open ? 'Collapse' : 'Expand'} provider ${group.label}`);
    toggle.setAttribute('aria-expanded',String(open)); toggle.disabled = searching;
    const label = group.provider >= 0 ? button(group.label,()=>selectProvider(group.provider),'entry') : node('span',group.label,'entry warning');
    label.setAttribute('aria-pressed',String(selectedProvider===group.provider && group.provider>=0));
    row.append(toggle,label);
    const add=button('+',()=>addModel(parsed(),group.name),'tree-add');
    add.setAttribute('aria-label',`Add model to ${group.label}`);row.append(add);
    branch.append(row,children); children.hidden = !open;
    for (const entry of group.models) {
      const base = node('li');base.dataset.level='model';base.dataset.modelIndex=entry.index;
      const baseRow=node('div',undefined,'tree-row');
      const variants=node('ul');
      const expanded=searching || expandedModels.has(entry.index);
      if(entry.variants.length) {
        const expand=button(expanded?'▾':'▸',async()=>{
          if(searching)return;
          if(expanded)expandedModels.delete(entry.index);else expandedModels.add(entry.index);
          renderList(parsed());
        },'tree-toggle');
        expand.setAttribute('aria-label',`${expanded?'Collapse':'Expand'} model ${modelTitle(entry.model)}`);
        expand.setAttribute('aria-expanded',String(expanded));expand.disabled=searching;baseRow.append(expand);
      }
      const baseButton=button(modelTitle(entry.model),()=>selectModel(entry.index),'entry');
      baseButton.setAttribute('aria-pressed',String(selectedProvider<0 && selected===entry.index && selectedVariant<0));
      baseRow.append(baseButton);base.append(baseRow,variants);variants.hidden=!expanded;
      for(const {variant,index} of entry.variants) {
        const leaf=node('li');leaf.dataset.level='variant';leaf.dataset.variantIndex=index;
        const variantButton=button(modelTitle(variant,`Variant ${index+1}`),()=>selectModel(entry.index,index),'entry');
        variantButton.setAttribute('aria-pressed',String(selectedProvider<0 && selected===entry.index && selectedVariant===index));
        leaf.append(variantButton);variants.append(leaf);
      }
      children.append(base);
    }
    if(!group.models.length)children.append(node('li','No models','hint'));
    tree.append(branch);
  }
  if(!groups.length)entries.append(node('p','No matching models.','hint'));
}
function render() {
  document.querySelectorAll('[data-tab]').forEach(el=>el.setAttribute('aria-pressed',String(el.dataset.tab===tab)));
  $('structured').hidden=!['models','providers'].includes(tab);
  $('raw-panel').hidden=tab!=='raw';$('preview-panel').hidden=tab!=='preview';
  $('catalogs').hidden=tab!=='models';$('compare-panel').hidden=tab!=='compare';$('stats-panel').hidden=tab!=='stats';
  // The dashboard reports its own state and does not read the draft, so the
  // config diagnostics stay out of its way.
  document.querySelector('.diagnostics').hidden=tab==='stats';
  if(tab==='models'||tab==='providers'){const doc=parsed();renderList(doc);renderForm(doc);}
  if(tab==='raw')$('raw').value=text;
  if(tab==='models')renderCatalogs();
  if(tab==='compare')openComparePanel();
  // The dashboard reads the running proxy's files; it never touches the draft,
  // so switching to it asks for no confirmation.
  if(tab==='stats'){setStatsChangeHandler(syncURL);observeTimeline();openStatsPanel();redrawStatsTimeline();}
}
document.querySelectorAll('[data-tab]').forEach(el=>el.onclick=async()=>{if(!(await mayDiscardFields())||!(await mayDiscardSync())||!(await mayDiscardCompare()))return;flushJSONToDraft();tab=el.dataset.tab;selected=0;selectedVariant=selectedProvider=-1;$('search').value='';render();state();validate();});
$('add').onclick=async()=>{
  if(!(await mayDiscardFields()))return;flushJSONToDraft();const doc=parsed();if(!doc){message('Repair the JSON first.');return;}
  if(tab==='models'){addModel(doc,selectedProvider>=0?doc.providers?.[selectedProvider]?.name || '':doc.models?.[selected]?.provider || '');return;}
  if(!Array.isArray(doc[tab]))doc[tab]=[];
  doc[tab].push(tab==='providers'?{name:'new-provider',kind:'codex',subscription:true}:{provider:'',protocol:'openai-responses',providerModelName:'new-model',reasoning:{disabled:true}});
  selected=doc[tab].length-1;changeObject(doc);render();
};
$('search').oninput=()=>renderList(parsed());
$('raw').oninput=()=>{text=$('raw').value;selected=0;selectedVariant=selectedProvider=-1;expandedModels.clear();changed();};
$('reload').onclick=async()=>{if(!(await mayDiscardCompare())||!(await mayDiscardSync()))return;load();};$('validate').onclick=validate;$('save').onclick=save;
$('diff').onclick=async()=>{
  if(syncOpen&&!(await mayDiscardSync()))return;
  syncOpen=!syncOpen;
  syncData=null;
  syncDirty=false;
  // A compare-only target renders both panes from the report, so it needs no
  // /api/diff round trip.
  if(syncOpen&&syncWritable(selectedPreviewFile()))syncRefresh(false);else state();
};
$('copy').onclick=async()=>{try{await navigator.clipboard.writeText(selectedPreviewFile().content);message('Preview copied.');}catch(err){message(err.message);}};
$('catalog-install').onclick=async()=>{
  if (busy) return;
  busy = true; state();
  try {
    const value = await api('catalog', {text, mergeNative: mergeNativeEnabled()});
    if (value.result === 'unchanged') message('Already up to date.');
    else message((value.result === 'created' ? 'Created ' : 'Updated ') + value.path);
    await validate();
  } catch (err) { message(err.message); }
  finally { busy = false; state(); }
};
$('dsh-credentials-add').onclick=async()=>{
  if (busy) return;
  busy = true; state();
  try {
    const value = await api('credentials', {text, mergeNative: mergeNativeEnabled()});
    if (value.report) showReport(value.report);
    const added = Array.isArray(value.added) ? value.added : [];
    if (!added.length) message('No missing placeholders.');
    else message('Added ' + added.join(', ') + ' to ' + value.path + '. Restart is not required; DSH reloads credentials on the next model list.');
  } catch (err) { message(err.message); }
  finally { busy = false; state(); }
};
$('download').onclick=async()=>{const file=selectedPreviewFile();const mime=file.format==='yaml'?'text/yaml':file.format==='json'?'application/json':'application/toml';const url=URL.createObjectURL(new Blob([file.content],{type:mime}));const link=node('a');link.href=url;link.download=file.name;link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);};
window.addEventListener('beforeunload',event=>{if(!statsMode&&(text!==saved||fieldErrors.size||syncDirty||compareDirty)){event.preventDefault();event.returnValue='';}});
if (statsMode) {
  // Read-only: no /api/config read, so a broken or mid-edit config file cannot
  // make the board fail, and the page has nothing to save. render() opens the
  // panel and resolves the drawn width, so nothing else is needed here.
  tab = 'stats';
  render();
} else {
  load();
}
