// A small deterministic DOM: enough of the platform for react-dom, ProseMirror, the virtual list and the product's
// own DOM code, with a coarse block layout in place of CSS. It is host code shared by every client; only the
// Document (and what it owns) belongs to one client. All geometry derives from the tree and the viewport.

import * as events from "./events.mjs";
import { matches as matchesSelector, select } from "./selectors.mjs";

const { Event, EventTarget, FocusEvent, MouseEvent, SubmitEvent } = events;

const HTML_NS = "http://www.w3.org/1999/xhtml";
const SVG_NS = "http://www.w3.org/2000/svg";
const LINE = 20;

let orderSeq = 0;

// What a page has few of and is asked for often. Each element knows which of them it or anything below it may hold, so
// that a search passes over the rest of the page. A mark stays once it was set; what is not listed is looked for
// everywhere.
export const MARKED = { tag: new Map(), attribute: new Map(), testid: new Map() };
// Stands for whatever unparsed markup holds.
export const UNPARSED = 1;
let marks = 1;
const mark = (kind, names) => {
  for (const name of names.split(" ")) MARKED[kind].set(name, 1 << marks++);
};
mark("tag", "summary details textarea img");
mark("attribute", "aria-busy aria-expanded data-activity-tab data-ask-batch data-index data-mermaid-diagram data-message-body data-pane-scaffold-root data-row-id data-sandbox-escalation-card data-session-ref data-view-anchor-id");
mark("testid", "activity-sidebar composer-form composer-stop load-older-retry loader-grid next-needs-you-load-more rail rail-row-overflow session-loading-skeleton skeleton-line top-notes-panel topbar transcript-virtual-list");
if (marks > 31) throw new Error("too many marks for one word");

export class Node extends EventTarget {
  constructor(document) {
    super();
    this._doc = document;
    this.parentNode = null;
    this._first = null;
    this._last = null;
    this.nextSibling = null;
    this.previousSibling = null;
    this._childNodes = null;
    this._height = -1;
    this._html = null;
    this._has = 0;
    this._connected = false;
    this._connectedAt = -1;
    // React's side of the node (bundle.mjs gives it this name).
    this.__reactFiber$0 = undefined;
  }
  get _realm() {
    return (this._doc ?? this)._ownRealm;
  }
  get ownerDocument() {
    return this._doc;
  }
  get parentElement() {
    const p = this.parentNode;
    return p !== null && p.nodeType === 1 ? p : null;
  }
  get firstChild() {
    if (this._html !== null) this._materialize();
    return this._first;
  }
  get lastChild() {
    if (this._html !== null) this._materialize();
    return this._last;
  }
  get childNodes() {
    this._materialize();
    if (this._childNodes === null) {
      const list = [];
      for (let n = this._first; n !== null; n = n.nextSibling) list.push(n);
      list.item = itemOf;
      this._childNodes = list;
    }
    return this._childNodes;
  }
  get isConnected() {
    const doc = this._doc ?? this;
    if (this._connectedAt !== doc._shape) {
      let n = this;
      while (n.parentNode !== null) n = n.parentNode;
      this._connected = n.nodeType === 9;
      this._connectedAt = doc._shape;
    }
    return this._connected;
  }
  get baseURI() {
    return this._realm.window.location.href;
  }
  _materialize() {}
  _mark(bits) {
    for (let n = this; n !== null && (n._has & bits) !== bits; n = n.parentNode) n._has |= bits;
  }
  _changed() {
    this._childNodes = null;
    let n = this;
    n._height = -1;
    n = n.parentNode;
    while (n !== null && n._height !== -1) {
      n._height = -1;
      n = n.parentNode;
    }
    const doc = this._doc ?? this;
    doc._version++;
    doc._shape++;
  }
  _eventPath() {
    const path = [];
    let n = this;
    while (n !== null) {
      path.push(n);
      if (n.nodeType === 9) {
        if (n.defaultView !== null) path.push(n.defaultView);
        break;
      }
      n = n.parentNode;
    }
    return path;
  }
  getRootNode() {
    let n = this;
    while (n.parentNode !== null) n = n.parentNode;
    return n;
  }
  hasChildNodes() {
    this._materialize();
    return this._first !== null;
  }
  contains(other) {
    for (let n = other; n !== null && n !== undefined; n = n.parentNode) if (n === this) return true;
    return false;
  }
  isSameNode(other) {
    return this === other;
  }
  appendChild(node) {
    return this.insertBefore(node, null);
  }
  insertBefore(node, before) {
    this._materialize();
    if (before === undefined) before = null;
    if (before !== null && before.parentNode !== this)
      throw new DOMException("The node before which the new node is to be inserted is not a child of this node.", "NotFoundError");
    if (node === before) before = node.nextSibling;
    if (node.contains(this)) throw new DOMException("The new child element contains the parent.", "HierarchyRequestError");
    if (node.nodeType === 11) {
      let child = node._first;
      while (child !== null) {
        const following = child.nextSibling;
        this._link(child, before);
        child = following;
      }
      node._first = null;
      node._last = null;
      node._childNodes = null;
    } else {
      if (node.parentNode !== null) node.parentNode._unlink(node);
      this._link(node, before);
    }
    this._changed();
    return node;
  }
  _link(node, before) {
    if (node._doc !== this._doc && node._doc !== null && this._doc !== null) adopt(node, this._doc);
    const previous = before === null ? this._last : before.previousSibling;
    node.parentNode = this;
    node.previousSibling = previous;
    node.nextSibling = before;
    if (previous === null) this._first = node;
    else previous.nextSibling = node;
    if (before === null) this._last = node;
    else before.previousSibling = node;
    this._mark(node._has);
    const doc = this._doc ?? this;
    doc._shape++;
    doc._inserted(node);
  }
  _unlink(node) {
    const doc = this._doc ?? this;
    doc._removing(node);
    const { previousSibling, nextSibling } = node;
    if (previousSibling === null) this._first = nextSibling;
    else previousSibling.nextSibling = nextSibling;
    if (nextSibling === null) this._last = previousSibling;
    else nextSibling.previousSibling = previousSibling;
    node.parentNode = null;
    node.previousSibling = null;
    node.nextSibling = null;
    this._changed();
  }
  removeChild(node) {
    if (node.parentNode !== this) throw new DOMException("The node to be removed is not a child of this node.", "NotFoundError");
    this._unlink(node);
    return node;
  }
  replaceChild(node, old) {
    this.insertBefore(node, old);
    return this.removeChild(old);
  }
  _clear() {
    while (this._first !== null) this._unlink(this._first);
  }
  normalize() {}
  get textContent() {
    this._materialize();
    let out = "";
    for (let n = this._first; n !== null; n = n.nextSibling) if (n.nodeType !== 8) out += n.textContent;
    return out;
  }
  set textContent(value) {
    this._html = null;
    this._clear();
    const text = value === null || value === undefined ? "" : String(value);
    if (text !== "") this.appendChild(new Text(this._doc ?? this, text));
    else this._changed();
  }
  get nodeValue() {
    return null;
  }
  set nodeValue(_) {}
  compareDocumentPosition(other) {
    if (other === this) return 0;
    if (this.contains(other)) return 20;
    if (other.contains(this)) return 10;
    const a = ancestors(this);
    const b = ancestors(other);
    if (a[0] !== b[0]) return 1 | 32 | 2;
    let i = 0;
    while (a[i] === b[i]) i++;
    for (let n = a[i]; n !== null; n = n.nextSibling) if (n === b[i]) return 4;
    return 2;
  }
  cloneNode(deep) {
    const copy = this._shallowClone();
    if (deep) {
      this._materialize();
      for (let n = this._first; n !== null; n = n.nextSibling) copy.appendChild(n.cloneNode(true));
    }
    return copy;
  }
}
Object.assign(Node, constants());
Object.assign(Node.prototype, constants());
const typed = (C, nodeType) => Object.defineProperty(C.prototype, "nodeType", { value: nodeType });
function constants() {
  return {
    ELEMENT_NODE: 1,
    ATTRIBUTE_NODE: 2,
    TEXT_NODE: 3,
    COMMENT_NODE: 8,
    DOCUMENT_NODE: 9,
    DOCUMENT_TYPE_NODE: 10,
    DOCUMENT_FRAGMENT_NODE: 11,
    DOCUMENT_POSITION_DISCONNECTED: 1,
    DOCUMENT_POSITION_PRECEDING: 2,
    DOCUMENT_POSITION_FOLLOWING: 4,
    DOCUMENT_POSITION_CONTAINS: 8,
    DOCUMENT_POSITION_CONTAINED_BY: 16,
  };
}
function itemOf(i) {
  return this[i] ?? null;
}
function ancestors(node) {
  const path = [];
  for (let n = node; n !== null; n = n.parentNode) path.unshift(n);
  return path;
}
function adopt(node, doc) {
  node._doc = doc;
  for (let n = node._first; n !== null; n = n.nextSibling) adopt(n, doc);
}

