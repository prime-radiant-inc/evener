// React Native's JavaScript surface as the app uses it, on Android. Every native view becomes one host element that
// carries the component's own props, so an action can press exactly what a finger would, and nothing else.
// `__device` is the phone: it owns focus, dialogs, storage, app state and layout (device.mjs).

import { createContext, createElement as h, PureComponent, useContext, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useState, useSyncExternalStore } from "react";
import { jsx } from "react/jsx-runtime";

const device = __device;
const nothing = () => {};
const subscription = (remove) => ({ remove });

// ---- layout ----
// A nominal layout: every view reports a size once it is mounted, and list cells report where they stand.
const CellFrame = createContext(null);
const VIEW_HEIGHT = 44;

function useLayout(onLayout, y, height, width = device.window.width) {
  const wanted = onLayout !== undefined && onLayout !== null;
  const [box] = useState(() => ({ onLayout }));
  useLayoutEffect(() => {
    box.onLayout = onLayout;
  });
  useEffect(() => {
    if (!wanted) return;
    return device.layout(() => box.onLayout?.({ nativeEvent: { layout: { x: 0, y, width, height } } }));
  }, [box, wanted, y, height, width]);
}

function Measured({ props, name }) {
  const frame = useContext(CellFrame);
  useLayout(props.onLayout, frame?.y ?? 0, frame?.height ?? VIEW_HEIGHT);
  const view = h(name, props);
  return frame === null ? view : h(CellFrame, { value: null }, view);
}

const node = () => ({ focus: nothing, blur: nothing, setNativeProps: nothing, measure: (done) => done?.(0, 0, device.window.width, VIEW_HEIGHT, 0, 0), measureInWindow: (done) => done?.(0, 0, device.window.width, VIEW_HEIGHT), measureLayout: nothing });
function useNode(ref, make = node) {
  const [value] = useState(make);
  useImperativeHandle(ref, () => value, [value]);
  return value;
}
function Referenced({ name, viewRef, props }) {
  useNode(viewRef);
  return props.onLayout ? h(Measured, { name, props }) : h(name, props);
}
// Most views have neither a ref nor a layout handler, and their element takes the component's props as they are.
const plain = (name) => {
  const component = (props) => (props.ref || props.onLayout ? watched(name, props) : jsx(name, props));
  component.displayName = name;
  return component;
};
function watched(name, { ref, ...props }) {
  return ref ? h(Referenced, { name, viewRef: ref, props }) : h(Measured, { name, props });
}

export const View = plain("View");
export const Text = plain("Text");
export const ActivityIndicator = plain("ActivityIndicator");
export const Switch = plain("Switch");
export const KeyboardAvoidingView = View;

// ---- pictures ----
// The native view loads its source once it is on screen, and again when the address or the headers change.
const Picture = plain("Image");
export function Image(props) {
  const { source } = props;
  const { uri, headers } = Array.isArray(source) ? (source[0] ?? {}) : (source ?? {});
  const [view] = useState(() => ({ props, picture: undefined }));
  useLayoutEffect(() => {
    view.props = props;
  });
  const sent = JSON.stringify(headers ?? {});
  useLayoutEffect(() => {
    if (uri === undefined) return;
    let wanted = true;
    view.picture = undefined;
    view.props.onLoadStart?.({ nativeEvent: {} });
    device.picture(uri, JSON.parse(sent), (picture) => {
      if (!wanted) return;
      view.picture = picture;
      const { onLoad, onError, onLoadEnd } = view.props;
      if (picture === null) onError?.({ nativeEvent: { error: "the picture did not load" } });
      else onLoad?.({ nativeEvent: { source: { uri, width: picture.width, height: picture.height } } });
      onLoadEnd?.({ nativeEvent: {} });
    });
    return () => {
      wanted = false;
    };
  }, [view, uri, sent]);
  return h(Picture, { ...props, view });
}
const fetched = (uri, headers = {}) =>
  new Promise((resolve, reject) => {
    device.picture(uri, headers, (picture) => (picture === null ? reject(new Error(`the picture ${uri} did not load`)) : resolve(picture)));
  });
Image.getSizeWithHeaders = (uri, headers, done, failed) => {
  const size = fetched(uri, headers).then(({ width, height }) => ({ width, height }));
  if (done === undefined) return size;
  size.then(({ width, height }) => done(width, height), failed ?? nothing);
};
Image.getSize = (uri, done, failed) => Image.getSizeWithHeaders(uri, {}, done, failed);
Image.prefetch = (uri) => fetched(uri).then(() => true);

const RELEASED = Object.freeze({ pressed: false, hovered: false, focused: false });
const Touchable = plain("Pressable");
export function Pressable(props) {
  const { children } = props;
  return Touchable(typeof children === "function" ? { ...props, children: children(RELEASED) } : props);
}

