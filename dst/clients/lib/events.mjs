// Event and EventTarget for the headless browser. Listener errors go to the realm (window.onerror), as in a page.

export class Event {
  constructor(type, init) {
    this.type = String(type);
    this.bubbles = init?.bubbles === true;
    this.cancelable = init?.cancelable === true;
    this.composed = init?.composed === true;
    this.defaultPrevented = false;
    this.target = null;
    this.currentTarget = null;
    this.eventPhase = 0;
    this.isTrusted = false;
    this.timeStamp = 0;
    this._stop = false;
    this._stopNow = false;
    this._path = null;
  }
  preventDefault() {
    if (this.cancelable) this.defaultPrevented = true;
  }
  stopPropagation() {
    this._stop = true;
  }
  stopImmediatePropagation() {
    this._stop = true;
    this._stopNow = true;
  }
  composedPath() {
    return this._path ?? [];
  }
  get cancelBubble() {
    return this._stop;
  }
  set cancelBubble(v) {
    if (v) this._stop = true;
  }
  get returnValue() {
    return !this.defaultPrevented;
  }
  set returnValue(v) {
    if (v === false) this.preventDefault();
  }
  get srcElement() {
    return this.target;
  }
  initEvent(type, bubbles, cancelable) {
    this.type = type;
    this.bubbles = bubbles === true;
    this.cancelable = cancelable === true;
  }
}
Object.assign(Event, { NONE: 0, CAPTURING_PHASE: 1, AT_TARGET: 2, BUBBLING_PHASE: 3 });

const derive = (Base, defaults) =>
  class extends Base {
    constructor(type, init) {
      super(type, init);
      for (const key in defaults) this[key] = init?.[key] ?? defaults[key];
    }
  };
export const CustomEvent = derive(Event, { detail: null });
export const UIEvent = derive(Event, { detail: 0, view: null });
const modifiers = { ctrlKey: false, shiftKey: false, altKey: false, metaKey: false };
class WithModifiers extends UIEvent {
  getModifierState(key) {
    return { Control: this.ctrlKey, Shift: this.shiftKey, Alt: this.altKey, Meta: this.metaKey }[key] === true;
  }
}
export const MouseEvent = derive(WithModifiers, {
  ...modifiers,
  button: 0,
  buttons: 0,
  clientX: 0,
  clientY: 0,
  screenX: 0,
  screenY: 0,
  pageX: 0,
  pageY: 0,
  movementX: 0,
  movementY: 0,
  relatedTarget: null,
});
export const PointerEvent = derive(MouseEvent, { pointerId: 1, pointerType: "mouse", isPrimary: true, width: 1, height: 1, pressure: 0 });
export const WheelEvent = derive(MouseEvent, { deltaX: 0, deltaY: 0, deltaZ: 0, deltaMode: 0 });
export const DragEvent = derive(MouseEvent, { dataTransfer: null });
export const KeyboardEvent = derive(WithModifiers, { ...modifiers, key: "", code: "", location: 0, repeat: false, isComposing: false, keyCode: 0, charCode: 0, which: 0 });
export const InputEvent = derive(UIEvent, { data: null, inputType: "", isComposing: false, dataTransfer: null });
export const FocusEvent = derive(UIEvent, { relatedTarget: null });
export const CompositionEvent = derive(UIEvent, { data: "" });
export const TouchEvent = derive(WithModifiers, { ...modifiers, touches: [], targetTouches: [], changedTouches: [] });
export const ClipboardEvent = derive(Event, { clipboardData: null });
export const SubmitEvent = derive(Event, { submitter: null });
export const MessageEvent = derive(Event, { data: null, origin: "", lastEventId: "", source: null, ports: [] });
export const CloseEvent = derive(Event, { code: 0, reason: "", wasClean: false });
export const ErrorEvent = derive(Event, { message: "", filename: "", lineno: 0, colno: 0, error: null });
export const PromiseRejectionEvent = derive(Event, { promise: null, reason: undefined });
export const PopStateEvent = derive(Event, { state: null });
export const HashChangeEvent = derive(Event, { oldURL: "", newURL: "" });
export const StorageEvent = derive(Event, { key: null, oldValue: null, newValue: null, url: "", storageArea: null });
export const PageTransitionEvent = derive(Event, { persisted: false });
export const TransitionEvent = derive(Event, { propertyName: "", elapsedTime: 0, pseudoElement: "" });
export const AnimationEvent = derive(Event, { animationName: "", elapsedTime: 0, pseudoElement: "" });
export const ToggleEvent = derive(Event, { oldState: "", newState: "" });
export const ProgressEvent = derive(Event, { lengthComputable: false, loaded: 0, total: 0 });