export class CharacterData extends Node {
  constructor(document, data) {
    super(document);
    this._data = data;
  }
  get data() {
    return this._data;
  }
  set data(value) {
    this._data = String(value ?? "");
    if (this.parentNode !== null) this.parentNode._changed();
  }
  get nodeValue() {
    return this._data;
  }
  set nodeValue(value) {
    this.data = value;
  }
  get textContent() {
    return this._data;
  }
  set textContent(value) {
    this.data = value;
  }
  get length() {
    return this._data.length;
  }
  get nextElementSibling() {
    return elementFrom(this.nextSibling, "nextSibling");
  }
  get previousElementSibling() {
    return elementFrom(this.previousSibling, "previousSibling");
  }
  remove() {
    this.parentNode?.removeChild(this);
  }
  before(...nodes) {
    insertAll(this.parentNode, nodes, this);
  }
  after(...nodes) {
    insertAll(this.parentNode, nodes, this.nextSibling);
  }
  replaceWith(...nodes) {
    const { parentNode, nextSibling } = this;
    parentNode.removeChild(this);
    insertAll(parentNode, nodes, nextSibling);
  }
  splitText(offset) {
    const rest = new Text(this._doc, this._data.slice(offset));
    this.data = this._data.slice(0, offset);
    this.parentNode?.insertBefore(rest, this.nextSibling);
    return rest;
  }
}
export class Text extends CharacterData {
  get nodeName() {
    return "#text";
  }
  get wholeText() {
    return this._data;
  }
  _shallowClone() {
    return new Text(this._doc, this._data);
  }
}
export class Comment extends CharacterData {
  get nodeName() {
    return "#comment";
  }
  _shallowClone() {
    return new Comment(this._doc, this._data);
  }
}

typed(Text, 3);
typed(Comment, 8);

function elementFrom(node, step) {
  while (node !== null && node.nodeType !== 1) node = node[step];
  return node;
}
function toNode(value, doc) {
  return value instanceof Node ? value : new Text(doc, String(value));
}
function insertAll(parent, nodes, before) {
  if (parent === null) return;
  while (before !== null && nodes.includes(before)) before = before.nextSibling;
  for (const node of nodes) parent.insertBefore(toNode(node, parent._doc ?? parent), before);
}

const parentMixin = {
  get children() {
    const out = this.childNodes.filter((n) => n.nodeType === 1);
    out.item = itemOf;
    return out;
  },
  get firstElementChild() {
    this._materialize();
    return elementFrom(this._first, "nextSibling");
  },
  get lastElementChild() {
    this._materialize();
    return elementFrom(this._last, "previousSibling");
  },
  get childElementCount() {
    return this.children.length;
  },
  querySelector(selector) {
    this._materialize();
    return select(this, selector, false);
  },
  querySelectorAll(selector) {
    this._materialize();
    const out = select(this, selector, true);
    out.item = itemOf;
    return out;
  },
  getElementsByTagName(tag) {
    return this.querySelectorAll(tag === "*" ? "*" : tag.toLowerCase());
  },
  getElementsByClassName(names) {
    return this.querySelectorAll(names.trim().split(/\s+/).map((n) => `.${n}`).join(""));
  },
  append(...nodes) {
    insertAll(this, nodes, null);
  },
  prepend(...nodes) {
    this._materialize();
    insertAll(this, nodes, this._first);
  },
  replaceChildren(...nodes) {
    this._html = null;
    this._clear();
    insertAll(this, nodes, null);
  },
};
function mixin(target, source) {
  Object.defineProperties(target, Object.getOwnPropertyDescriptors(source));
}