// ---- text input ----
export function TextInput({ ref, ...props }) {
  const input = useNode(ref, () => device.input());
  useLayoutEffect(() => input.committed(props));
  useEffect(() => {
    if (props.autoFocus) input.focus();
    return () => input.unmounted();
  }, [input]);
  useLayout(props.onLayout, 0, VIEW_HEIGHT);
  return h("TextInput", { ...props, input });
}
TextInput.State = { currentlyFocusedInput: () => device.focused, blurTextInput: (input) => input?.blur() };

// ---- scrolling ----
const VIEWPORT = 600;
const CELL = 60;

class Scroller {
  props = {};
  offset = 0;
  content = 0;
  announced = null;
  event() {
    return {
      nativeEvent: {
        contentOffset: { x: 0, y: this.offset },
        contentSize: { width: device.window.width, height: this.content },
        layoutMeasurement: { width: device.window.width, height: VIEWPORT },
        contentInset: { top: 0, left: 0, bottom: 0, right: 0 },
        zoomScale: 1,
      },
      persist: nothing,
    };
  }
  get end() {
    return Math.max(0, this.content - VIEWPORT);
  }
  moveTo(offset) {
    const to = Math.min(Math.max(0, offset), this.end);
    if (to === this.offset) return;
    this.offset = to;
    device.layout(() => this.props.onScroll?.(this.event()));
  }
  // A finger: drag to `offset` and let go there.
  drag(offset) {
    this.props.onScrollBeginDrag?.(this.event());
    this.offset = Math.min(Math.max(0, offset), this.end);
    this.props.onScroll?.(this.event());
    this.props.onScrollEndDrag?.(this.event());
    this.reachedEnd();
  }
  sized(content) {
    if (this.content === content) return;
    this.content = content;
    if (this.offset > this.end) this.offset = this.end;
    device.layout(() => {
      this.props.onContentSizeChange?.(device.window.width, content);
      this.reachedEnd();
    });
  }
  // VirtualizedList asks for more once per content length while its end is near.
  reachedEnd() {
    const { onEndReached, onEndReachedThreshold = 2 } = this.props;
    if (!onEndReached || this.announced === this.content) return;
    const distance = this.content - VIEWPORT - this.offset;
    if (distance > onEndReachedThreshold * VIEWPORT) return;
    this.announced = this.content;
    onEndReached({ distanceFromEnd: distance });
  }
  scrollTo(to) {
    this.moveTo(typeof to === "number" ? to : (to?.y ?? 0));
  }
  scrollToEnd() {
    this.moveTo(this.end);
  }
  scrollToOffset({ offset }) {
    this.moveTo(offset);
  }
  scrollToIndex({ index }) {
    const count = this.props.data?.length ?? 0;
    if (index >= count) this.props.onScrollToIndexFailed?.({ index, highestMeasuredFrameIndex: count - 1, averageItemLength: CELL });
    else this.moveTo(index * CELL);
  }
  scrollToLocation() {}
  flashScrollIndicators() {}
  recordInteraction() {}
  setNativeProps() {}
  measure(done) {
    done?.(0, 0, device.window.width, VIEWPORT, 0, 0);
  }
  getScrollResponder() {
    return this;
  }
  getScrollableNode() {
    return this;
  }
  getInnerViewNode() {
    return this;
  }
}

function Scrolling({ name, scroller, props, content, children }) {
  useLayoutEffect(() => {
    scroller.props = props;
    scroller.sized(content);
  });
  useLayout(props.onLayout, 0, VIEWPORT);
  return h(name, { ...props, scroller }, children);
}

const scroller = () => new Scroller();
export function ScrollView({ ref, children, ...props }) {
  const handle = useNode(ref, scroller);
  return h(Scrolling, { name: "ScrollView", scroller: handle, props, content: VIEWPORT, children });
}

const rendered = (part) => (part === null || part === undefined ? null : typeof part === "function" ? h(part) : part);
const Cell = View;

