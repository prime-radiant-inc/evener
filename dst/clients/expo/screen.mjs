// Finding controls on the headless phone's screen and touching them. A control is a host element: it carries the
// props the app gave the native view, so pressing it runs what the app would run.

// Depth first, in render order: calls `test` until it answers true, and answers with that element. `enter` may refuse a
// subtree.
function seek(node, test, enter) {
  if (node.tag === "TEXT" || node.isHidden) return null;
  if (node.tag !== "CONTAINER") {
    if (enter !== undefined && !enter(node)) return null;
    if (test(node)) return node;
  }
  const { children } = node;
  if (children !== undefined && children !== null)
    for (let i = 0; i < children.length; i++) {
      const found = seek(children[i], test, enter);
      if (found !== null) return found;
    }
  return null;
}
export const find = (node, test, enter) => (node === null ? null : seek(node, test, enter));
export function findAll(node, test, enter) {
  const out = [];
  if (node !== null)
    seek(
      node,
      (el) => {
        if (test(el)) out.push(el);
        return false;
      },
      enter,
    );
  return out;
}
export const testId = (id) => (el) => el.props.testID === id;

export function textOf(node) {
  if (node.tag === "TEXT") return node.isHidden ? "" : node.text;
  if (node.isHidden) return "";
  if (node.type === "Markdown") return node.props.markdown ?? "";
  let text = "";
  for (const child of node.children ?? []) text += textOf(child);
  return text;
}
export const labelOf = (el) => el.props.accessibilityLabel ?? textOf(el);
export const enabled = (el) => el.props.disabled !== true && el.props.accessibilityState?.disabled !== true && typeof el.props.onPress === "function";
const pressable = (el) => typeof el.props.onPress === "function" || el.type === "Pressable";
export const matches = (label, wanted) => (wanted instanceof RegExp ? wanted.test(label) : label === wanted);
export const button = (node, wanted) => find(node, (el) => pressable(el) && matches(labelOf(el), wanted));

// ---- React's side of an element ----
// Keys and the props of the component that drew it. An element's fiber may be the previous render's copy, so only
// what does not change between renders is read off it, or the copy the root holds now.
function fibersAbove(el) {
  const out = [];
  for (let f = el.internalInstanceHandle; f !== null; f = f.return) out.push(f);
  return out;
}
// The components around an element, from the inside out, as they are on screen. Going down from the root, the copy a
// parent points to is that one.
function shownAbove(el) {
  const above = fibersAbove(el);
  let shown = above.pop().stateNode.current;
  const path = [shown];
  while (above.length > 0) {
    const wanted = above.pop();
    let child = shown.child;
    while (child !== null && child !== wanted && child !== wanted.alternate) child = child.sibling;
    if (child === null) return [];
    path.push((shown = child));
  }
  return path.reverse().filter((f) => typeof f.type !== "string");
}
export function propsAbove(el, test) {
  for (const { memoizedProps: props } of shownAbove(el)) if (props !== null && typeof props === "object" && test(props)) return props;
  return null;
}
// What the component that computed `value` with useMemo computed it from.
export function sourcesOf(el, value) {
  for (const f of shownAbove(el))
    for (let hook = f.memoizedState; typeof hook?.next === "object"; hook = hook.next) {
      const memo = hook.memoizedState;
      if (Array.isArray(memo) && memo.length === 2 && memo[0] === value && Array.isArray(memo[1])) return memo[1];
    }
  return [];
}
export function keyAbove(el, test) {
  for (const f of fibersAbove(el)) if (f.key !== null && test(f.key)) return f.key;
  return null;
}

// ---- what is in front ----
const isScreen = (el) => el.type === "Screen";
const inFront = (el) => !isScreen(el) || el.props.focused;
// The routes on screen from the back to the front, down through nested stacks.
export const screens = (container) => findAll(container, isScreen, inFront);
export const modals = (container) => findAll(container, (el) => el.type === "Modal", inFront);
// The screen a session is read on, whether or not a sheet covers it.
export const conversationScreen = (container) =>
  findAll(container, (el) => isScreen(el) && (el.props.route.name === "Conversation" || el.props.route.name === "Subagent")).at(-1) ?? null;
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
    const before = device.dialogs.length;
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
    // A page with something unfinished on it asks before it goes. Whoever leaves gives that up.
    const asked = device.dialogs.length > before ? device.dialogs.at(-1).buttons.find((b) => b.style === "destructive") : undefined;
    if (asked !== undefined) await this.choose(asked.label);
    return true;
  }
  // Puts away what stands in the way since something else was interrupted: a message is read, a question is answered
  // with no.
  async clearDialogs() {
    for (let i = 0; i < 5 && this.device.dialogs.length > 0; i++) {
      const dialog = this.device.dialogs.at(-1);
      const no = dialog.buttons.length === 1 ? dialog.buttons[0] : dialog.buttons.find((b) => b.style === "cancel");
      if (no === undefined || !(await this.choose(no.label))) return;
    }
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