const camel = (name) => (name.startsWith("--") ? name : name.replace(/^-(?=(webkit|moz|ms)-)/, "").replace(/-([a-z])/g, (_, c) => c.toUpperCase()));
const kebab = (name) => (name.startsWith("--") ? name : name.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`));

export class CSSStyleDeclaration {
  constructor(owner) {
    Object.defineProperty(this, "_owner", { value: owner, enumerable: false });
  }
  setProperty(name, value) {
    const key = camel(name);
    if (value === null || value === undefined || value === "") this._drop(key);
    else this[key] = String(value);
    this._owner?._styled();
  }
  _drop(key) {
    if (SLOTS.has(key)) this[key] = "";
    else delete this[key];
  }
  removeProperty(name) {
    const key = camel(name);
    const old = this[key] ?? "";
    this._drop(key);
    this._owner?._styled();
    return old;
  }
  getPropertyValue(name) {
    return this[camel(name)] ?? "";
  }
  getPropertyPriority() {
    return "";
  }
  _names() {
    return [...LAYOUT_KEYS, ...Object.keys(this)].filter((k) => this[k] !== "" && this[k] !== null && this[k] !== undefined);
  }
  get cssText() {
    return this._names()
      .map((k) => `${kebab(k)}: ${this[k]};`)
      .join(" ");
  }
  set cssText(text) {
    for (const k of this._names()) this._drop(k);
    for (const part of String(text ?? "").split(";")) {
      const i = part.indexOf(":");
      if (i > 0) this[camel(part.slice(0, i).trim())] = part.slice(i + 1).trim();
    }
    this._owner?._styled();
  }
  get length() {
    return this._names().length;
  }
  item(i) {
    return kebab(this._names()[i] ?? "");
  }
}
// Layout reads these, so a direct write has to invalidate it. They are kept out of the object's own keys and
// listed by _names.
const LAYOUT_KEYS = ["height", "display", "transform", "top"];
const SLOTS = new Map(LAYOUT_KEYS.map((key) => [key, Symbol(key)]));
for (const [key, slot] of SLOTS) {
  Object.defineProperty(CSSStyleDeclaration.prototype, key, {
    get() {
      return this[slot] ?? "";
    },
    set(value) {
      const v = value === null || value === undefined ? "" : String(value);
      if ((this[slot] ?? "") === v) return;
      Object.defineProperty(this, slot, { value: v, writable: true, configurable: true, enumerable: false });
      this._owner?._styled();
    },
    configurable: true,
  });
}

const lowered = new Map();
export function lowerCase(name) {
  let lower = lowered.get(name);
  if (lower === undefined) lowered.set(name, (lower = String(name).toLowerCase()));
  return lower;
}

export class DOMTokenList {
  constructor(element) {
    this._el = element;
    this._raw = null;
    this._set = null;
  }
  _tokens() {
    const raw = this._el.getAttribute("class") ?? "";
    if (raw !== this._raw) {
      this._raw = raw;
      this._set = new Set(raw.split(/\s+/).filter(Boolean));
    }
    return this._set;
  }
  _write(set) {
    this._el.setAttribute("class", [...set].join(" "));
  }
  contains(name) {
    return this._tokens().has(name);
  }
  add(...names) {
    const set = new Set(this._tokens());
    for (const n of names) set.add(n);
    this._write(set);
  }
  remove(...names) {
    const set = new Set(this._tokens());
    for (const n of names) set.delete(n);
    this._write(set);
  }
  toggle(name, force) {
    const want = force === undefined ? !this.contains(name) : force;
    if (want) this.add(name);
    else this.remove(name);
    return want;
  }
  replace(a, b) {
    if (!this.contains(a)) return false;
    this.remove(a);
    this.add(b);
    return true;
  }
  get length() {
    return this._tokens().size;
  }
  get value() {
    return this._el.getAttribute("class") ?? "";
  }
  item(i) {
    return [...this._tokens()][i] ?? null;
  }
  forEach(fn) {
    [...this._tokens()].forEach(fn);
  }
  [Symbol.iterator]() {
    return [...this._tokens()][Symbol.iterator]();
  }
  toString() {
    return this.value;
  }
}

export class DOMRect {
  constructor(x = 0, y = 0, width = 0, height = 0) {
    this.x = x;
    this.y = y;
    this.width = width;
    this.height = height;
  }
  get left() {
    return this.x;
  }
  get top() {
    return this.y;
  }
  get right() {
    return this.x + this.width;
  }
  get bottom() {
    return this.y + this.height;
  }
  toJSON() {
    return { x: this.x, y: this.y, width: this.width, height: this.height, top: this.top, right: this.right, bottom: this.bottom, left: this.left };
  }
  static fromRect(r) {
    return new DOMRect(r?.x, r?.y, r?.width, r?.height);
  }
}

const INLINE = new Set("a abbr b bdi br button canvas cite code data del em i img input ins kbd label mark path q s samp select small span strong sub sup svg textarea time u var video".split(" "));
const NOT_RENDERED = new Set("head script style link meta title template".split(" "));
const FOCUSABLE = 'a[href], button, input, select, textarea, [tabindex], [contenteditable="true"], [contenteditable=""], iframe, summary';
const VOID = new Set("area base br col embed hr img input link meta source track wbr".split(" "));

export class Element extends Node {
  constructor(document, localName, namespace) {
    super(document);
    this.localName = localName;
    this.namespaceURI = namespace;
    this._attrs = new Map();
    this._has = MARKED.tag.get(localName) ?? 0;
    this._style = null;
    this._classList = null;
    this._dataset = null;
    this._scrollTop = 0;
    this._scrollLeft = 0;
    this._y = 0;
    this._yAt = -1;
    this.__reactProps$0 = undefined;
  }
  get tagName() {
    return this.namespaceURI === HTML_NS ? this.localName.toUpperCase() : this.localName;
  }
  get nodeName() {
    return this.tagName;
  }
  get prefix() {
    return null;
  }
  getAttribute(name) {
    if (name === "style" && this._style !== null) return this._style.cssText;
    const value = this._attrs.get(name);
    if (value !== undefined) return value;
    const lower = lowerCase(name);
    return lower === name ? null : (this._attrs.get(lower) ?? null);
  }
  setAttribute(raw, value) {
    const text = String(value);
    const name = this.namespaceURI === HTML_NS ? lowerCase(raw) : raw;
    if (name === "style") {
      this.style.cssText = text;
      return;
    }
    if (this._attrs.get(name) === text) return;
    this._attrs.set(name, text);
    this._markFor(name, text);
    this._attributeChanged(name, text);
  }
  _markFor(name, text) {
    const bit = name === "data-testid" ? MARKED.testid.get(text) : MARKED.attribute.get(name);
    if (bit !== undefined) this._mark(bit);
  }
  _attributeChanged(name) {
    if (name === "hidden" || name === "rows" || name === "open") this._styled();
    (this._doc ?? this)._version++;
  }
  removeAttribute(raw) {
    const name = this.namespaceURI === HTML_NS ? lowerCase(raw) : raw;
    if (name === "style") {
      if (this._style !== null) this._style.cssText = "";
      return;
    }
    if (this._attrs.delete(name)) this._attributeChanged(name, null);
  }
  hasAttribute(name) {
    if (name === "style") return this._style !== null && this._style.cssText !== "";
    if (this._attrs.has(name)) return true;
    const lower = lowerCase(name);
    return lower !== name && this._attrs.has(lower);
  }
  hasAttributes() {
    return this._attrs.size > 0;
  }
  toggleAttribute(name, force) {
    const want = force === undefined ? !this.hasAttribute(name) : force;
    if (want) {
      if (!this.hasAttribute(name)) this.setAttribute(name, "");
    } else this.removeAttribute(name);
    return want;
  }
  getAttributeNames() {
    return [...this._attrs.keys()];
  }
  getAttributeNS(_, name) {
    return this.getAttribute(name);
  }
  setAttributeNS(_, name, value) {
    this.setAttribute(name, value);
  }
  removeAttributeNS(_, name) {
    this.removeAttribute(name);
  }
  hasAttributeNS(_, name) {
    return this.hasAttribute(name);
  }
  get attributes() {
    const list = [...this._attrs].map(([name, value]) => ({ name, value, localName: name, nodeName: name, specified: true }));
    if (this.hasAttribute("style")) list.push({ name: "style", value: this._style.cssText, localName: "style", nodeName: "style", specified: true });
    list.item = itemOf;
    list.getNamedItem = (name) => list.find((a) => a.name === name) ?? null;
    return list;
  }
  get id() {
    return this._attrs.get("id") ?? "";
  }
  set id(v) {
    this.setAttribute("id", v);
  }
  get className() {
    return this._attrs.get("class") ?? "";
  }
  set className(v) {
    this.setAttribute("class", v);
  }
  get classList() {
    this._classList ??= new DOMTokenList(this);
    return this._classList;
  }
  get slot() {
    return this.getAttribute("slot") ?? "";
  }
  get role() {
    return this.getAttribute("role");
  }
  get style() {
    this._style ??= new CSSStyleDeclaration(this);
    return this._style;
  }
  set style(text) {
    this.style.cssText = text;
  }
  _styled() {
    this._changed();
  }
  get dataset() {
    this._dataset ??= new Proxy(this, datasetHandler);
    return this._dataset;
  }
  get nextElementSibling() {
    return elementFrom(this.nextSibling, "nextSibling");
  }
  get previousElementSibling() {
    return elementFrom(this.previousSibling, "previousSibling");
  }
  matches(selector) {
    return matchesSelector(this, selector, this);
  }
  closest(selector) {
    for (let n = this; n !== null; n = n.parentElement) if (matchesSelector(n, selector, this)) return n;
    return null;
  }
  remove() {
    this.parentNode?.removeChild(this);
  }
  before(...nodes) {
    insertAll(this.parentNode, nodes, this);
  }
  after(...nodes) {
    insertAll(this.parentNode, nodes, this.nextSibling);
  }
  replaceWith(...nodes) {
    const { parentNode, nextSibling } = this;
    if (parentNode === null) return;
    parentNode.removeChild(this);
    insertAll(parentNode, nodes, nextSibling);
  }
  insertAdjacentElement(where, node) {
    if (where === "beforebegin") this.before(node);
    else if (where === "afterbegin") this.prepend(node);
    else if (where === "beforeend") this.append(node);
    else this.after(node);
    return node;
  }
  insertAdjacentHTML(where, html) {
    const holder = this._doc.createElement("template");
    holder.innerHTML = html;
    const nodes = [...holder.childNodes];
    if (where === "beforebegin") this.before(...nodes);
    else if (where === "afterbegin") this.prepend(...nodes);
    else if (where === "beforeend") this.append(...nodes);
    else this.after(...nodes);
  }
  get innerHTML() {
    if (this._html !== null) return this._html;
    let out = "";
    for (let n = this._first; n !== null; n = n.nextSibling) out += serialize(n);
    return out;
  }
  // Parsed on first use: most rendered prose is never inspected.
  set innerHTML(html) {
    this._html = null;
    this._clear();
    const text = html === null || html === undefined ? "" : String(html);
    if (text !== "") {
      this._html = text;
      this._mark(UNPARSED);
    }
    this._changed();
  }
  get outerHTML() {
    return serialize(this);
  }
  _materialize() {
    if (this._html === null) return;
    const html = this._html;
    this._html = null;
    parseInto(this, html);
  }
  get textContent() {
    return super.textContent;
  }
  set textContent(v) {
    super.textContent = v;
  }
  _shallowClone() {
    const copy = this._doc.createElementNS(this.namespaceURI, this.localName);
    for (const [k, v] of this._attrs) {
      copy._attrs.set(k, v);
      copy._markFor(k, v);
    }
    if (this._style !== null) copy.style.cssText = this._style.cssText;
    return copy;
  }
  attachShadow() {
    throw new Error("headless DOM: shadow roots are not supported");
  }
  get shadowRoot() {
    return null;
  }

  // ---- layout ----
  _layoutHeight() {
    if (this._height >= 0) return this._height;
    let h = 0;
    if (!NOT_RENDERED.has(this.localName) && !this._attrs.has("hidden") && this._style?.display !== "none") {
      const fixed = this._style === null ? "" : this._style.height;
      if (fixed !== "" && /^-?[\d.]+px$/.test(fixed)) h = Math.max(0, Number.parseFloat(fixed));
      else if (this._isPort()) h = this._doc._layout.portHeight;
      else if (fixed === "100%" && !this._inPort()) h = this._doc._layout.height;
      else if (this.localName === "br") h = 0;
      else if (INLINE.has(this.localName) || this.namespaceURI === SVG_NS) h = LINE;
      else {
        this._materialize();
        let inline = false;
        for (let n = this._first; n !== null; n = n.nextSibling) {
          if (n.nodeType === 3) {
            if (!inline && n._data.trim() !== "") inline = true;
          } else if (n.nodeType === 1) {
            if (INLINE.has(n.localName) || n.namespaceURI === SVG_NS) inline = true;
            else h += n._layoutHeight();
          }
        }
        if (inline) h += LINE * Math.max(1, Math.ceil(this._inlineLength() / this._doc._layout.charsPerLine));
      }
    }
    this._height = h;
    return h;
  }
  _inlineLength() {
    let length = 0;
    for (let n = this._first; n !== null; n = n.nextSibling) {
      if (n.nodeType === 3) length += n._data.length;
      else if (n.nodeType === 1 && INLINE.has(n.localName)) length += n.textContent.length;
    }
    return length;
  }
  // The scroll container of a virtual list or pane body, by the class names the build keeps from the CSS modules.
  _isPort() {
    const classes = this._attrs.get("class");
    return classes !== undefined && this._doc._layout.isPort(classes);
  }
  _inPort() {
    for (let p = this.parentElement; p !== null; p = p.parentElement) if (p._isPort()) return true;
    return false;
  }
  _width() {
    if (!this.isConnected || this._layoutHeight() === 0) return 0;
    const fixed = this._style?.width;
    if (typeof fixed === "string" && /^[\d.]+px$/.test(fixed)) return Number.parseFloat(fixed);
    return this._doc._layout.width;
  }
  _top() {
    const doc = this._doc;
    const shape = doc._shape;
    if (this._yAt === shape) return this._y;
    let y = 0;
    const transform = this._style?.transform;
    const translated = transform ? /translate(?:Y|3d)?\((?:[-\d.]+(?:px)?,\s*)?([-\d.]+)px/.exec(transform) : null;
    if (translated !== null) y += Number.parseFloat(translated[1]);
    else if (this.parentNode !== null && !INLINE.has(this.localName))
      for (let n = this.previousSibling; n !== null; n = n.previousSibling)
        if (n.nodeType === 1 && !INLINE.has(n.localName)) y += n._layoutHeight();
    const parent = this.parentElement;
    if (parent !== null) y += parent._top() - parent._scrollTop;
    // Measuring can parse content on the way, which counts as a change.
    if (doc._shape === shape) {
      this._y = y;
      this._yAt = shape;
    }
    return y;
  }
  getBoundingClientRect() {
    if (!this.isConnected) return new DOMRect();
    return new DOMRect(0, this._top(), this._width(), this._layoutHeight());
  }
  getClientRects() {
    return [this.getBoundingClientRect()];
  }
  get offsetHeight() {
    return this.isConnected ? this._layoutHeight() : 0;
  }
  get offsetWidth() {
    return this._width();
  }
  get clientHeight() {
    return this === this._doc.documentElement ? this._doc._layout.height : this.offsetHeight;
  }
  get clientWidth() {
    return this === this._doc.documentElement ? this._doc._layout.width : this.offsetWidth;
  }
  get clientTop() {
    return 0;
  }
  get clientLeft() {
    return 0;
  }
  get offsetTop() {
    const p = this.offsetParent;
    return p === null ? this._top() : this._top() - p._top() + p._scrollTop;
  }
  get offsetLeft() {
    return 0;
  }
  get offsetParent() {
    return this.isConnected && this._layoutHeight() > 0 ? this.parentElement : null;
  }
  get scrollHeight() {
    if (!this.isConnected) return 0;
    let h = 0;
    this._materialize();
    for (let n = this._first; n !== null; n = n.nextSibling) if (n.nodeType === 1) h += n._layoutHeight();
    return Math.max(h, this._layoutHeight());
  }
  get scrollWidth() {
    return this.clientWidth;
  }
  get scrollTop() {
    const max = Math.max(0, this.scrollHeight - this.clientHeight);
    if (this._scrollTop > max) {
      this._scrollTop = max;
      this._doc._shape++;
    }
    return this._scrollTop;
  }
  set scrollTop(value) {
    const max = Math.max(0, this.scrollHeight - this.clientHeight);
    const next = Math.min(max, Math.max(0, Number(value) || 0));
    if (next === this._scrollTop) return;
    this._scrollTop = next;
    this._doc._shape++;
    this._realm.scrolled(this);
  }
  get scrollLeft() {
    return this._scrollLeft;
  }
  set scrollLeft(_) {}
  scrollTo(x, y) {
    this.scrollTop = typeof x === "object" && x !== null ? (x.top ?? this._scrollTop) : (y ?? 0);
  }
  scroll(x, y) {
    this.scrollTo(x, y);
  }
  scrollBy(x, y) {
    this.scrollTop = this._scrollTop + (typeof x === "object" && x !== null ? (x.top ?? 0) : (y ?? 0));
  }
  scrollIntoView() {
    for (let p = this.parentElement; p !== null; p = p.parentElement) {
      if (!p._isPort()) continue;
      const top = this._top() - p._top();
      if (top < 0) p.scrollTop = p._scrollTop + top;
      else if (top + this.offsetHeight > p.clientHeight) p.scrollTop = p._scrollTop + top + this.offsetHeight - p.clientHeight;
      return;
    }
  }
  setPointerCapture() {}
  releasePointerCapture() {}
  hasPointerCapture() {
    return false;
  }
  animate() {
    const done = { finished: Promise.resolve(), cancel() {}, finish() {}, play() {}, pause() {}, commitStyles() {}, addEventListener() {}, removeEventListener() {}, onfinish: null, currentTime: 0, playState: "finished" };
    return done;
  }
  getAnimations() {
    return [];
  }
  checkVisibility() {
    return this.isConnected && this._layoutHeight() > 0;
  }
  requestFullscreen() {
    return Promise.reject(new TypeError("Fullscreen is not available"));
  }
}
mixin(Element.prototype, parentMixin);
typed(Element, 1);

const datasetHandler = {
  get(el, key) {
    return typeof key === "string" ? (el._attrs.get(`data-${kebab(key)}`) ?? undefined) : undefined;
  },
  set(el, key, value) {
    el.setAttribute(`data-${kebab(key)}`, value);
    return true;
  },
  deleteProperty(el, key) {
    el.removeAttribute(`data-${kebab(key)}`);
    return true;
  },
  has(el, key) {
    return typeof key === "string" && el._attrs.has(`data-${kebab(key)}`);
  },
  ownKeys(el) {
    return [...el._attrs.keys()].filter((k) => k.startsWith("data-")).map((k) => camel(k.slice(5)));
  },
  getOwnPropertyDescriptor(el, key) {
    const value = el._attrs.get(`data-${kebab(String(key))}`);
    return value === undefined ? undefined : { value, writable: true, enumerable: true, configurable: true };
  },
};

function reflectBoolean(proto, name, attribute = name.toLowerCase()) {
  Object.defineProperty(proto, name, {
    get() {
      return this._attrs.has(attribute);
    },
    set(v) {
      if (v) this.setAttribute(attribute, "");
      else this.removeAttribute(attribute);
    },
    configurable: true,
  });
}
function reflectString(proto, name, attribute = name.toLowerCase(), fallback = "") {
  Object.defineProperty(proto, name, {
    get() {
      return this._attrs.get(attribute) ?? fallback;
    },
    set(v) {
      this.setAttribute(attribute, v);
    },
    configurable: true,
  });
}

export class HTMLElement extends Element {
  constructor(document, localName) {
    super(document, localName, HTML_NS);
  }
  get tabIndex() {
    const raw = this._attrs.get("tabindex");
    return raw !== undefined ? Number.parseInt(raw, 10) : /^(a|button|input|select|textarea|iframe|summary)$/.test(this.localName) ? 0 : -1;
  }
  set tabIndex(v) {
    this.setAttribute("tabindex", v);
  }
  get contentEditable() {
    return this._attrs.get("contenteditable") ?? "inherit";
  }
  set contentEditable(v) {
    this.setAttribute("contenteditable", v);
  }
  get isContentEditable() {
    for (let n = this; n !== null; n = n.parentElement) {
      const v = n._attrs.get("contenteditable");
      if (v !== undefined) return v !== "false";
    }
    return false;
  }
  get innerText() {
    return this.textContent;
  }
  set innerText(v) {
    this.textContent = v;
  }
  get offsetParent() {
    return super.offsetParent;
  }
  _focusable() {
    return this.isConnected && this.matches(FOCUSABLE) && this.disabled !== true && this._layoutHeight() > 0 && !this._inert();
  }
  _inert() {
    for (let n = this; n !== null; n = n.parentElement) if (n._attrs.has("inert") || n._attrs.has("hidden")) return true;
    return false;
  }
  focus() {
    if (this._focusable()) this._doc._focus(this);
  }
  blur() {
    if (this._doc.activeElement === this) this._doc._focus(null);
  }
  click() {
    if (this.disabled === true) return;
    this.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, composed: true, detail: 1 }));
  }
  dispatchEvent(event) {
    if (event.type !== "click" || !(event instanceof MouseEvent)) return super.dispatchEvent(event);
    if (this.disabled === true) return true;
    const active = activationTarget(this);
    const undo = active?._preActivate?.();
    const ok = super.dispatchEvent(event);
    if (active !== null) {
      if (ok) active._activate?.(event);
      else undo?.();
    }
    return ok;
  }
  showPopover() {
    this._popoverOpen = true;
  }
  hidePopover() {
    this._popoverOpen = false;
  }
  togglePopover() {
    this._popoverOpen = !this._popoverOpen;
  }
}
reflectBoolean(HTMLElement.prototype, "hidden");
reflectBoolean(HTMLElement.prototype, "inert");
reflectString(HTMLElement.prototype, "title");
reflectString(HTMLElement.prototype, "lang");
reflectString(HTMLElement.prototype, "dir");
reflectString(HTMLElement.prototype, "accessKey");
reflectString(HTMLElement.prototype, "popover");
reflectBoolean(HTMLElement.prototype, "autofocus");
reflectString(HTMLElement.prototype, "enterKeyHint");
reflectString(HTMLElement.prototype, "inputMode");
Object.defineProperty(HTMLElement.prototype, "draggable", {
  get() {
    return this._attrs.get("draggable") === "true";
  },
  set(v) {
    this.setAttribute("draggable", v);
  },
});

function activationTarget(el) {
  for (let n = el; n !== null; n = n.parentElement) if (typeof n._activate === "function") return n;
  return null;
}

export class SVGElement extends Element {
  constructor(document, localName) {
    super(document, localName, SVG_NS);
  }
  get className() {
    return { baseVal: this._attrs.get("class") ?? "", animVal: this._attrs.get("class") ?? "" };
  }
  set className(v) {
    this.setAttribute("class", v);
  }
  focus() {}
  blur() {}
  getBBox() {
    return new DOMRect(0, 0, LINE, LINE);
  }
  getTotalLength() {
    return 0;
  }
}

const formOwner = (el) => {
  const id = el._attrs.get("form");
  return id !== undefined ? el._doc.getElementById(id) : el.closest("form");
};

export class HTMLInputElement extends HTMLElement {
  _value = null;
  _checked = null;
  files = null;
  selectionStart = 0;
  selectionEnd = 0;
  indeterminate = false;
  get type() {
    return this._attrs.get("type") ?? "text";
  }
  set type(v) {
    this.setAttribute("type", v);
  }
  get defaultValue() {
    return this._attrs.get("value") ?? "";
  }
  set defaultValue(v) {
    this.setAttribute("value", v);
  }
  get value() {
    if (this.type === "checkbox" || this.type === "radio") return this._attrs.get("value") ?? "on";
    return this._value ?? this.defaultValue;
  }
  set value(v) {
    if (this.type === "file") {
      this.files = [];
      return;
    }
    this._value = v === null ? "" : String(v);
    this.selectionStart = this.selectionEnd = this._value.length;
  }
  get defaultChecked() {
    return this._attrs.has("checked");
  }
  set defaultChecked(v) {
    this.toggleAttribute("checked", v === true);
  }
  get checked() {
    return this._checked ?? this.defaultChecked;
  }
  set checked(v) {
    this._check(v === true);
  }
  // Checkedness changes the way a browser changes it: below the `checked` property, which React overrides on each
  // node to notice script writes. Checking a radio button clears the rest of its group.
  _check(on) {
    this._checked = on;
    if (!on || this.type !== "radio" || this.name === "") return;
    for (const other of this.getRootNode().querySelectorAll('input[type="radio"]')) if (other !== this && other.name === this.name && formOwner(other) === formOwner(this)) other._checked = false;
  }
  get form() {
    return formOwner(this);
  }
  get labels() {
    return this.id === "" ? [] : this._doc.querySelectorAll(`label[for="${this.id}"]`);
  }
  get validity() {
    return { valid: true };
  }
  checkValidity() {
    return true;
  }
  reportValidity() {
    return true;
  }
  setCustomValidity() {}
  select() {
    this.selectionStart = 0;
    this.selectionEnd = this.value.length;
  }
  setSelectionRange(a, b) {
    this.selectionStart = a;
    this.selectionEnd = b;
  }
  _preActivate() {
    if (this.type !== "checkbox" && this.type !== "radio") return undefined;
    const before = this._checked ?? this.defaultChecked;
    const group = this.type === "radio" ? Array.from(this.getRootNode().querySelectorAll('input[type="radio"]')).find((o) => o.name === this.name && o !== this && o.checked) : undefined;
    this._check(this.type === "radio" ? true : !before);
    return () => {
      this._check(before);
      group?._check(true);
    };
  }
  _activate() {
    if (this.type === "checkbox" || this.type === "radio") {
      this.dispatchEvent(new Event("input", { bubbles: true }));
      this.dispatchEvent(new Event("change", { bubbles: true }));
    } else if (this.type === "submit") this.form?.requestSubmit(this);
  }
}
export class HTMLTextAreaElement extends HTMLElement {
  _value = null;
  selectionStart = 0;
  selectionEnd = 0;
  get type() {
    return "textarea";
  }
  get defaultValue() {
    return this.textContent;
  }
  set defaultValue(v) {
    this.textContent = v;
  }
  get value() {
    return this._value ?? this.defaultValue;
  }
  set value(v) {
    this._value = v === null ? "" : String(v);
    this.selectionStart = this.selectionEnd = this._value.length;
  }
  get textLength() {
    return this.value.length;
  }
  get form() {
    return formOwner(this);
  }
  checkValidity() {
    return true;
  }
  reportValidity() {
    return true;
  }
  setCustomValidity() {}
  select() {
    this.selectionStart = 0;
    this.selectionEnd = this.value.length;
  }
  setSelectionRange(a, b) {
    this.selectionStart = a;
    this.selectionEnd = b;
  }
}
export class HTMLButtonElement extends HTMLElement {
  get type() {
    return this._attrs.get("type") ?? "submit";
  }
  set type(v) {
    this.setAttribute("type", v);
  }
  get form() {
    return formOwner(this);
  }
  _activate() {
    if (this.type === "submit") this.form?.requestSubmit(this);
    else if (this.type === "reset") this.form?.reset();
  }
}
export class HTMLFormElement extends HTMLElement {
  get elements() {
    return this.querySelectorAll("button, input, select, textarea");
  }
  checkValidity() {
    return true;
  }
  reportValidity() {
    return true;
  }
  submit() {}
  requestSubmit(submitter = null) {
    this.dispatchEvent(new SubmitEvent("submit", { bubbles: true, cancelable: true, submitter }));
  }
  reset() {
    this.dispatchEvent(new Event("reset", { bubbles: true, cancelable: true }));
  }
}
export class HTMLOptionElement extends HTMLElement {
  _selected = null;
  get value() {
    return this._attrs.get("value") ?? this.textContent;
  }
  set value(v) {
    this.setAttribute("value", v);
  }
  get selected() {
    return this._selected ?? this._attrs.has("selected");
  }
  set selected(v) {
    const list = v === true ? this.closest("select") : null;
    if (list !== null && !list.multiple) for (const o of list.options) o._selected = false;
    this._selected = v === true;
  }
  get text() {
    return this.textContent;
  }
}
export class HTMLSelectElement extends HTMLElement {
  get options() {
    return this.querySelectorAll("option");
  }
  get multiple() {
    return this._attrs.has("multiple");
  }
  set multiple(v) {
    this.toggleAttribute("multiple", v === true);
  }
  get selectedIndex() {
    const options = this.options;
    const i = options.findIndex((o) => o.selected);
    return i >= 0 || options.length === 0 ? i : 0;
  }
  set selectedIndex(i) {
    this.options.forEach((o, at) => (o.selected = at === i));
  }
  get selectedOptions() {
    return this.options.filter((o) => o.selected);
  }
  get value() {
    return this.options[this.selectedIndex]?.value ?? "";
  }
  set value(v) {
    for (const o of this.options) o.selected = o.value === String(v);
  }
  get type() {
    return this.multiple ? "select-multiple" : "select-one";
  }
  get form() {
    return formOwner(this);
  }
}
export class HTMLAnchorElement extends HTMLElement {
  get href() {
    const raw = this._attrs.get("href");
    if (raw === undefined) return "";
    try {
      return new URL(raw, this.baseURI).href;
    } catch {
      return raw;
    }
  }
  set href(v) {
    this.setAttribute("href", v);
  }
  _url(part) {
    try {
      return new URL(this.href)[part];
    } catch {
      return "";
    }
  }
  get pathname() {
    return this._url("pathname");
  }
  get origin() {
    return this._url("origin");
  }
  get host() {
    return this._url("host");
  }
  get protocol() {
    return this._url("protocol");
  }
  get hash() {
    return this._url("hash");
  }
  get search() {
    return this._url("search");
  }
  _activate() {
    if (this._attrs.has("href")) this._realm.followLink(this);
  }
}
reflectString(HTMLAnchorElement.prototype, "target");
reflectString(HTMLAnchorElement.prototype, "rel");
reflectString(HTMLAnchorElement.prototype, "download");
export class HTMLLabelElement extends HTMLElement {
  get control() {
    const id = this._attrs.get("for");
    return id !== undefined ? this._doc.getElementById(id) : this.querySelector("input, select, textarea, button");
  }
  get htmlFor() {
    return this._attrs.get("for") ?? "";
  }
  set htmlFor(v) {
    this.setAttribute("for", v);
  }
  _activate(event) {
    const control = this.control;
    if (control === null || control.contains(event.target)) return;
    control.click();
  }
}
export class HTMLImageElement extends HTMLElement {
  onload = null;
  onerror = null;
  naturalWidth = 0;
  naturalHeight = 0;
  _complete = false;
  // The decoded picture, null when it did not load.
  _picture = undefined;
  get src() {
    return this._attrs.get("src") ?? "";
  }
  set src(v) {
    this.setAttribute("src", v);
  }
  _attributeChanged(name, value) {
    super._attributeChanged(name, value);
    if (name === "src" && value) this._realm.loadImage(this, value);
  }
  get complete() {
    return this._complete || this.src === "";
  }
  get currentSrc() {
    return this.src;
  }
  decode() {
    return Promise.resolve();
  }
}
reflectString(HTMLImageElement.prototype, "alt");
reflectString(HTMLImageElement.prototype, "loading");
reflectString(HTMLImageElement.prototype, "decoding");
export class HTMLCanvasElement extends HTMLElement {
  _w = 300;
  _h = 150;
  get width() {
    return this._w;
  }
  set width(v) {
    this._w = Number(v) || 0;
    this._draws = [];
  }
  get height() {
    return this._h;
  }
  set height(v) {
    this._h = Number(v) || 0;
    this._draws = [];
  }
  getContext(kind) {
    if (kind !== "2d") return null;
    this._context ??= this._realm.canvasContext(this);
    return this._context;
  }
  toBlob(callback, type = "image/png", quality) {
    const blob = this._realm.canvasBlob(this, type, quality);
    this._realm.task(() => callback(blob));
  }
  toDataURL(type = "image/png") {
    return `data:${type};base64,`;
  }
}
export class HTMLIFrameElement extends HTMLElement {
  contentWindow = null;
  contentDocument = null;
}
export class HTMLDialogElement extends HTMLElement {
  returnValue = "";
  _modal = false;
  show() {
    this.setAttribute("open", "");
  }
  showModal() {
    this._modal = true;
    this.setAttribute("open", "");
  }
  close(value) {
    if (!this.open) return;
    this._modal = false;
    this.removeAttribute("open");
    if (value !== undefined) this.returnValue = value;
    this._realm.task(() => this.dispatchEvent(new Event("close")));
  }
}
reflectBoolean(HTMLDialogElement.prototype, "open");
export class HTMLDetailsElement extends HTMLElement {}
reflectBoolean(HTMLDetailsElement.prototype, "open");
export class HTMLMediaElement extends HTMLElement {
  paused = true;
  currentTime = 0;
  duration = 0;
  volume = 1;
  muted = false;
  play() {
    return Promise.resolve();
  }
  pause() {}
  load() {}
}
export class HTMLScriptElement extends HTMLElement {}
export class HTMLLinkElement extends HTMLElement {
  sheet = null;
}
reflectString(HTMLLinkElement.prototype, "href");
reflectString(HTMLLinkElement.prototype, "rel");
export class HTMLStyleElement extends HTMLElement {
  sheet = { cssRules: [], insertRule: () => 0, deleteRule() {} };
}
export class HTMLTemplateElement extends HTMLElement {
  get content() {
    return this;
  }
}
for (const C of [HTMLInputElement, HTMLTextAreaElement, HTMLButtonElement, HTMLSelectElement, HTMLOptionElement]) {
  reflectBoolean(C.prototype, "disabled");
  reflectString(C.prototype, "name");
}
for (const C of [HTMLInputElement, HTMLTextAreaElement]) {
  reflectBoolean(C.prototype, "readOnly", "readonly");
  reflectBoolean(C.prototype, "required");
  reflectString(C.prototype, "placeholder");
}
for (const name of ["min", "max", "step", "accept", "capture", "pattern", "autocomplete"]) reflectString(HTMLInputElement.prototype, name);
reflectBoolean(HTMLInputElement.prototype, "multiple");
reflectString(HTMLButtonElement.prototype, "value");

const TAGS = {
  input: HTMLInputElement,
  textarea: HTMLTextAreaElement,
  button: HTMLButtonElement,
  form: HTMLFormElement,
  option: HTMLOptionElement,
  select: HTMLSelectElement,
  a: HTMLAnchorElement,
  label: HTMLLabelElement,
  img: HTMLImageElement,
  canvas: HTMLCanvasElement,
  iframe: HTMLIFrameElement,
  dialog: HTMLDialogElement,
  details: HTMLDetailsElement,
  audio: HTMLMediaElement,
  video: HTMLMediaElement,
  script: HTMLScriptElement,
  link: HTMLLinkElement,
  style: HTMLStyleElement,
  template: HTMLTemplateElement,
};

export class DocumentFragment extends Node {
  get nodeName() {
    return "#document-fragment";
  }
  getElementById(id) {
    return select(this, `#${id}`, false);
  }
  _shallowClone() {
    return new DocumentFragment(this._doc);
  }
}
mixin(DocumentFragment.prototype, parentMixin);
typed(DocumentFragment, 11);
export class ShadowRoot extends DocumentFragment {}