// Like FlatList, a list re-renders only for new props and then draws every cell again. All rows are mounted: the
// window React Native keeps is a performance bound, not something a row can observe.
export class FlatList extends PureComponent {
  scroller = new Scroller();
  scrollToEnd = () => this.scroller.scrollToEnd();
  scrollToOffset = (to) => this.scroller.scrollToOffset(to);
  scrollToIndex = (to) => this.scroller.scrollToIndex(to);
  scrollToItem = nothing;
  recordInteraction = nothing;
  flashScrollIndicators = nothing;
  getScrollResponder = () => this.scroller;
  getNativeScrollRef = () => this.scroller;
  getScrollableNode = () => this.scroller;
  setNativeProps = nothing;
  render() {
    const { data, renderItem, keyExtractor, ListHeaderComponent, ListFooterComponent, ListEmptyComponent, ItemSeparatorComponent, CellRendererComponent = Cell } = this.props;
    const items = data ? Array.from(data) : [];
    const cells = items.map((item, index) => {
      const key = keyExtractor ? keyExtractor(item, index) : String(item?.key ?? item?.id ?? index);
      const row = renderItem({ item, index, separators: SEPARATORS });
      const frame = { y: index * CELL, height: CELL };
      return h(CellAt, { key, frame }, h(CellRendererComponent, CellRendererComponent === Cell ? null : { cellKey: key, index, item }, row, ItemSeparatorComponent && index < items.length - 1 ? rendered(ItemSeparatorComponent) : null));
    });
    return h(
      Scrolling,
      { name: "FlatList", scroller: this.scroller, props: this.props, content: items.length * CELL },
      rendered(ListHeaderComponent),
      items.length === 0 ? rendered(ListEmptyComponent) : cells,
      rendered(ListFooterComponent),
    );
  }
}
const SEPARATORS = Object.freeze({ highlight: nothing, unhighlight: nothing, updateProps: nothing });
function CellAt({ frame, children }) {
  return h(CellFrame, { value: useMemo(() => frame, [frame.y, frame.height]) }, children);
}

export class SectionList extends PureComponent {
  scroller = new Scroller();
  scrollToLocation = nothing;
  recordInteraction = nothing;
  flashScrollIndicators = nothing;
  getScrollResponder = () => this.scroller;
  render() {
    const { sections = [], renderItem, renderSectionHeader, renderSectionFooter, keyExtractor, ListHeaderComponent, ListFooterComponent, ListEmptyComponent } = this.props;
    let count = 0;
    const body = sections.map((section, at) =>
      h(
        View,
        { key: section.key ?? at },
        renderSectionHeader?.({ section }) ?? null,
        section.data.map((item, index) => {
          count++;
          return h(View, { key: keyExtractor ? keyExtractor(item, index) : String(item?.key ?? item?.id ?? index) }, (section.renderItem ?? renderItem)({ item, index, section, separators: SEPARATORS }));
        }),
        renderSectionFooter?.({ section }) ?? null,
      ),
    );
    return h(
      Scrolling,
      { name: "SectionList", scroller: this.scroller, props: this.props, content: count * CELL },
      rendered(ListHeaderComponent),
      count === 0 ? rendered(ListEmptyComponent) : null,
      body,
      rendered(ListFooterComponent),
    );
  }
}

export function Modal(props) {
  const visible = props.visible !== false;
  useEffect(() => {
    if (visible) return device.layout(() => props.onShow?.({ nativeEvent: {} }));
  }, [visible]);
  return visible ? h("Modal", props) : null;
}

// ---- animation: values jump to their end once the duration has passed ----
class AnimatedValue {
  constructor(value) {
    this.value = value;
    this.listeners = new Map();
    this.running = null;
  }
  setValue(value) {
    this.value = value;
    for (const listener of this.listeners.values()) listener({ value });
  }
  addListener(listener) {
    const id = String(this.listeners.size + 1);
    this.listeners.set(id, listener);
    return id;
  }
  removeListener(id) {
    this.listeners.delete(id);
  }
  removeAllListeners() {
    this.listeners.clear();
  }
  stopAnimation(done) {
    this.running?.stop();
    done?.(this.value);
  }
  resetAnimation(done) {
    this.stopAnimation(done);
  }
  interpolate() {
    return this;
  }
  setOffset() {}
  flattenOffset() {}
  extractOffset() {}
}
function animation(run) {
  let state = null;
  return {
    start(done) {
      state = run((finished) => {
        if (state === null) return;
        state = null;
        done?.({ finished });
      });
    },
    stop() {
      const was = state;
      was?.();
      state = null;
    },
    reset: nothing,
  };
}
const drive = (fallback) => (value, { toValue, duration = fallback, delay = 0 }) =>
  animation((finish) => {
    value.running?.stop();
    const timer = setTimeout(() => {
      value.setValue(toValue?.value ?? toValue);
      finish(true);
    }, duration + delay);
    const cancel = () => {
      clearTimeout(timer);
      finish(false);
    };
    value.running = { stop: cancel };
    return cancel;
  });
const together = (animations) =>
  animation((finish) => {
    let left = animations.length;
    if (left === 0) finish(true);
    for (const each of animations) each.start(() => --left === 0 && finish(true));
    return () => {
      for (const each of animations) each.stop();
      finish(false);
    };
  });
const inTurn = (animations) =>
  animation((finish) => {
    let at = -1;
    const next = () => (++at === animations.length ? finish(true) : animations[at].start(({ finished }) => (finished ? next() : finish(false))));
    next();
    return () => animations[at]?.stop();
  });
