// How the harness operates the page: it finds the controls a person would use, by role, label or test id, and sends
// them the events a browser would. A control that is missing, hidden or disabled is reported, never bypassed.

import * as events from "../lib/events.mjs";
import { Blob, File } from "../lib/values.mjs";

// Whether `el` itself is hidden, whatever holds it.
export const hidden = (el) => el._attrs.has("hidden") || el._attrs.has("inert") || (el._style !== null && el._style.display === "none");
export function visible(el) {
  for (let n = el; n !== null; n = n.parentNode) {
    if (n.nodeType !== 1) return n.nodeType === 9;
    if (hidden(n)) return false;
  }
  return false;
}
export function enabled(el) {
  return !el.disabled && el.getAttribute("aria-disabled") !== "true";
}
export function labelOf(el) {
  return el.getAttribute("aria-label") ?? el.textContent.trim();
}
export function find(root, selector, test) {
  return root.querySelectorAll(selector).find((el) => visible(el) && (test === undefined || test(el))) ?? null;
}
export function findAll(root, selector, test) {
  return root.querySelectorAll(selector).filter((el) => visible(el) && (test === undefined || test(el)));
}
export const button = (root, label) => find(root, "button, [role=button], [role=menuitem]", (el) => (label instanceof RegExp ? label.test(labelOf(el)) : labelOf(el) === label));

// ---- React ----
// The committed fibers from `el` up to the root, nearest first. A DOM node keeps whichever of its two fibers created
// it, so each one is looked up again among the children of its committed parent.
function lineage(el) {
  const path = [];
  for (let f = el.__reactFiber$0 ?? null; f !== null; f = f.return) path.push(f);
  if (path.length === 0) return path;
  let current = path.at(-1).stateNode.current;
  path[path.length - 1] = current;
  for (let i = path.length - 2; i >= 0; i--) {
    const wanted = path[i];
    let child = current.child;
    while (child !== null && child !== wanted && child !== wanted.alternate) child = child.sibling;
    if (child === null) return path.slice(i + 1);
    path[i] = current = child;
  }
  return path;
}
// The nearest component at or above `el` whose props satisfy `test`.
export function propsAbove(el, test) {
  for (const { memoizedProps: p } of lineage(el)) if (p !== null && typeof p === "object" && test(p)) return p;
  return null;
}
// The first value satisfying `test` that a component at or above `el` keeps in its hooks.
export function stateAbove(el, test) {
  for (const { memoizedState } of lineage(el))
    for (let hook = memoizedState; hook !== null && typeof hook === "object" && "next" in hook; hook = hook.next) if (test(hook.memoizedState)) return hook.memoizedState;
  return null;
}
// The first component below the React root element whose props satisfy `test`, in tree order.
export function propsBelow(rootEl, test) {
  const key = Object.keys(rootEl).find((k) => k.startsWith("__reactContainer$"));
  if (key === undefined) return null;
  const rest = [rootEl[key].stateNode.current];
  while (rest.length > 0) {
    const f = rest.pop();
    const p = f.memoizedProps;
    if (p !== null && typeof p === "object" && typeof f.type !== "string" && test(p)) return p;
    if (f.sibling !== null) rest.push(f.sibling);
    if (f.child !== null) rest.push(f.child);
  }
  return null;
}
function hookAbove(el, test) {
  for (const f of lineage(el)) {
    if (typeof f.type === "string") continue;
    for (let h = f.memoizedState; h !== null && typeof h === "object" && "next" in h; h = h.next) {
      const s = h.memoizedState;
      if (s !== null && typeof s === "object" && test(s)) return s;
    }
  }
  return null;
}