export class Range {
  constructor(document) {
    this._doc = document;
    this.startContainer = document;
    this.startOffset = 0;
    this.endContainer = document;
    this.endOffset = 0;
  }
  setStart(node, offset) {
    this.startContainer = node;
    this.startOffset = offset;
    if (this.endContainer === this._doc) this.collapse(true);
  }
  setEnd(node, offset) {
    this.endContainer = node;
    this.endOffset = offset;
  }
  setStartBefore(node) {
    this.setStart(node.parentNode, node.parentNode.childNodes.indexOf(node));
  }
  setStartAfter(node) {
    this.setStart(node.parentNode, node.parentNode.childNodes.indexOf(node) + 1);
  }
  setEndBefore(node) {
    this.setEnd(node.parentNode, node.parentNode.childNodes.indexOf(node));
  }
  setEndAfter(node) {
    this.setEnd(node.parentNode, node.parentNode.childNodes.indexOf(node) + 1);
  }
  selectNode(node) {
    this.setStartBefore(node);
    this.setEndAfter(node);
  }
  selectNodeContents(node) {
    this.startContainer = this.endContainer = node;
    this.startOffset = 0;
    this.endOffset = node.nodeType === 3 ? node.length : node.childNodes.length;
  }
  collapse(toStart) {
    if (toStart) {
      this.endContainer = this.startContainer;
      this.endOffset = this.startOffset;
    } else {
      this.startContainer = this.endContainer;
      this.startOffset = this.endOffset;
    }
  }
  get collapsed() {
    return this.startContainer === this.endContainer && this.startOffset === this.endOffset;
  }
  get commonAncestorContainer() {
    let n = this.startContainer;
    while (n !== null && !n.contains(this.endContainer)) n = n.parentNode;
    return n;
  }
  cloneRange() {
    const r = new Range(this._doc);
    Object.assign(r, this);
    return r;
  }
  getBoundingClientRect() {
    const el = this.startContainer.nodeType === 1 ? this.startContainer : this.startContainer.parentElement;
    return el === null || el === undefined ? new DOMRect() : el.getBoundingClientRect();
  }
  getClientRects() {
    return this.collapsed ? [] : [this.getBoundingClientRect()];
  }
  toString() {
    return this.startContainer === this.endContainer && this.startContainer.nodeType === 3 ? this.startContainer.data.slice(this.startOffset, this.endOffset) : "";
  }
  intersectsNode(node) {
    return node.contains(this.startContainer);
  }
  createContextualFragment(html) {
    const f = this._doc.createDocumentFragment();
    parseInto(f, html);
    return f;
  }
  detach() {}
  deleteContents() {}
  insertNode(node) {
    this.startContainer.insertBefore(node, this.startContainer.childNodes[this.startOffset] ?? null);
  }
}

