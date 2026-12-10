// A minimal DOM shim: enough for renderTimeline to build its SVG tree, so the
// tests can assert the geometry that actually reaches the page rather than only
// the pure helpers that feed it. A bug like "the bar is 0.9 of its value" or
// "an isolated reading is not drawn" lives in the renderer, and no amount of
// testing segments() would catch it.

class FakeNode {
  constructor(tag, attrs) {
    this.tag = tag;
    this.attrs = {...attrs};
    this.children = [];
    this.textContent = '';
    this.className = '';
  }
  setAttribute(name, value) {
    this.attrs[name] = String(value);
  }
  getAttribute(name) {
    return this.attrs[name];
  }
  append(...nodes) {
    this.children.push(...nodes);
  }
  replaceChildren(...nodes) {
    this.children = [...nodes];
  }
  /** walk visits this node and every descendant. */
  walk(visit) {
    visit(this);
    for (const child of this.children) {
      if (child && typeof child.walk === 'function') child.walk(visit);
    }
  }
  /** all returns every descendant with the given tag. */
  all(tag) {
    const found = [];
    this.walk(node => { if (node.tag === tag) found.push(node); });
    return found;
  }
}

/** createHost builds a container renderTimeline can draw into. */
export function createHost(width) {
  const host = new FakeNode('div');
  host.className = 'tl-plot';
  host.clientWidth = width;
  host.getBoundingClientRect = () => ({width});
  return host;
}

/**
 * installDOM puts the shim on globalThis for the duration of a test. The module
 * under test reaches for document.createElementNS / document.createElement.
 */
export function installDOM() {
  const previous = globalThis.document;
  globalThis.document = {
    createElementNS: (_ns, tag) => new FakeNode(tag),
    createElement: tag => new FakeNode(tag),
  };
  return () => { globalThis.document = previous; };
}

export {FakeNode};
