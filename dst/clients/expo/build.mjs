// Bundles the real Expo app for Android over the headless native modules in src/native.
//   node build.mjs [--root <evener checkout>] [--out <dir>]

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { appwireAliases, bundle, options, toolRoot } from "../lib/bundle.mjs";
import { writeBundle } from "../lib/dist.mjs";

const since = Date.now();

const here = path.dirname(fileURLToPath(import.meta.url));
const { root, outDir, minify } = options(here, "DST_EXPO_DIST");
const modules = path.join(toolRoot, "mobile-native/node_modules");
if (!fs.existsSync(path.join(modules, "react-test-renderer"))) throw new Error("run `npm ci` in mobile-native first");

// Native modules, and which exports of the headless ones stand in for them.
const VIEWS = path.join(here, "src/native/views.js");
const EXPO = path.join(here, "src/native/expo.js");
const all = (file) => `export * from ${JSON.stringify(file)};`;
const some = (file, names) => `export { ${names} } from ${JSON.stringify(file)};`;
const NATIVE = {
  "react-native-safe-area-context": all(VIEWS),
  "react-native-keyboard-controller": all(VIEWS),
  "react-native-gesture-handler": all(VIEWS),
  "react-native-gesture-handler/ReanimatedSwipeable": some(VIEWS, "Swipeable as default, SwipeDirection"),
  "react-native-reanimated": some(VIEWS, "Reanimated as default, LinearTransition, useAnimatedStyle, useSharedValue, useReducedMotion"),
  "react-native-enriched-markdown": all(VIEWS),
  "react-native-webview": all(VIEWS),
  "expo-symbols": all(VIEWS),
  "expo-glass-effect": all(VIEWS),
  "expo-status-bar": all(VIEWS),
  "expo-camera": all(VIEWS),
  "@react-navigation/elements": all(VIEWS),
  expo: all(EXPO),
  "expo/fetch": some(EXPO, "nativeFetch as fetch"),
  "expo-crypto": all(EXPO),
  "expo-secure-store": all(EXPO),
  "expo-sqlite": all(EXPO),
  "expo-sqlite/kv-store": some(EXPO, "Storage, Storage as default"),
  "expo-file-system": all(EXPO),
  "expo-image-picker": all(EXPO),
  "expo-image-manipulator": all(EXPO),
  "expo-clipboard": all(EXPO),
  "expo-haptics": all(EXPO),
  "expo-sharing": all(EXPO),
  "expo-web-browser": all(EXPO),
  "expo-application": all(EXPO),
};
const native = {
  name: "dst-native-modules",
  resolveId: (id) => (Object.hasOwn(NATIVE, id) ? `\0native:${id}` : null),
  load(id) {
    if (id.startsWith("\0native:")) return { code: NATIVE[id.slice(8)], moduleType: "js" };
    // Pages the app shows inside a web view: nothing here runs them.
    if (/\/src\/generated\/\w+Page\.ts$/.test(id)) return { code: fs.readFileSync(id, "utf8").replace(/export const (\w+)[^=]*=[\s\S]*?;\n(?=export|$)/g, 'export const $1 = "";\n'), moduleType: "ts" };
    if (/\.(png|jpe?g|ttf|otf|wav|mp3)$/.test(id)) return { code: `export default ${JSON.stringify(path.basename(id))};`, moduleType: "js" };
    return null;
  },
};

// React Native's renderer gives an update the priority of the native event it comes from and schedules its work in
// a microtask. The test renderer has the same reconciler without that host configuration, so it gets the two here.
function hostConfig(code, warn) {
  const edits = [
    [/0 !== currentUpdatePriority \? currentUpdatePriority : 32;/, "0 !== currentUpdatePriority ? currentUpdatePriority : __device.priority;"],
    [
      /scheduleCallback\$2\(ImmediatePriority, processRootScheduleInImmediateTask\)/,
      "queueMicrotask(() => 0 !== (executionContext & 6) ? scheduleCallback$2(ImmediatePriority, processRootScheduleInImmediateTask) : processRootScheduleInImmediateTask())",
    ],
    [/_Scheduler: Scheduler,/, "_Scheduler: Scheduler, container,"],
  ];
  for (const [from, to] of edits) {
    if (!from.test(code)) warn(`react-test-renderer has a new shape: ${from}`);
    code = code.replace(from, () => to);
  }
  return code;
}

const { code, free, files } = await bundle({
  name: "expo",
  entry: path.join(here, "src/app.js"),
  cwd: here,
  plugins: [native],
  resolve: {
    modules: ["node_modules", modules],
    conditionNames: ["react-native", "import", "module", "browser", "default"],
    mainFields: ["react-native", "browser", "module", "main"],
    extensions: [".android.tsx", ".android.ts", ".android.js", ".native.tsx", ".native.ts", ".native.js", ".tsx", ".ts", ".jsx", ".js", ".mjs", ".json"],
    alias: {
      "@mobile": path.join(root, "mobile-native"),
      ...appwireAliases(root),
      "react-native$": path.join(here, "src/native/react-native.js"),
      "@react-navigation/native-stack": path.join(here, "src/native/native-stack.js"),
      ...Object.fromEntries(["react", "zustand", "tweetnacl", "react-test-renderer", "scheduler"].map((n) => [n, path.join(modules, n)])),
      anser: path.join(modules, "anser/lib/index.js"),
      tinykeys: path.join(modules, "tinykeys/dist/tinykeys.mjs"),
      "@noble/hashes/sha2.js": path.join(modules, "@noble/hashes/esm/sha2.js"),
    },
  },
  define: { __DEV__: "false", "process.env.EXPO_OS": '"android"' },
  edit: hostConfig,
  minify,
  outDir,
  own: [fileURLToPath(import.meta.url)],
});
writeBundle(outDir, code, { root, free }, files, since);