export class Selection {
  constructor(document) {
    this._doc = document;
    this.anchorNode = null;
    this.anchorOffset = 0;
    this.focusNode = null;
    this.focusOffset = 0;
  }
  get rangeCount() {
    return this.anchorNode === null ? 0 : 1;
  }
  get isCollapsed() {
    return this.anchorNode === this.focusNode && this.anchorOffset === this.focusOffset;
  }
  get type() {
    return this.anchorNode === null ? "None" : this.isCollapsed ? "Caret" : "Range";
  }
  getRangeAt() {
    if (this.anchorNode === null) throw new DOMException("0 is not a valid index.", "IndexSizeError");
    const r = new Range(this._doc);
    r.startContainer = this.anchorNode;
    r.startOffset = this.anchorOffset;
    r.endContainer = this.focusNode;
    r.endOffset = this.focusOffset;
    return r;
  }
  _set(anchorNode, anchorOffset, focusNode, focusOffset) {
    if (this.anchorNode === anchorNode && this.anchorOffset === anchorOffset && this.focusNode === focusNode && this.focusOffset === focusOffset) return;
    this.anchorNode = anchorNode;
    this.anchorOffset = anchorOffset;
    this.focusNode = focusNode;
    this.focusOffset = focusOffset;
    this._doc._selectionChanged();
  }
  collapse(node, offset = 0) {
    this._set(node, offset, node, offset);
  }
  setPosition(node, offset) {
    this.collapse(node, offset);
  }
  extend(node, offset = 0) {
    this._set(this.anchorNode, this.anchorOffset, node, offset);
  }
  setBaseAndExtent(a, ao, f, fo) {
    this._set(a, ao, f, fo);
  }
  addRange(r) {
    this._set(r.startContainer, r.startOffset, r.endContainer, r.endOffset);
  }
  removeAllRanges() {
    this._set(null, 0, null, 0);
  }
  empty() {
    this.removeAllRanges();
  }
  removeRange() {
    this.removeAllRanges();
  }
  collapseToEnd() {
    this.collapse(this.focusNode, this.focusOffset);
  }
  collapseToStart() {
    this.collapse(this.anchorNode, this.anchorOffset);
  }
  containsNode(node) {
    return this.anchorNode !== null && node.contains(this.anchorNode);
  }
  modify() {}
  toString() {
    return this.rangeCount === 0 ? "" : this.getRangeAt(0).toString();
  }
}

