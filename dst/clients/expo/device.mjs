// The phone under the app: storage that outlives a launch, and the services its native modules answer from.

import { DatabaseSync } from "node:sqlite";
import { spared } from "../lib/profile.mjs";
import { decodePicture, imageSize } from "../lib/values.mjs";

const gone = () => new Error("the app is gone");

// Storage of one phone. One app at a time runs on it.
export class Disk {
  constructor(profile) {
    this.profile = profile;
    this.secure = new Map();
    this.keyValues = new Map();
    this.files = new Map();
    this.databases = new Map();
  }
  // Throws in SQLite's own words, by which the app tells a failing disk from a bug.
  check(writing) {
    const { fault } = this.profile;
    if (fault === null || fault === "slow" || fault === "locked") return;
    if (fault === "open") {
      if (spared(this.profile)) return;
      throw new Error("Error code 14: unable to open database file");
    }
    if (!writing || spared(this.profile)) return;
    if (fault === "abort-next-tx") this.profile.fault = null;
    throw new Error("Error code 13: database or disk is full");
  }
  // A dead process leaves its open transaction to SQLite, which rolls it back.
  release() {
    for (const { db } of this.databases.values()) if (db.isTransaction) db.exec("ROLLBACK");
  }
  close() {
    for (const { db } of this.databases.values()) db.close();
    this.databases.clear();
  }
}

const NOT_A_WRITE = /^\s*(SELECT|PRAGMA|EXPLAIN|SAVEPOINT|RELEASE|ROLLBACK|BEGIN|COMMIT|END)\b/i;

// expo-sqlite's synchronous database over node's. A file's statements are prepared once.
class Database {
  constructor(realm, disk, name) {
    disk.check(false);
    this.realm = realm;
    this.disk = disk;
    this.file = disk.databases.get(name);
    if (this.file === undefined) disk.databases.set(name, (this.file = { db: new DatabaseSync(":memory:"), statements: new Map() }));
  }
  run(sql, work) {
    if (this.realm.dead || this.realm.halted) throw gone();
    const writing = !NOT_A_WRITE.test(sql);
    this.disk.check(writing);
    const { db } = this.file;
    const inside = db.isTransaction;
    const result = work(db);
    if (!db.isTransaction && (inside ? !/^\s*ROLLBACK/i.test(sql) : writing)) this.realm.step();
    return result;
  }
  statement(sql) {
    let statement = this.file.statements.get(sql);
    if (statement === undefined) this.file.statements.set(sql, (statement = this.file.db.prepare(sql)));
    return statement;
  }
  execSync(sql) {
    this.run(sql, (db) => db.exec(sql));
  }
  runSync(sql, ...params) {
    const { changes, lastInsertRowid } = this.run(sql, () => this.statement(sql).run(...bound(params)));
    return { changes, lastInsertRowId: lastInsertRowid };
  }
  getFirstSync(sql, ...params) {
    return this.run(sql, () => this.statement(sql).get(...bound(params))) ?? null;
  }
  getAllSync(sql, ...params) {
    return this.run(sql, () => this.statement(sql).all(...bound(params)));
  }
  closeSync() {}
}
const bound = (params) => (params.length === 1 && Array.isArray(params[0]) ? params[0] : params);

// A durable map: each change is on disk once the call returns. An encrypted one cannot be opened while the phone's
// key store refuses its key.
class Store {
  constructor(realm, disk, map, encrypted = false) {
    this.realm = realm;
    this.disk = disk;
    this.map = map;
    this.encrypted = encrypted;
  }
  open(writing) {
    if (this.realm.dead || this.realm.halted) throw gone();
    if (this.encrypted && this.disk.profile.fault === "locked") throw new Error("Could not encrypt/decrypt the value for SecureStore");
    this.disk.check(writing);
  }
  get(key) {
    this.open(false);
    return this.map.get(key) ?? null;
  }
  set(key, value) {
    if (typeof key !== "string" || typeof value !== "string") throw new TypeError("storage keeps strings only");
    this.open(true);
    this.map.set(key, value);
    this.realm.step();
  }
  delete(key) {
    this.open(true);
    if (!this.map.delete(key)) return false;
    this.realm.step();
    return true;
  }
  keys() {
    this.open(false);
    return [...this.map.keys()].sort();
  }
  clear() {
    this.open(true);
    this.map.clear();
    this.realm.step();
  }
}

