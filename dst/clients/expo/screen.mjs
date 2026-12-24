// Finding controls on the headless phone's screen and touching them. A control is a host element: it carries the
// props the app gave the native view, so pressing it runs what the app would run.

const CHILDLESS = [];
const childrenOf = (node) => node.children ?? CHILDLESS;

// Depth first, in render order. `enter` may refuse a subtree.
export function* walk(node, enter = () => true) {
  if (node.tag === "TEXT" || node.isHidden) return;
  if (node.tag !== "CONTAINER") {
    if (!enter(node)) return;
    yield node;
  }
  for (const child of childrenOf(node)) yield* walk(child, enter);
}
export function find(node, test) {
  if (node === null) return null;
  for (const el of walk(node)) if (test(el)) return el;
  return null;
}
export function findAll(node, test) {
  const out = [];
  if (node !== null) for (const el of walk(node)) if (test(el)) out.push(el);
  return out;
}
export const testId = (id) => (el) => el.props.testID === id;

export function textOf(node) {
  if (node.tag === "TEXT") return node.isHidden ? "" : node.text;
  if (node.isHidden) return "";
  if (node.type === "Markdown") return node.props.markdown ?? "";
  let text = "";
  for (const child of childrenOf(node)) text += textOf(child);
  return text;
}
export const labelOf = (el) => el.props.accessibilityLabel ?? textOf(el);
export const enabled = (el) => el.props.disabled !== true && el.props.accessibilityState?.disabled !== true && typeof el.props.onPress === "function";
const pressable = (el) => typeof el.props.onPress === "function" || el.type === "Pressable";
const matches = (label, wanted) => (wanted instanceof RegExp ? wanted.test(label) : label === wanted);
export const button = (node, wanted) => find(node, (el) => pressable(el) && matches(labelOf(el), wanted));

// ---- React's side of an element ----
// Keys and the props of the component that drew it. An element's fiber may be the previous render's copy, so only
// what does not change between renders is read off it, or the copy the root holds now.
export function* fibersAbove(el) {
  for (let f = el.internalInstanceHandle; f !== null; f = f.return) yield f;
}
export function propsAbove(el, test) {
  const above = [...fibersAbove(el)];
  // Going down from the root, the copy a parent points to is the one on screen.
  let shown = above.pop().stateNode.current;
  const path = [shown];
  while (above.length > 0) {
    const wanted = above.pop();
    let child = shown.child;
    while (child !== null && child !== wanted && child !== wanted.alternate) child = child.sibling;
    if (child === null) return null;
    path.push((shown = child));
  }
  for (const f of path.reverse()) {
    const props = f.memoizedProps;
    if (props !== null && typeof props === "object" && typeof f.type !== "string" && test(props)) return props;
  }
  return null;
}
export function keyAbove(el, test) {
  for (const f of fibersAbove(el)) if (f.key !== null && test(f.key)) return f.key;
  return null;
}

// ---- what is in front ----
const isScreen = (el) => el.type === "Screen";
// The routes on screen from the back to the front, down through nested stacks.
export function screens(container) {
  const out = [];
  const enter = (el) => !isScreen(el) || el.props.focused;
  if (container !== null) for (const el of walk(container, enter)) if (isScreen(el)) out.push(el);
  return out;
}
export const modals = (container) => {
  const out = [];
  if (container !== null) for (const el of walk(container, (e) => !isScreen(e) || e.props.focused)) if (el.type === "Modal") out.push(el);
  return out;
};
// The screen a session is read on, whether or not a sheet covers it.
export function conversationScreen(container) {
  let found = null;
  if (container !== null)
    for (const el of walk(container)) if (isScreen(el) && (el.props.route.name === "Conversation" || el.props.route.name === "Subagent")) found = el;
  return found;
}
const EVENT = () => ({ nativeEvent: { pageX: 0, pageY: 0, locationX: 0, locationY: 0, timestamp: 0 }, persist() {}, preventDefault() {}, stopPropagation() {} });

export class Phone {
  constructor(realm) {
    this.realm = realm;
    this.device = realm.device;
  }
  get container() {
    return this.device.root;
  }
  // The front screen's own element: a screen below it, covered or not, takes no touch.
  get screen() {
    return screens(this.container).at(-1) ?? null;
  }
  get route() {
    return this.screen?.props.route ?? null;
  }
  settled() {
    return this.realm.until(() => true);
  }
  until(ready, patience) {
    return this.realm.until(ready, patience);
  }
  async press(el, handler = "onPress") {
    if (el === null || this.device.dialogs.length > 0 || el.props.disabled === true || typeof el.props[handler] !== "function") return false;
    this.device.event(() => {
      if (handler === "onPress") el.props.onPressIn?.(EVENT());
      el.props[handler](EVENT());
      if (handler === "onPress") el.props.onPressOut?.(EVENT());
    });
    await this.settled();
    return true;
  }
  // Presses a button of the dialog on top.
  async choose(label) {
    const dialog = this.device.dialogs.at(-1);
    const chosen = dialog?.buttons.find((b) => matches(b.label, label));
    if (chosen === undefined) return false;
    this.device.dialogs.pop();
    this.device.event(() => chosen.onPress?.());
    await this.settled();
    return true;
  }
  // Android's back: the top dialog, then the top modal, then the app's own handlers.
  async back() {
    const { device } = this;
    const dialog = device.dialogs.at(-1);
    if (dialog !== undefined) {
      if (!dialog.cancelable) return false;
      device.dialogs.pop();
      device.event(() => dialog.onDismiss?.());
    } else {
      const modal = modals(this.container).at(-1);
      if (modal !== undefined) device.event(() => modal.props.onRequestClose?.(EVENT()));
      else if (!device.event(() => device.emit("back:hardwareBackPress"))) device.exit();
    }
    await this.settled();
    return true;
  }
  // Replaces the text of a field, or adds to its end.
  async type(el, text, { append = false } = {}) {
    if (el === null || el.props.editable === false) return false;
    const { input } = el.props;
    input.focus();
    await this.settled();
    const next = append ? input.text + text : text;
    input.text = next;
    this.device.event(() => {
      input.props.onChange?.({ nativeEvent: { text: next, target: 0, eventCount: 0 } });
      input.props.onChangeText?.(next);
    });
    await this.settled();
    // React Native puts a controlled field back to its value when the app did not take the change.
    if (input.props.value !== undefined && input.props.value !== null) input.text = input.props.value;
    return true;
  }
}