// ---- input ----
export class Page {
  constructor(realm) {
    this.realm = realm;
    this.window = realm.window;
    this.document = realm.window.document;
    this.mobile = realm.window.innerWidth < 900;
  }
  // Lets everything the last event caused finish, as the time between two human actions would.
  settled() {
    return this.realm.until(() => true);
  }
  // Moves the pointer from whatever it is over to `el`, or off the page.
  point(el) {
    const from = this.realm.pointed;
    if (from === el) return;
    this.realm.pointed = el;
    const move = (target, kind, relatedTarget) => {
      if (target === null || !target.isConnected) return;
      const at = { bubbles: true, cancelable: true, composed: true, view: this.window, relatedTarget };
      target.dispatchEvent(new events.PointerEvent(`pointer${kind}`, { ...at, pointerId: 1, pointerType: "mouse", isPrimary: true }));
      target.dispatchEvent(new events.MouseEvent(`mouse${kind}`, at));
    };
    move(from, "out", el);
    move(el, "over", from);
  }
  async click(el) {
    if (!this.press(el)) return false;
    await this.settled();
    return true;
  }
  // A click whose consequences the page has not drawn yet.
  press(el) {
    if (el === null || !visible(el) || el.disabled) return false;
    const at = { bubbles: true, cancelable: true, composed: true, view: this.window, detail: 1 };
    const pointer = { ...at, pointerId: 1, pointerType: "mouse", isPrimary: true };
    this.point(el);
    el.dispatchEvent(new events.PointerEvent("pointerdown", { ...pointer, buttons: 1 }));
    if (el.dispatchEvent(new events.MouseEvent("mousedown", { ...at, buttons: 1 }))) {
      const target = focusable(el);
      if (target !== null) target.focus();
      else this.document.activeElement?.blur?.();
    }
    el.dispatchEvent(new events.PointerEvent("pointerup", pointer));
    el.dispatchEvent(new events.MouseEvent("mouseup", at));
    el.click();
    return true;
  }
  async key(el, key, init) {
    const proceed = this.stroke(el, key, init);
    await this.settled();
    return proceed;
  }
  // A key whose consequences the page has not drawn yet.
  stroke(el, key, init = {}) {
    const at = { bubbles: true, cancelable: true, composed: true, key, code: key.length === 1 ? `Key${key.toUpperCase()}` : key, keyCode: KEY_CODES[key] ?? key.toUpperCase().charCodeAt(0), ...init };
    const proceed = el.dispatchEvent(new events.KeyboardEvent("keydown", at));
    el.dispatchEvent(new events.KeyboardEvent("keyup", at));
    return proceed;
  }
  // Replaces the whole content of a text field or of the rich composer editor.
  async type(el, text) {
    el.focus();
    const view = editorView(el);
    if (view !== null) {
      if (!view.editable) return false;
      const { state } = view;
      const tr = text === "" ? state.tr.delete(0, state.doc.content.size) : state.tr.insertText(text, 0, state.doc.content.size);
      view.dispatch(tr);
    } else {
      if (el.disabled || el.readOnly) return false;
      const proto = Object.getPrototypeOf(el);
      Object.getOwnPropertyDescriptor(proto, "value").set.call(el, text);
      el.dispatchEvent(new events.InputEvent("input", { bubbles: true, data: text, inputType: "insertText" }));
      el.dispatchEvent(new events.Event("change", { bubbles: true }));
    }
    await this.settled();
    return true;
  }
  // Picks an entry of a native list. One that is picked already changes nothing.
  async choose(el, value) {
    if (!visible(el) || el.disabled || !el.options.some((o) => o.value === value && !o.disabled)) return false;
    el.focus();
    if (el.value === value) return true;
    el.value = value;
    el.dispatchEvent(new events.InputEvent("input", { bubbles: true }));
    el.dispatchEvent(new events.Event("change", { bubbles: true }));
    await this.settled();
    return true;
  }
  // Types at the end of the rich composer editor.
  async append(el, text) {
    el.focus();
    const view = editorView(el);
    if (view === null || !view.editable) return false;
    const end = view.state.doc.content.size;
    view.dispatch(view.state.tr.insertText(text, end, end));
    await this.settled();
    return true;
  }
  async files(input, images) {
    input.files = images.map(({ name, bytes }) => new File([new Uint8Array(Buffer.from(bytes, "base64"))], name, { type: mediaType(name), lastModified: this.realm.now }));
    input.dispatchEvent(new events.Event("input", { bubbles: true }));
    input.dispatchEvent(new events.Event("change", { bubbles: true }));
    await this.settled();
  }
}

export function editorView(el) {
  const ref = hookAbove(el, (s) => typeof s.current?.dispatch === "function" && s.current.dom !== undefined && s.current.state !== undefined);
  return ref?.current ?? null;
}
export function editorText(el) {
  const view = editorView(el);
  if (view === null) return el.value ?? el.textContent;
  const { doc } = view.state;
  return doc.textBetween(0, doc.content.size, "\n", (node) => node.textContent || (node.type.spec.leafText?.(node) ?? ""));
}

function focusable(el) {
  for (let n = el; n !== null; n = n.parentElement) if (n.tabIndex >= 0 || n.isContentEditable) return n.disabled ? null : n;
  return null;
}
const KEY_CODES = { Enter: 13, Escape: 27, Tab: 9, Backspace: 8, ArrowUp: 38, ArrowDown: 40 };
const TYPES = { png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif", webp: "image/webp", txt: "text/plain", pdf: "application/pdf" };
const mediaType = (name) => TYPES[name.split(".").at(-1).toLowerCase()] ?? "application/octet-stream";
export { Blob };