const KEYBOARD = Object.freeze({ screenX: 0, screenY: 615, width: 412, height: 300 });
const DISCRETE = 2;
const DEFAULT = 32;

export class Device {
  constructor(realm, disk, { width = 412, height = 915, fontScale = 1, colorScheme = "light" }) {
    this.realm = realm;
    this.disk = disk;
    this.random = realm.random;
    this.window = Object.freeze({ width, height, scale: 2.625, fontScale, x: 0, y: 0 });
    this.insets = Object.freeze({ top: 24, right: 0, bottom: 16, left: 0 });
    this.secure = new Store(realm, disk, disk.secure, true);
    this.keyValues = new Store(realm, disk, disk.keyValues);
    this.files = disk.files;
    // The priority React gives an update: that of the native event being handled.
    this.priority = DEFAULT;
    this.appState = "active";
    this.listeners = new Map();
    this.dialogs = [];
    this.focused = null;
    this.keyboardFrame = KEYBOARD;
    this.clipboard = "";
    this.photos = [];
    this.root = null;
    this.exited = false;
    this.schemeNow = colorScheme;
    this.schemeListeners = new Set();
    this.scheme = {
      get: () => this.schemeNow,
      set: (scheme) => {
        const next = scheme === null || scheme === undefined || scheme === "unspecified" ? colorScheme : scheme;
        if (next === this.schemeNow) return;
        this.schemeNow = next;
        for (const listener of [...this.schemeListeners]) listener();
      },
      subscribe: (listener) => {
        this.schemeListeners.add(listener);
        return () => this.schemeListeners.delete(listener);
      },
    };
  }
  openDatabase(name) {
    return new Database(this.realm, this.disk, name);
  }
  mount(create) {
    this.root = create().container;
  }

  // ---- events ----
  // Runs a handler the way React Native runs one for a touch. One that throws is an error of the app, and the event
  // counts as handled.
  event(handler) {
    const before = this.priority;
    this.priority = DISCRETE;
    try {
      return handler();
    } catch (error) {
      this.realm.reportError(error);
      return true;
    } finally {
      this.priority = before;
    }
  }
  later(work) {
    this.realm.task(work);
  }
  // A native module's answer, in a task of its own.
  reply = (work) =>
    new Promise((resolve, reject) => {
      this.realm.task(() => {
        try {
          resolve(work());
        } catch (error) {
          reject(error);
        }
      });
    });
  layout(notify) {
    let wanted = true;
    this.realm.task(() => {
      if (wanted) this.event(notify);
    });
    return () => {
      wanted = false;
    };
  }
  listen(type, listener) {
    let set = this.listeners.get(type);
    if (set === undefined) this.listeners.set(type, (set = new Set()));
    const entry = { listener };
    set.add(entry);
    return () => set.delete(entry);
  }
  // The newest listener hears it first, and one that answers true ends it.
  emit(type, event) {
    return [...(this.listeners.get(type) ?? [])].reverse().some(({ listener }) => listener(event) === true);
  }

  // ---- focus and keyboard ----
  input() {
    const device = this;
    const input = {
      props: {},
      // What the native field holds: typing changes it at once, a render that disagrees overrides it.
      text: "",
      committed(props) {
        this.props = props;
        if (props.value !== undefined && props.value !== null) this.text = props.value;
      },
      unmounted() {
        if (device.focused === this) device.blurred();
      },
      focus() {
        if (this.props.editable === false || device.focused === this) return;
        const from = device.focused;
        device.focused = this;
        device.layout(() => from?.props.onBlur?.({ nativeEvent: { text: from.text } }));
        device.layout(() => this.props.onFocus?.({ nativeEvent: { text: this.text } }));
        if (from === null) device.later(() => device.keyboard("Show"));
      },
      blur() {
        if (device.focused !== this) return;
        device.blurred();
        device.layout(() => this.props.onBlur?.({ nativeEvent: { text: this.text } }));
      },
      isFocused() {
        return device.focused === this;
      },
      clear() {
        this.text = "";
      },
      setNativeProps(props) {
        if (props.text !== undefined) this.text = props.text;
      },
      setSelection() {},
      measure(done) {
        done?.(0, 0, device.window.width, 44, 0, 0);
      },
      measureInWindow(done) {
        done?.(0, 0, device.window.width, 44);
      },
    };
    return input;
  }
  blurred() {
    this.focused = null;
    this.later(() => {
      if (this.focused === null) this.keyboard("Hide");
    });
  }
  keyboard(change) {
    const frame = change === "Show" ? KEYBOARD : { ...KEYBOARD, screenY: this.window.height, height: 0 };
    this.emit(`keyboard:keyboardDid${change}`, { duration: 0, easing: "keyboard", endCoordinates: frame });
  }

