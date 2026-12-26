// Durable, cross-client browser state for one storage profile: IndexedDB, Web Storage, BroadcastChannel and Web
// Locks. Everything one client does to another travels as a task on the other client's own queue, so the simulator
// decides when the other client sees it.

import { StorageEvent } from "./events.mjs";
import { DurableIndexedDB } from "./idb.mjs";
import { Random } from "./random.mjs";
import { structuredClone } from "./values.mjs";

export class Profile {
  constructor(name, seed) {
    this.name = name;
    this.indexedDB = new DurableIndexedDB(new Random(`${seed}/storage/${name}`));
    this.local = new Map();
    this.sessions = new Map();
    this.channels = new Set();
    this.locks = new LockManager();
    this.clients = new Set();
    this.fault = null;
    this.after = 0;
    // The pictures the server let this device keep, by address.
    this.pictures = new Map();
  }
  // The first `after` writes still succeed, of each kind of storage by itself.
  // Returns whether the fault before this one has refused or delayed something.
  setFault(fault, ms, after = 0) {
    if (!["none", "quota", "abort-next-tx", "open", "slow"].includes(fault)) throw new Error(`unknown storage fault ${fault}`);
    const { struck } = this.indexedDB;
    this.indexedDB.struck = false;
    this.fault = fault === "none" ? null : fault;
    this.after = after;
    this.indexedDB.fault = ["none", "slow"].includes(fault) ? null : fault;
    this.indexedDB.after = after;
    this.indexedDB.slowMs = fault === "slow" ? (ms ?? 5) : 0;
    return struck;
  }
  session(client) {
    let store = this.sessions.get(client);
    if (store === undefined) this.sessions.set(client, (store = new Map()));
    return store;
  }
  storageChanged(from, area, key, oldValue, newValue) {
    for (const realm of this.clients) {
      if (realm === from) continue;
      const init = { key, oldValue, newValue, url: from.window.location.href, storageArea: realm.window.localStorage };
      realm.task(() => realm.window.dispatchEvent(new StorageEvent("storage", init)));
    }
  }
}

// Whether a write succeeds although a fault waits.
function spared(storage) {
  if (storage.after === 0) return false;
  storage.after -= 1;
  return true;
}

const QUOTA = 5 * 1024 * 1024;

// Web Storage over a Map. `realm` is told about changes to localStorage so peers get storage events.
export function createStorage(realm, map, shared) {
  const api = {
    getItem(key) {
      return map.get(String(key)) ?? null;
    },
    setItem(key, value) {
      if (realm.halted) return;
      const k = String(key);
      const v = String(value);
      if (realm.profile.fault === "quota" && !spared(realm.profile)) {
        realm.profile.indexedDB.struck = true;
        throw new DOMException("The quota has been exceeded.", "QuotaExceededError");
      }
      const old = map.get(k) ?? null;
      if (old === v) return;
      let size = k.length + v.length;
      for (const [a, b] of map) if (a !== k) size += a.length + b.length;
      if (size > QUOTA) throw new DOMException("The quota has been exceeded.", "QuotaExceededError");
      map.set(k, v);
      realm.step();
      if (shared) realm.profile.storageChanged(realm, "local", k, old, v);
    },
    removeItem(key) {
      const k = String(key);
      const old = map.get(k);
      if (old === undefined || realm.halted) return;
      map.delete(k);
      realm.step();
      if (shared) realm.profile.storageChanged(realm, "local", k, old, null);
    },
    clear() {
      if (map.size === 0 || realm.halted) return;
      map.clear();
      realm.step();
      if (shared) realm.profile.storageChanged(realm, "local", null, null, null);
    },
    key(i) {
      return [...map.keys()][i] ?? null;
    },
    get length() {
      return map.size;
    },
  };
  return new Proxy(api, {
    get: (target, key) => (key in target ? target[key] : typeof key === "string" ? map.get(key) : undefined),
    set(target, key, value) {
      target.setItem(key, value);
      return true;
    },
    deleteProperty(target, key) {
      target.removeItem(key);
      return true;
    },
    has: (target, key) => key in target || map.has(key),
    ownKeys: () => [...map.keys()],
    getOwnPropertyDescriptor: (_, key) =>
      map.has(key) ? { value: map.get(key), writable: true, enumerable: true, configurable: true } : undefined,
  });
}

class LockManager {
  constructor() {
    this.queue = [];
    this.held = [];
  }
  request(realm, name, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = {};
    }
    const { mode = "exclusive", ifAvailable = false, steal = false, signal } = options ?? {};
    if (signal?.aborted) return Promise.reject(signal.reason);
    return new Promise((resolve, reject) => {
      const entry = { realm, name, mode, callback, resolve, reject, settled: false };
      if (steal) {
        for (const h of this.held.filter((x) => x.name === name)) {
          this.held.splice(this.held.indexOf(h), 1);
          h.realm.task(() => h.reject(new DOMException("Lock broken by another request with the 'steal' option.", "AbortError")));
        }
      } else if (ifAvailable && !this.available(entry, false)) {
        realm.task(() => resolve(new Promise((r) => r(callback(null)))));
        return;
      }
      if (steal) this.queue.unshift(entry);
      else this.queue.push(entry);
      signal?.addEventListener("abort", () => {
        const i = this.queue.indexOf(entry);
        if (i < 0) return;
        this.queue.splice(i, 1);
        reject(signal.reason);
        this.grant();
      });
      this.grant();
    });
  }
  available(entry, queued) {
    if (this.held.some((h) => h.name === entry.name && (h.mode === "exclusive" || entry.mode === "exclusive"))) return false;
    for (const q of this.queue) {
      if (q === entry) return true;
      if (q.name === entry.name && (q.mode === "exclusive" || entry.mode === "exclusive")) return false;
    }
    return !queued;
  }
  grant() {
    for (const entry of [...this.queue]) {
      if (!this.available(entry, true)) continue;
      this.queue.splice(this.queue.indexOf(entry), 1);
      this.held.push(entry);
      entry.realm.task(() => {
        let result;
        try {
          result = Promise.resolve(entry.callback({ name: entry.name, mode: entry.mode }));
        } catch (error) {
          result = Promise.reject(error);
        }
        const release = () => {
          const i = this.held.indexOf(entry);
          if (i < 0) return;
          this.held.splice(i, 1);
          this.grant();
        };
        result.then(
          (v) => {
            release();
            entry.resolve(v);
          },
          (e) => {
            release();
            entry.reject(e);
          },
        );
      });
    }
  }
  query() {
    const info = (e) => ({ name: e.name, mode: e.mode, clientId: e.realm.id });
    return Promise.resolve({ held: this.held.map(info), pending: this.queue.map(info) });
  }
  // A vanished client's locks are released and its requests withdrawn.
  drop(realm) {
    this.queue = this.queue.filter((e) => e.realm !== realm);
    this.held = this.held.filter((e) => e.realm !== realm);
    this.grant();
  }
}

export function broadcast(profile, from, name, data) {
  const copy = structuredClone(data);
  for (const channel of profile.channels) {
    if (channel === from || channel.name !== name) continue;
    channel._deliver(copy);
  }
}