export class TreeWalker {
  constructor(root, whatToShow = 0xffffffff, filter = null) {
    this.root = root;
    this.currentNode = root;
    this._show = whatToShow;
    this._filter = filter;
  }
  _accept(node) {
    if ((this._show & (1 << (node.nodeType - 1))) === 0) return 3;
    if (this._filter === null) return 1;
    return typeof this._filter === "function" ? this._filter(node) : this._filter.acceptNode(node);
  }
  nextNode() {
    let node = this.currentNode;
    let descend = true;
    for (;;) {
      node._materialize();
      if (descend && node._first !== null) node = node._first;
      else {
        while (node !== this.root && node.nextSibling === null) node = node.parentNode;
        if (node === this.root) return null;
        node = node.nextSibling;
      }
      const verdict = this._accept(node);
      if (verdict === 1) {
        this.currentNode = node;
        return node;
      }
      descend = verdict !== 2;
    }
  }
}

export class Document extends Node {
  constructor(realm, layout) {
    super(null);
    this._ownRealm = realm;
    this._layout = layout;
    // Counts every change of the tree or its attributes, and every change that can move something on the page.
    this._version = 0;
    this._shape = 0;
    this._active = null;
    this._selection = new Selection(this);
    this._visibility = "visible";
    this.defaultView = null;
    this.readyState = "complete";
    this.compatMode = "CSS1Compat";
    this.characterSet = "UTF-8";
    this.contentType = "text/html";
    this.designMode = "off";
    this.cookie = "";
    this.referrer = "";
    this.scrollingElement = null;
    this.fullscreenElement = null;
    this.pointerLockElement = null;
    this.styleSheets = [];
    this.adoptedStyleSheets = [];
    this.fonts = { ready: Promise.resolve(), addEventListener() {}, removeEventListener() {}, load: () => Promise.resolve([]), check: () => true };
    this.implementation = {};
  }
  get nodeName() {
    return "#document";
  }
  get documentElement() {
    return elementFrom(this._first, "nextSibling");
  }
  get head() {
    return this._head ?? null;
  }
  get body() {
    return this._body ?? null;
  }
  get title() {
    return (select(this, "title", false)?.textContent ?? "").trim();
  }
  set title(v) {
    let el = select(this, "title", false);
    if (el === null) {
      el = this.createElement("title");
      this.head.appendChild(el);
    }
    el.textContent = v;
  }
  get URL() {
    return this.defaultView.location.href;
  }
  get location() {
    return this.defaultView.location;
  }
  get activeElement() {
    return this._active ?? this.body;
  }
  get visibilityState() {
    return this._visibility;
  }
  get hidden() {
    return this._visibility !== "visible";
  }
  hasFocus() {
    return this._visibility === "visible" && this._ownRealm.focused;
  }
  createElement(name) {
    const tag = String(name).toLowerCase();
    const C = TAGS[tag] ?? HTMLElement;
    return new C(this, tag);
  }
  createElementNS(ns, name) {
    if (ns === HTML_NS || ns === null) return this.createElement(name);
    if (ns === SVG_NS) return new SVGElement(this, name);
    return new Element(this, name, ns);
  }
  createTextNode(data) {
    return new Text(this, String(data));
  }
  createComment(data) {
    return new Comment(this, String(data));
  }
  createDocumentFragment() {
    return new DocumentFragment(this);
  }
  createRange() {
    return new Range(this);
  }
  createEvent() {
    return new Event("");
  }
  createTreeWalker(root, show, filter) {
    return new TreeWalker(root, show, filter);
  }
  createNodeIterator(root, show, filter) {
    return new TreeWalker(root, show, filter);
  }
  importNode(node, deep) {
    const copy = node.cloneNode(deep);
    adopt(copy, this);
    return copy;
  }
  adoptNode(node) {
    node.parentNode?.removeChild(node);
    adopt(node, this);
    return node;
  }
  getElementById(id) {
    for (let n = this._first; n !== null; n = walk(n, this)) if (n.nodeType === 1 && n._attrs.get("id") === id) return n;
    return null;
  }
  getSelection() {
    return this._selection;
  }
  elementFromPoint() {
    return this.body;
  }
  elementsFromPoint() {
    return [this.body];
  }
  execCommand() {
    return false;
  }
  open() {
    return this;
  }
  close() {}
  write() {}
  exitFullscreen() {
    return Promise.resolve();
  }
  getAnimations() {
    return [];
  }
  _inserted(node) {
    if (node.nodeType === 1 && node._attrs.has("autofocus") && this._active === null && node.isConnected) node.focus?.();
  }
  // Removing the focused element moves focus to body without events, as browsers do.
  _removing(node) {
    if (this._active !== null && node.contains(this._active)) this._active = null;
    const s = this._selection;
    if (s.anchorNode !== null && node.contains(s.anchorNode)) s.removeAllRanges();
  }
  _focus(next) {
    const previous = this._active;
    if (previous === next) return;
    this._active = null;
    if (previous !== null) {
      previous.dispatchEvent(new FocusEvent("blur", { relatedTarget: next }));
      previous.dispatchEvent(new FocusEvent("focusout", { bubbles: true, composed: true, relatedTarget: next }));
    }
    if (this._active !== null || next === null || !next.isConnected) return;
    this._active = next;
    next.dispatchEvent(new FocusEvent("focus", { relatedTarget: previous }));
    if (this._active === next) next.dispatchEvent(new FocusEvent("focusin", { bubbles: true, composed: true, relatedTarget: previous }));
  }
  _selectionChanged() {
    this._ownRealm.selectionChanged(this);
  }
}
mixin(Document.prototype, parentMixin);
typed(Document, 9);
Object.defineProperty(Document.prototype, "ownerDocument", { get: () => null });