export const Animated = {
  Value: AnimatedValue,
  View,
  Text,
  Image,
  ScrollView,
  FlatList,
  timing: drive(500),
  spring: drive(500),
  parallel: together,
  stagger: (_, animations) => together(animations),
  sequence: inTurn,
  delay: (ms) => drive(ms)(new AnimatedValue(0), { toValue: 0 }),
  loop: () => animation(() => nothing),
  event: () => nothing,
  createAnimatedComponent: (component) => component,
};
const ease = (t) => t;
export const Easing = new Proxy({}, { get: () => Object.assign(() => ease, ease) });

// ---- platform services ----
export const Platform = {
  OS: "android",
  Version: 35,
  isPad: false,
  isTV: false,
  isTesting: false,
  constants: { Version: 35, Release: "15", Model: "headless", Brand: "headless", reactNativeVersion: { major: 0, minor: 88, patch: 1 } },
  select: (choices) => choices.android ?? choices.native ?? choices.default,
};
const flat = (style) => (Array.isArray(style) ? Object.assign({}, ...style.map(flat)) : (style ?? undefined));
const FILL = Object.freeze({ position: "absolute", left: 0, right: 0, top: 0, bottom: 0 });
export const StyleSheet = { create: (styles) => styles, flatten: flat, compose: (a, b) => (a && b ? [a, b] : (a ?? b)), hairlineWidth: 0.5, absoluteFill: FILL, absoluteFillObject: FILL };
export const Dimensions = { get: () => device.window, addEventListener: () => subscription(nothing) };
export const useWindowDimensions = () => device.window;
export const PixelRatio = { get: () => device.window.scale, getFontScale: () => device.window.fontScale, roundToNearestPixel: (v) => v, getPixelSizeForLayoutSize: (v) => v * device.window.scale };
export const useColorScheme = () => useSyncExternalStore(device.scheme.subscribe, device.scheme.get);
export const Appearance = {
  getColorScheme: device.scheme.get,
  setColorScheme: device.scheme.set,
  addChangeListener: (listener) => subscription(device.scheme.subscribe(() => listener({ colorScheme: device.scheme.get() }))),
};
export const AccessibilityInfo = {
  addEventListener: () => subscription(nothing),
  announceForAccessibility: nothing,
  announceForAccessibilityWithOptions: nothing,
  setAccessibilityFocus: nothing,
  isReduceMotionEnabled: () => device.reply(() => false),
  isReduceTransparencyEnabled: () => device.reply(() => false),
  isScreenReaderEnabled: () => device.reply(() => false),
  isBoldTextEnabled: () => device.reply(() => false),
};
export const AppState = {
  get currentState() {
    return device.appState;
  },
  isAvailable: true,
  addEventListener: (type, listener) => subscription(device.listen(`app:${type}`, listener)),
};
export const BackHandler = { addEventListener: (type, listener) => subscription(device.listen(`back:${type}`, listener)), exitApp: () => device.exit() };
export const Keyboard = {
  addListener: (type, listener) => subscription(device.listen(`keyboard:${type}`, listener)),
  dismiss: () => device.focused?.blur(),
  isVisible: () => device.focused !== null,
  metrics: () => (device.focused === null ? undefined : device.keyboardFrame),
  scheduleLayoutAnimation: nothing,
  removeAllListeners: nothing,
};
export const Linking = {
  openURL: (url) => device.reply(() => device.openURL(url)),
  canOpenURL: () => device.reply(() => true),
  openSettings: () => device.reply(nothing),
  getInitialURL: () => device.reply(() => null),
  addEventListener: () => subscription(nothing),
};
export const Alert = {
  alert: (title, message, buttons, options) => device.alert(title, message, buttons, options),
  // Only iOS has a prompt; on Android the call does nothing.
  prompt: nothing,
};
// Android has no action sheet: React Native throws rather than showing nothing.
export const ActionSheetIOS = {
  showActionSheetWithOptions() {
    throw new Error("ActionSheetManager doesn't exist");
  },
  showShareActionSheetWithOptions() {
    throw new Error("ActionSheetManager doesn't exist");
  },
  dismissActionSheet: nothing,
};
export const I18nManager = { isRTL: false, getConstants: () => ({ isRTL: false, doLeftAndRightSwapInRTL: true }) };
export const PanResponder = { create: () => ({ panHandlers: {} }) };
export const Vibration = { vibrate: nothing, cancel: nothing };
export const LayoutAnimation = { configureNext: nothing, create: nothing, Presets: {}, Types: {}, Properties: {}, easeInEaseOut: nothing };
export const UIManager = {};
export const NativeModules = {};
export const findNodeHandle = () => null;
export const processColor = (color) => color;
