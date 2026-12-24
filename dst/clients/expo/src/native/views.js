// Third-party native views. Each draws its children or one host element carrying its props.

import { createContext, createElement as h, useContext } from "react";
import { FlatList, ScrollView, View } from "react-native";

const device = __device;
const nothing = () => {};
const through = ({ children }) => children ?? null;

// react-native-safe-area-context
export const SafeAreaProvider = through;
export const SafeAreaView = View;
export const useSafeAreaInsets = () => device.insets;
export const useSafeAreaFrame = () => device.window;
export const initialWindowMetrics = { insets: device.insets, frame: device.window };

// react-native-keyboard-controller
export const KeyboardProvider = through;
export const KeyboardAvoidingView = View;
const STILL = { height: { value: 0 }, progress: { value: 0 } };
export const useReanimatedKeyboardAnimation = () => STILL;

// react-native-gesture-handler: gestures are not performed; what they do is also reachable by a press.
export const GestureHandlerRootView = View;
export const GestureDetector = through;
const recorder = () => {
  const gesture = new Proxy({}, { get: (_, key) => (key === "toJSON" || typeof key === "symbol" ? undefined : () => gesture) });
  return gesture;
};
export const Gesture = new Proxy({}, { get: () => recorder });
export const usePanGesture = recorder;
export const SwipeDirection = { LEFT: "left", RIGHT: "right" };
export const Swipeable = through;

// react-native-reanimated
export const Reanimated = { View, ScrollView, FlatList, createAnimatedComponent: (component) => component };
const transition = new Proxy({}, { get: () => () => transition });
export const LinearTransition = transition;
export const useAnimatedStyle = (style) => style();
export const useSharedValue = (value) => ({ value });
export const useReducedMotion = () => false;

// expo-symbols, expo-glass-effect, expo-status-bar, expo-camera, react-native-webview, react-native-enriched-markdown
export const SymbolView = () => null;
export const GlassView = View;
export const isGlassEffectAPIAvailable = () => false;
export const StatusBar = () => null;
export const CameraView = (props) => h("CameraView", props);
export const useCameraPermissions = () => [null, () => device.reply(() => ({ granted: false, canAskAgain: false }))];
export const WebView = (props) => h("WebView", props);
export const EnrichedMarkdownText = (props) => h("Markdown", props);

// @react-navigation/elements
export const HEADER_HEIGHT = 64;
export const useHeaderHeight = () => HEADER_HEIGHT + device.insets.top;
export const getDefaultHeaderHeight = () => HEADER_HEIGHT + device.insets.top;
export const Focused = createContext(true);
export const useFocused = () => useContext(Focused);
export { nothing };