function walk(node, root) {
  node._materialize();
  if (node._first !== null) return node._first;
  while (node !== root) {
    if (node.nextSibling !== null) return node.nextSibling;
    node = node.parentNode;
    if (node === null) return null;
  }
  return null;
}

const ENTITIES = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'", nbsp: "\u00a0", hellip: "\u2026", mdash: "\u2014", ndash: "\u2013" };
const decode = (s) =>
  s.includes("&")
    ? s.replace(/&(?:#(\d+)|#[xX]([0-9a-fA-F]+)|(\w+));/g, (all, dec, hex, name) =>
        dec ? String.fromCodePoint(Number(dec)) : hex ? String.fromCodePoint(Number.parseInt(hex, 16)) : (ENTITIES[name] ?? all),
      )
    : s;
const escapeText = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
const escapeAttr = (s) => s.replace(/&/g, "&amp;").replace(/"/g, "&quot;");

function serialize(node) {
  if (node.nodeType === 3) return escapeText(node.data);
  if (node.nodeType === 8) return `<!--${node.data}-->`;
  const attrs = node.attributes.map((a) => ` ${a.name}="${escapeAttr(a.value)}"`).join("");
  return VOID.has(node.localName) ? `<${node.localName}${attrs}>` : `<${node.localName}${attrs}>${node.innerHTML}</${node.localName}>`;
}

// A forgiving parser for already sanitized markup (rendered Markdown, inline icons).
function parseInto(parent, html) {
  const doc = parent._doc ?? parent;
  const stack = [parent];
  const token = /<!--([\s\S]*?)-->|<\/([a-zA-Z][\w:-]*)\s*>|<([a-zA-Z][\w:-]*)((?:\s+[^\s=>/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*(\/?)>/g;
  let at = 0;
  let m;
  while ((m = token.exec(html)) !== null) {
    const top = stack[stack.length - 1];
    if (m.index > at) top.appendChild(new Text(doc, decode(html.slice(at, m.index))));
    at = token.lastIndex;
    if (m[1] !== undefined) top.appendChild(new Comment(doc, m[1]));
    else if (m[2] !== undefined) {
      const name = m[2].toLowerCase();
      for (let i = stack.length - 1; i > 0; i--)
        if (stack[i].localName.toLowerCase() === name) {
          stack.length = i;
          break;
        }
    } else {
      const svg = m[3].toLowerCase() === "svg" || top.namespaceURI === SVG_NS;
      const el = svg ? doc.createElementNS(SVG_NS, m[3]) : doc.createElement(m[3]);
      for (const a of m[4].matchAll(/([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s]+)))?/g)) el.setAttribute(a[1], decode(a[2] ?? a[3] ?? a[4] ?? ""));
      top.appendChild(el);
      if (m[5] !== "/" && !VOID.has(el.localName)) stack.push(el);
    }
  }
  if (at < html.length) stack[stack.length - 1].appendChild(new Text(doc, decode(html.slice(at))));
}

// The handler properties exist (as null) on every element and document; libraries feature-test for them.
for (const type of "abort blur change click close contextmenu copy cut dblclick drag dragend dragenter dragleave dragover dragstart drop error focus focusin focusout input invalid keydown keypress keyup load mousedown mouseenter mouseleave mousemove mouseout mouseover mouseup paste pointercancel pointerdown pointerenter pointerleave pointermove pointerout pointerover pointerup reset resize scroll scrollend select submit toggle touchcancel touchend touchmove touchstart transitionend animationend wheel".split(" ")) {
  Element.prototype[`on${type}`] = null;
  Document.prototype[`on${type}`] = null;
}

export function createDocument(realm, layout, html) {
  const doc = new Document(realm, layout);
  const root = doc.createElement("html");
  doc._link(root, null);
  doc._head = doc.createElement("head");
  doc._body = doc.createElement("body");
  root.appendChild(doc._head);
  root.appendChild(doc._body);
  doc.scrollingElement = root;
  parseInto(doc._head, html.head);
  parseInto(doc._body, html.body);
  return doc;
}

export { HTML_NS, SVG_NS };
