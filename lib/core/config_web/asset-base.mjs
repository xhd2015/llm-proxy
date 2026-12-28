// The editor is served from two places: "/" by `llm-proxy web`, and "/web/" by
// a running proxy. Every request it makes has to resolve against whichever one
// loaded this module, so the base is derived from this module's own URL rather
// than from location.pathname — a stats-mode document at /web/stats has no
// trailing slash, and a dot-relative fetch would resolve one directory too high.

/** webBase is the directory this module was loaded from, with a trailing slash. */
export function webBase() {
  return new URL('.', import.meta.url).href;
}

/** webPath resolves a path below the editor's base, e.g. "api/stats". */
export function webPath(path) {
  return new URL(path, webBase()).href;
}