  // ---- dialogs, links, app state ----
  // Android's alert keeps the first three buttons and closes on any of them.
  alert(title, message, buttons, options) {
    const kept = (buttons ?? [{ text: "OK" }]).slice(0, 3);
    this.dialogs.push({ title: title || "", message: message || "", cancelable: options?.cancelable === true, onDismiss: options?.onDismiss, buttons: kept.map((b) => ({ label: b.text || "OK", style: b.style, onPress: b.onPress })) });
  }
  openURL(url) {
    this.realm.effect({ t: "open", url });
  }
  exit() {
    this.exited = true;
    this.realm.effect({ t: "close" });
  }
  setAppState(state) {
    if (this.appState === state) return;
    this.appState = state;
    this.emit("app:change", state);
  }

  // ---- files and photos ----
  readFile(uri) {
    const file = this.files.get(uri);
    if (file === undefined) throw new Error(`no such file ${uri}`);
    return file.bytes;
  }
  writeFile(uri, content) {
    if (this.realm.dead || this.realm.halted) throw gone();
    this.files.set(uri, { type: "", bytes: Buffer.from(content) });
    this.realm.step();
  }
  storeFile(type, bytes) {
    const uri = `file:///cache/${this.random.uuid()}`;
    this.files.set(uri, { type, bytes });
    return uri;
  }
  // Loads a picture as the native image view does, and ends with `done`, given the picture or null.
  picture(uri, headers, done) {
    const file = this.files.get(uri);
    if (file === undefined) this.realm.loadPicture(uri, headers, done);
    else this.later(() => done(decodePicture(file.bytes)));
  }
  imageSize(bytes) {
    const size = imageSize(bytes);
    if (size === null) throw new Error("the image could not be decoded");
    return size;
  }
  pickedPhotos() {
    const photos = this.photos;
    this.photos = [];
    if (photos.length === 0) return { canceled: true, assets: null };
    return {
      canceled: false,
      assets: photos.map(({ name, bytes: base64 }) => {
        const bytes = Buffer.from(base64, "base64");
        const type = /\.jpe?g$/i.test(name) ? "image/jpeg" : "image/png";
        const { width, height } = imageSize(bytes) ?? { width: 0, height: 0 };
        return { uri: this.storeFile(type, bytes), fileName: name, mimeType: type, fileSize: bytes.length, width, height };
      }),
    };
  }
}

// React Native's own scheduler: each callback is a task of its own, the most urgent first.
export function runtimeScheduler(realm) {
  const TIMEOUT = [0, -1, 250, 5000, 10000, 1073741823];
  const queue = [];
  let order = 0;
  let current = 3;
  const run = () => {
    let at = 0;
    for (let i = 1; i < queue.length; i++) if (queue[i].expires < queue[at].expires || (queue[i].expires === queue[at].expires && queue[i].order < queue[at].order)) at = i;
    const [task] = queue.splice(at, 1);
    const { callback } = task;
    if (callback === null) return;
    const before = current;
    current = task.priority;
    try {
      const more = callback(task.expires <= realm.elapsed());
      task.callback = null;
      if (typeof more === "function") add(task, more);
    } finally {
      current = before;
    }
  };
  const add = (task, callback) => {
    task.callback = callback;
    queue.push(task);
    realm.task(run);
  };
  return {
    unstable_ImmediatePriority: 1,
    unstable_UserBlockingPriority: 2,
    unstable_NormalPriority: 3,
    unstable_LowPriority: 4,
    unstable_IdlePriority: 5,
    unstable_scheduleCallback(priority, callback) {
      const task = { priority, order: ++order, expires: realm.elapsed() + TIMEOUT[priority], callback: null };
      add(task, callback);
      return task;
    },
    unstable_cancelCallback(task) {
      task.callback = null;
    },
    unstable_getCurrentPriorityLevel: () => current,
    unstable_shouldYield: () => false,
    unstable_requestPaint() {},
    unstable_now: () => realm.elapsed(),
  };
}