// The property that holds the one handler set as `on<type>`.
const properties = new Map();
function propertyOf(type) {
  let name = properties.get(type);
  if (name === undefined) properties.set(type, (name = `on${type}`));
  return name;
}
const NO_LISTENERS = Object.freeze([]);

export class EventTarget {
  _listeners = null;

  addEventListener(type, callback, options) {
    if (callback === null || callback === undefined) return;
    const capture = typeof options === "boolean" ? options : options?.capture === true;
    const signal = typeof options === "object" && options !== null ? options.signal : undefined;
    if (signal?.aborted) return;
    this._listeners ??= new Map();
    let list = this._listeners.get(type);
    if (list === undefined) this._listeners.set(type, (list = []));
    for (const l of list) if (l.callback === callback && l.capture === capture) return;
    const listener = { callback, capture, once: typeof options === "object" && options?.once === true, removed: false };
    list.push(listener);
    signal?.addEventListener("abort", () => this.removeEventListener(type, callback, capture), { once: true });
  }

  removeEventListener(type, callback, options) {
    const list = this._listeners?.get(type);
    if (list === undefined) return;
    const capture = typeof options === "boolean" ? options : options?.capture === true;
    const i = list.findIndex((l) => l.callback === callback && l.capture === capture);
    if (i < 0) return;
    list[i].removed = true;
    this._listeners.set(type, list.slice(0, i).concat(list.slice(i + 1)));
  }

  // Overridden by nodes: the event path from the target outwards.
  _eventPath() {
    return [this];
  }

  dispatchEvent(event) {
    const path = this._eventPath();
    event.target = this;
    event._path = path;
    event._stop = false;
    event._stopNow = false;
    const realm = this._realm ?? null;
    const win = realm?.window ?? null;
    const outer = win === null ? undefined : win.event;
    if (win !== null) win.event = event;
    if (realm !== null && event.timeStamp === 0) event.timeStamp = realm.elapsed();
    try {
      for (let i = path.length - 1; i > 0 && !event._stop; i--) {
        event.eventPhase = 1;
        path[i]._invoke(event, true, realm);
      }
      if (!event._stop) {
        event.eventPhase = 2;
        this._invoke(event, true, realm);
        if (!event._stopNow) this._invoke(event, false, realm);
      }
      if (event.bubbles) {
        for (let i = 1; i < path.length && !event._stop; i++) {
          event.eventPhase = 3;
          path[i]._invoke(event, false, realm);
        }
      }
    } finally {
      if (win !== null) win.event = outer;
      event.eventPhase = 0;
      event.currentTarget = null;
    }
    return !event.defaultPrevented;
  }

  _invoke(event, capture, realm) {
    event.currentTarget = this;
    const list = this._listeners?.get(event.type) ?? NO_LISTENERS;
    for (let i = 0; i < list.length; i++) {
      const listener = list[i];
      if (listener.capture !== capture || listener.removed) continue;
      if (listener.once) this.removeEventListener(event.type, listener.callback, capture);
      this._call(listener.callback, event, realm);
      if (event._stopNow) return;
    }
    if (!capture) {
      const handler = this[propertyOf(event.type)];
      if (typeof handler === "function") this._call(handler, event, realm);
    }
  }

  _call(callback, event, realm) {
    try {
      if (typeof callback === "function") {
        const result = callback.call(this, event);
        if (result === false && event.type !== "error") event.preventDefault();
      } else callback.handleEvent(event);
    } catch (error) {
      if (realm === null) throw error;
      realm.reportError(error);
    }
  }
}
