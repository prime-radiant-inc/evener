// Expo's native modules over the phone in device.mjs. Everything asynchronous answers in a later task.

import { createElement as h } from "react";
import { create } from "react-test-renderer";

const device = __device;
const later = device.reply;

// expo
export const registerRootComponent = (component) => device.mount(() => create(h(component)));
export const requireOptionalNativeModule = () => null;
export const nativeFetch = (...args) => fetch(...args);

// expo-crypto
export const randomUUID = () => device.random.uuid();
export const getRandomValues = (view) => device.random.fill(view);
export const getRandomBytes = (length) => device.random.fill(new Uint8Array(length));

// expo-secure-store
export const getItemAsync = (key) => later(() => device.secure.get(key));
export const setItemAsync = (key, value) => later(() => device.secure.set(key, value));
export const deleteItemAsync = (key) => later(() => device.secure.delete(key));

// expo-sqlite
export const openDatabaseSync = (name) => device.openDatabase(name);
const kv = device.keyValues;
export const Storage = {
  getItemSync: (key) => kv.get(key),
  setItemSync: (key, value) => kv.set(key, typeof value === "function" ? value(kv.get(key)) : value),
  removeItemSync: (key) => kv.delete(key),
  getAllKeysSync: () => kv.keys(),
  clearSync: () => kv.clear(),
  getItem: (key) => later(() => kv.get(key)),
  setItem: (key, value) => later(() => kv.set(key, value)),
  removeItem: (key) => later(() => kv.delete(key)),
  getItemAsync: (key) => later(() => kv.get(key)),
  setItemAsync: (key, value) => later(() => kv.set(key, value)),
  removeItemAsync: (key) => later(() => kv.delete(key)),
  getAllKeys: () => later(() => kv.keys()),
  getAllKeysAsync: () => later(() => kv.keys()),
};

// expo-file-system
export const Paths = { cache: { uri: "file:///cache/" }, document: { uri: "file:///documents/" } };
const join = (parts) =>
  parts
    .map((part) => (typeof part === "string" ? part : part.uri))
    .reduce((path, part) => `${path.replace(/\/$/, "")}/${part}`);
export class File {
  constructor(...parts) {
    this.uri = join(parts);
  }
  get name() {
    return this.uri.slice(this.uri.lastIndexOf("/") + 1);
  }
  get type() {
    return device.files.get(this.uri)?.type ?? "";
  }
  get size() {
    return device.files.get(this.uri)?.bytes.length ?? 0;
  }
  get exists() {
    return device.files.has(this.uri);
  }
  base64() {
    return later(() => device.readFile(this.uri).toString("base64"));
  }
  text() {
    return later(() => device.readFile(this.uri).toString("utf8"));
  }
  write(content) {
    device.writeFile(this.uri, content);
  }
  create() {}
  delete() {
    if (!device.files.delete(this.uri)) throw new Error("File does not exist");
  }
  static downloadFileAsync(url, to) {
    return fetch(url).then(async (response) => {
      to.write(new Uint8Array(await response.arrayBuffer()));
      return to;
    });
  }
}
export class Directory {
  constructor(...parts) {
    this.uri = join(parts);
  }
  get exists() {
    return [...device.files.keys()].some((uri) => uri.startsWith(`${this.uri}/`));
  }
  create() {}
  delete() {
    for (const uri of [...device.files.keys()]) if (uri.startsWith(`${this.uri}/`)) device.files.delete(uri);
  }
  list() {
    return [...device.files.keys()].filter((uri) => uri.startsWith(`${this.uri}/`)).map((uri) => new File(uri));
  }
}

// expo-image-picker: the photos an action is choosing.
const picked = () => later(() => device.pickedPhotos());
export const launchImageLibraryAsync = picked;
export const launchCameraAsync = picked;
export const requestCameraPermissionsAsync = () => later(() => ({ granted: true }));
export const UIImagePickerPreferredAssetRepresentationMode = { Current: "current" };

// expo-image-manipulator: pixels are not modelled, so re-encoding keeps the bytes.
export const SaveFormat = { JPEG: "jpeg", PNG: "png", WEBP: "webp" };
export const ImageManipulator = {
  manipulate(uri) {
    const release = () => {};
    return {
      resize() {},
      release,
      renderAsync: () =>
        later(() => {
          const bytes = device.readFile(uri);
          const { width, height } = device.imageSize(bytes);
          return {
            width,
            height,
            release,
            saveAsync: () =>
              later(() => {
                const out = device.storeFile("image/jpeg", bytes);
                return { uri: out, width, height, base64: bytes.toString("base64") };
              }),
          };
        }),
    };
  },
};

// expo-clipboard, expo-haptics, expo-sharing, expo-web-browser, expo-application
export const setStringAsync = (text) => later(() => ((device.clipboard = text), true));
export const getStringAsync = () => later(() => device.clipboard);
const silent = () => later(() => undefined);
export const impactAsync = silent;
export const notificationAsync = silent;
export const selectionAsync = silent;
export const ImpactFeedbackStyle = { Light: "light", Medium: "medium", Heavy: "heavy", Soft: "soft", Rigid: "rigid" };
export const NotificationFeedbackType = { Success: "success", Warning: "warning", Error: "error" };
export const isAvailableAsync = () => later(() => true);
export const shareAsync = silent;
export const openBrowserAsync = (url) => later(() => (device.openURL(url), { type: "opened" }));
export const dismissBrowser = () => later(() => ({ type: "dismiss" }));
export const nativeApplicationVersion = "1.0.0";
export const nativeBuildVersion = "1";
