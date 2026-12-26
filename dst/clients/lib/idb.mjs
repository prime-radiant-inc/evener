// IndexedDB for one storage profile, shared by its clients. Written for the simulator rather than taken from
// fake-indexeddb because three things have to be exact here: work runs as tasks of the client that asked for it,
// a client that vanishes rolls back whatever it had not committed, and nothing ever polls.
//
// A transaction commits in its own task after its last request; until that task ran a crash undoes all of it.

import { Event, EventTarget } from "./events.mjs";
import { structuredClone } from "./values.mjs";

const fail = (name, message) => new DOMException(message, name);

// ---- keys ----
function toKey(value) {
  const key = convert(value);
  if (key === undefined) throw fail("DataError", "The parameter is not a valid key.");
  return key;
}
function convert(value) {
  if (typeof value === "string") return value;
  if (typeof value === "number") return Number.isNaN(value) ? undefined : value;
  if (value instanceof Date) return Number.isNaN(value.getTime()) ? undefined : new Date(value.getTime());
  if (Array.isArray(value)) {
    const out = new Array(value.length);
    for (let i = 0; i < value.length; i++) if ((out[i] = convert(value[i])) === undefined) return undefined;
    return out;
  }
  if (value instanceof ArrayBuffer) return new Uint8Array(value.slice(0));
  if (ArrayBuffer.isView(value)) return new Uint8Array(value.buffer.slice(value.byteOffset, value.byteOffset + value.byteLength));
  return undefined;
}
const rank = (k) => (typeof k === "number" ? 0 : k instanceof Date ? 1 : typeof k === "string" ? 2 : Array.isArray(k) ? 4 : 3);
export function compare(a, b) {
  if (typeof a === "string" && typeof b === "string") return a < b ? -1 : a > b ? 1 : 0;
  const ra = rank(a);
  const rb = rank(b);
  if (ra !== rb) return ra < rb ? -1 : 1;
  if (ra >= 3) {
    const n = Math.min(a.length, b.length);
    for (let i = 0; i < n; i++) {
      const c = ra === 3 ? a[i] - b[i] : compare(a[i], b[i]);
      if (c !== 0) return c < 0 ? -1 : 1;
    }
    return a.length === b.length ? 0 : a.length < b.length ? -1 : 1;
  }
  const x = +a;
  const y = +b;
  return x < y ? -1 : x > y ? 1 : 0;
}

export class IDBKeyRange {
  constructor(lower, upper, lowerOpen, upperOpen) {
    this.lower = lower;
    this.upper = upper;
    this.lowerOpen = lowerOpen;
    this.upperOpen = upperOpen;
  }
  static only(value) {
    const key = toKey(value);
    return new IDBKeyRange(key, key, false, false);
  }
  static lowerBound(value, open = false) {
    return new IDBKeyRange(toKey(value), undefined, open === true, true);
  }
  static upperBound(value, open = false) {
    return new IDBKeyRange(undefined, toKey(value), true, open === true);
  }
  static bound(lower, upper, lowerOpen = false, upperOpen = false) {
    const lo = toKey(lower);
    const hi = toKey(upper);
    const c = compare(lo, hi);
    if (c > 0 || (c === 0 && (lowerOpen || upperOpen))) throw fail("DataError", "The lower key is greater than the upper key.");
    return new IDBKeyRange(lo, hi, lowerOpen === true, upperOpen === true);
  }
  includes(value) {
    return covers(this, toKey(value));
  }
}
function covers(range, key) {
  if (range === null) return true;
  if (range.lower !== undefined) {
    const c = compare(key, range.lower);
    if (c < 0 || (c === 0 && range.lowerOpen)) return false;
  }
  if (range.upper !== undefined) {
    const c = compare(key, range.upper);
    if (c > 0 || (c === 0 && range.upperOpen)) return false;
  }
  return true;
}
function toRange(query, nullable) {
  if (query instanceof IDBKeyRange) return query;
  if (query === undefined || query === null) {
    if (nullable) return null;
    throw fail("DataError", "No key or key range specified.");
  }
  const key = toKey(query);
  return new IDBKeyRange(key, key, false, false);
}

function extract(value, path) {
  if (Array.isArray(path)) {
    const out = [];
    for (const p of path) {
      const k = extract(value, p);
      if (k === undefined) return undefined;
      out.push(k);
    }
    return out;
  }
  if (path === "") return convert(value);
  let at = value;
  for (const part of path.split(".")) {
    if (at === null || at === undefined) return undefined;
    at = at[part];
  }
  return at === undefined ? undefined : convert(at);
}

// ---- data ----
class Store {
  constructor(name, keyPath, autoIncrement) {
    this.name = name;
    this.keyPath = keyPath;
    this.autoIncrement = autoIncrement;
    this.nextKey = 1;
    this.rows = []; // { key, value } in key order
    this.indexes = new Map();
  }
  find(key) {
    let lo = 0;
    let hi = this.rows.length;
    // Appends are the common write.
    if (hi > 0) {
      const c = compare(key, this.rows[hi - 1].key);
      if (c > 0) return ~hi;
      if (c === 0) return hi - 1;
      hi--;
    }
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      const c = compare(this.rows[mid].key, key);
      if (c === 0) return mid;
      if (c < 0) lo = mid + 1;
      else hi = mid;
    }
    return ~lo;
  }
}
class Index {
  constructor(name, keyPath, unique, multiEntry) {
    this.name = name;
    this.keyPath = keyPath;
    this.unique = unique;
    this.multiEntry = multiEntry;
    this.rows = []; // { key, row } in (key, row.key) order
  }
  keysOf(row) {
    const { value } = row;
    if (value === null || typeof value !== "object") return [];
    if (this.multiEntry && !Array.isArray(this.keyPath)) {
      const raw = value[this.keyPath];
      if (Array.isArray(raw)) return raw.map(convert).filter((k, i, all) => k !== undefined && all.findIndex((o) => o !== undefined && compare(o, k) === 0) === i);
    }
    const key = extract(value, this.keyPath);
    return key === undefined ? [] : [key];
  }
  place(key, primary) {
    let lo = 0;
    let hi = this.rows.length;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      const at = this.rows[mid];
      const c = compare(at.key, key) || compare(at.row.key, primary);
      if (c < 0) lo = mid + 1;
      else hi = mid;
    }
    return lo;
  }
  clash(key) {
    return this.rows.some((r) => compare(r.key, key) === 0);
  }
  add(row) {
    for (const key of this.keysOf(row)) this.rows.splice(this.place(key, row.key), 0, { key, row });
  }
  drop(row) {
    for (const key of this.keysOf(row)) {
      const i = this.place(key, row.key);
      if (this.rows[i]?.row === row) this.rows.splice(i, 1);
    }
  }
}
function lowest(rows, range) {
  if (range === null || range.lower === undefined) return 0;
  let lo = 0;
  let hi = rows.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    const c = compare(rows[mid].key, range.lower);
    if (c < 0 || (c === 0 && range.lowerOpen)) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}
function* within(rows, range) {
  for (let i = lowest(rows, range); i < rows.length && covers(range, rows[i].key); i++) yield rows[i];
}

class Database {
  constructor(profile, name) {
    this.profile = profile;
    this.name = name;
    this.version = 0;
    this.stores = new Map();
    this.connections = new Set();
    this.transactions = [];
    this.opens = [];
    this.opening = null;
  }
  schedule() {
    const live = this.transactions;
    for (let i = 0; i < live.length; i++) {
      const tx = live[i];
      if (tx._started) continue;
      let blocked = false;
      for (let j = 0; j < i && !blocked; j++) blocked = conflicts(live[j], tx);
      if (blocked) continue;
      tx._started = true;
      tx._enqueue();
    }
  }
  finished(tx) {
    const i = this.transactions.indexOf(tx);
    if (i >= 0) this.transactions.splice(i, 1);
    this.schedule();
    tx.db._maybeClosed();
  }
  // Opens and deletes of one database run one after another.
  nextOpen() {
    while (this.opening === null && this.opens.length > 0) {
      const job = this.opens.shift();
      if (job.realm.dead) continue;
      this.opening = job;
      job.realm.task(job.run);
    }
  }
  openDone(job) {
    if (this.opening !== job) return;
    this.opening = null;
    if (this.version === 0 && this.connections.size === 0 && this.opens.length === 0) this.profile.databases.delete(this.name);
    this.nextOpen();
  }
}
function conflicts(a, b) {
  if (a.mode === "readonly" && b.mode === "readonly") return false;
  if (a.mode === "versionchange" || b.mode === "versionchange") return true;
  for (const name of a._scope) if (b._scope.has(name)) return true;
  return false;
}

// ---- API objects ----
class Names extends Array {
  contains(name) {
    return this.includes(name);
  }
  item(i) {
    return this[i] ?? null;
  }
}
const names = (iterable) => Names.from([...iterable].sort());

export class IDBRequest extends EventTarget {
  constructor(realm, source, transaction) {
    super();
    this._realm = realm;
    this.source = source;
    this.transaction = transaction;
    this.readyState = "pending";
    this._result = undefined;
    this.error = null;
    this.onsuccess = null;
    this.onerror = null;
  }
  get result() {
    if (this.readyState === "pending") throw fail("InvalidStateError", "The request has not finished.");
    return this._result;
  }
  _eventPath() {
    return this.transaction === null ? [this] : [this, this.transaction, this.transaction.db];
  }
}
export class IDBOpenDBRequest extends IDBRequest {
  constructor(realm) {
    super(realm, null, null);
    this.onblocked = null;
    this.onupgradeneeded = null;
  }
  _eventPath() {
    return [this];
  }
}
class IDBVersionChangeEvent extends Event {
  constructor(type, oldVersion, newVersion) {
    super(type);
    this.oldVersion = oldVersion;
    this.newVersion = newVersion;
  }
}

export class IDBTransaction extends EventTarget {
  constructor(db, scope, mode, durability) {
    super();
    this._realm = db._realm;
    this.db = db;
    this.mode = mode;
    this.durability = durability;
    this.error = null;
    this.onabort = this.oncomplete = this.onerror = null;
    this._scope = scope;
    this._state = "active";
    this._requests = [];
    this._undo = [];
    this._adds = false;
    this._handles = new Map();
    this._started = false;
    this._queued = false;
    this._explicit = false;
    this._realm.liveTransactions.push(this);
    db._database.transactions.push(this);
  }
  _eventPath() {
    return [this, this.db];
  }
  get objectStoreNames() {
    return names(this._scope);
  }
  objectStore(name) {
    if (this._state === "finished") throw fail("InvalidStateError", "The transaction has finished.");
    const store = this.db._database.stores.get(name);
    if (!this._scope.has(name) || store === undefined) throw fail("NotFoundError", `No objectStore named ${name} in this transaction`);
    let handle = this._handles.get(name);
    if (handle === undefined) this._handles.set(name, (handle = new IDBObjectStore(this, store)));
    return handle;
  }
  abort() {
    if (this._state === "committing" || this._state === "finished") throw fail("InvalidStateError", "The transaction is committing or finished.");
    this._abort(null);
  }
  commit() {
    if (this._state !== "active") throw fail("InvalidStateError", "The transaction is not active.");
    this._explicit = true;
    this._state = "committing";
    this._enqueue();
  }
  _request(source, run, existing) {
    if (this._state !== "active") throw fail("TransactionInactiveError", "The transaction is not active.");
    const request = existing ?? new IDBRequest(this._realm, source, this);
    request.readyState = "pending";
    this._requests.push({ request, run });
    if (this._started) this._enqueue();
    return request;
  }
  _enqueue() {
    if (this._queued || !this._started || this._state === "finished") return;
    this._queued = true;
    const delay = this.db._database.profile.latency();
    const step = () => {
      this._queued = false;
      this._step();
    };
    if (delay > 0) this._realm.setTimeout(step, delay, [], false);
    else this._realm.task(step);
  }
  // One request, or the commit once none is left.
  _step() {
    if (this._state === "finished") return;
    const next = this._requests.shift();
    if (next === undefined) {
      this._commit();
      return;
    }
    const { request, run } = next;
    let event;
    try {
      request._result = run();
      request.error = null;
      event = new Event("success");
    } catch (error) {
      if (!(error instanceof DOMException)) throw error;
      request._result = undefined;
      request.error = error;
      event = new Event("error", { bubbles: true, cancelable: true });
    }
    request.readyState = "done";
    const active = this._explicit ? "committing" : "active";
    this._state = active;
    if (!this._explicit) this._realm.liveTransactions.push(this);
    const threw = this._realm.watchErrors(() => request.dispatchEvent(event));
    if (this._state !== active) return;
    if (threw) this._abort(fail("AbortError", "An event handler threw."));
    else if (event.type === "error" && !event.defaultPrevented) this._abort(request.error);
    else this._enqueue();
  }
  _commit() {
    const fault = this.mode === "readonly" ? null : this.db._database.profile.takeCommitFault(this._adds);
    if (fault !== null) {
      this._abort(fault === "quota" ? fail("QuotaExceededError", "The quota has been exceeded.") : fail("UnknownError", "Internal error committing transaction."));
      return;
    }
    this._state = "finished";
    this._undo = null;
    if (this.mode !== "readonly") {
      this._realm.commits++;
      this._realm.step();
    }
    if (this.mode === "versionchange") this._onfinish(true);
    this.dispatchEvent(new Event("complete"));
    this.db._database.finished(this);
  }
  _rollback() {
    this._state = "finished";
    for (let i = this._undo.length - 1; i >= 0; i--) this._undo[i]();
    this._undo = null;
  }
  _abort(error) {
    this._rollback();
    this.error = error;
    const pending = this._requests;
    this._requests = [];
    const realm = this._realm;
    for (const { request } of pending) {
      realm.task(() => {
        request.readyState = "done";
        request._result = undefined;
        request.error = fail("AbortError", "The transaction was aborted.");
        request.dispatchEvent(new Event("error", { bubbles: true, cancelable: true }));
      });
    }
    realm.task(() => {
      this.dispatchEvent(new Event("abort", { bubbles: true }));
      if (this.mode === "versionchange") this._onfinish(false);
      this.db._database.finished(this);
    });
  }
  // Called once the microtasks that could still use the transaction have run.
  _deactivate() {
    if (this._state !== "active") return;
    this._state = "inactive";
    if (this._requests.length === 0) this._enqueue();
  }
}

class Source {
  constructor(tx, data) {
    this._tx = tx;
    this._data = data;
    this.keyPath = data.keyPath;
  }
  get name() {
    return this._data.name;
  }
  get(query) {
    const range = toRange(query, false);
    return this._tx._request(this, () => {
      const [row] = within(this._data.rows, range);
      return row === undefined ? undefined : structuredClone(this._value(row));
    });
  }
  getKey(query) {
    const range = toRange(query, false);
    return this._tx._request(this, () => {
      const [row] = within(this._data.rows, range);
      return row === undefined ? undefined : this._primary(row);
    });
  }
  getAll(query, count) {
    const range = toRange(query, true);
    return this._tx._request(this, () => this._collect(range, count, (row) => structuredClone(this._value(row))));
  }
  getAllKeys(query, count) {
    const range = toRange(query, true);
    return this._tx._request(this, () => this._collect(range, count, (row) => structuredClone(this._primary(row))));
  }
  _collect(range, count, map) {
    const out = [];
    const limit = count ? count : Infinity;
    for (const row of within(this._data.rows, range)) {
      if (out.length >= limit) break;
      out.push(map(row));
    }
    return out;
  }
  count(query) {
    const range = toRange(query, true);
    return this._tx._request(this, () => this._collect(range, 0, () => 1).length);
  }
  openCursor(query, direction = "next") {
    return this._cursor(toRange(query, true), direction, true);
  }
  openKeyCursor(query, direction = "next") {
    return this._cursor(toRange(query, true), direction, false);
  }
  _cursor(range, direction, withValue) {
    const cursor = new IDBCursor(this, range, direction, withValue);
    cursor.request = this._tx._request(this, () => cursor._advance(undefined, undefined, 1));
    return cursor.request;
  }
}

export class IDBObjectStore extends Source {
  get autoIncrement() {
    return this._data.autoIncrement;
  }
  get transaction() {
    return this._tx;
  }
  get indexNames() {
    return names(this._data.indexes.keys());
  }
  _value(row) {
    return row.value;
  }
  _primary(row) {
    return row.key;
  }
  add(value, key) {
    return this._write(value, key, true);
  }
  put(value, key) {
    return this._write(value, key, false);
  }
  _writable() {
    if (this._tx._state !== "active") throw fail("TransactionInactiveError", "The transaction is not active.");
    if (this._tx.mode === "readonly") throw fail("ReadOnlyError", "The transaction is read-only.");
  }
  _write(value, explicit, noOverwrite) {
    this._writable();
    const store = this._data;
    const copy = structuredClone(value);
    let key;
    if (store.keyPath !== null) {
      if (explicit !== undefined) throw fail("DataError", "The object store uses in-line keys and the key parameter was provided.");
      key = extract(copy, store.keyPath);
      if (key === undefined && !store.autoIncrement) throw fail("DataError", "Evaluating the object store's key path did not yield a value.");
    } else if (explicit !== undefined) key = toKey(explicit);
    else if (!store.autoIncrement) throw fail("DataError", "The object store uses out-of-line keys and no key was provided.");
    return this._tx._request(this, () => {
      this._tx._adds = true;
      const undo = this._tx._undo;
      if (store.autoIncrement) {
        const before = store.nextKey;
        if (key === undefined) {
          key = store.nextKey++;
          if (store.keyPath !== null) copy[store.keyPath] = key;
        } else if (typeof key === "number" && key >= store.nextKey) store.nextKey = Math.floor(key) + 1;
        undo.push(() => {
          store.nextKey = before;
        });
      }
      const at = store.find(key);
      const old = at >= 0 ? store.rows[at] : null;
      if (old !== null && noOverwrite) throw fail("ConstraintError", "Key already exists in the object store.");
      const row = { key, value: copy };
      for (const index of store.indexes.values()) {
        if (!index.unique) continue;
        for (const k of index.keysOf(row))
          if (index.rows.some((r) => r.row !== old && compare(r.key, k) === 0)) throw fail("ConstraintError", `Unable to add key to index '${index.name}': at least one key does not satisfy the uniqueness requirements.`);
      }
      if (old !== null) {
        for (const index of store.indexes.values()) index.drop(old);
        store.rows[at] = row;
      } else store.rows.splice(~at, 0, row);
      for (const index of store.indexes.values()) index.add(row);
      undo.push(() => {
        for (const index of store.indexes.values()) index.drop(row);
        const i = store.find(key);
        if (old === null) store.rows.splice(i, 1);
        else {
          store.rows[i] = old;
          for (const index of store.indexes.values()) index.add(old);
        }
      });
      return structuredClone(key);
    });
  }
  delete(query) {
    this._writable();
    const range = toRange(query, false);
    return this._tx._request(this, () => void this._remove(range));
  }
  clear() {
    this._writable();
    return this._tx._request(this, () => void this._remove(null));
  }
  _remove(range) {
    const store = this._data;
    const from = lowest(store.rows, range);
    let to = from;
    while (to < store.rows.length && covers(range, store.rows[to].key)) to++;
    if (to === from) return;
    const gone = store.rows.splice(from, to - from);
    const all = store.rows.length === 0;
    const kept = [];
    for (const index of store.indexes.values()) {
      if (all) {
        kept.push([index, index.rows]);
        index.rows = [];
      } else for (const row of gone) index.drop(row);
    }
    this._tx._undo.push(() => {
      store.rows.splice(from, 0, ...gone);
      if (all) for (const [index, rows] of kept) index.rows = rows;
      else for (const index of store.indexes.values()) for (const row of gone) index.add(row);
    });
  }
  index(name) {
    const index = this._data.indexes.get(name);
    if (index === undefined) throw fail("NotFoundError", `No index named ${name}`);
    return new IDBIndex(this, index);
  }
  createIndex(name, keyPath, options) {
    this._upgrading();
    const store = this._data;
    if (store.indexes.has(name)) throw fail("ConstraintError", "An index with the specified name already exists.");
    const index = new Index(name, keyPath, options?.unique === true, options?.multiEntry === true);
    store.indexes.set(name, index);
    this._tx._undo.push(() => store.indexes.delete(name));
    for (const row of store.rows) {
      if (index.unique && index.keysOf(row).some((k) => index.clash(k))) {
        this._tx._abort(fail("ConstraintError", "The index's uniqueness requirement is not met."));
        break;
      }
      index.add(row);
    }
    return new IDBIndex(this, index);
  }
  deleteIndex(name) {
    this._upgrading();
    const index = this._data.indexes.get(name);
    if (index === undefined) throw fail("NotFoundError", `No index named ${name}`);
    this._data.indexes.delete(name);
    this._tx._undo.push(() => this._data.indexes.set(name, index));
  }
  _upgrading() {
    if (this._tx.mode !== "versionchange") throw fail("InvalidStateError", "The database is not running a version change transaction.");
    if (this._tx._state !== "active") throw fail("TransactionInactiveError", "The transaction is not active.");
  }
}

export class IDBIndex extends Source {
  constructor(objectStore, data) {
    super(objectStore._tx, data);
    this.objectStore = objectStore;
    this.unique = data.unique;
    this.multiEntry = data.multiEntry;
  }
  _value(row) {
    return row.row.value;
  }
  _primary(row) {
    return row.row.key;
  }
}

export class IDBCursor {
  constructor(source, range, direction, withValue) {
    this.source = source;
    this.direction = direction;
    this.key = undefined;
    this.primaryKey = undefined;
    this.request = null;
    this._range = range;
    this._withValue = withValue;
    this._ready = false;
  }
  _advance(target, targetPrimary, count) {
    const back = this.direction.startsWith("prev");
    const unique = this.direction.endsWith("unique");
    const rows = [...within(this.source._data.rows, this._range)];
    if (back) rows.reverse();
    const sign = back ? -1 : 1;
    let left = count;
    for (const row of rows) {
      const primary = this.source._primary(row);
      if (this.key !== undefined) {
        const c = compare(row.key, this.key) * sign;
        if (c < 0 || (c === 0 && (unique || compare(primary, this.primaryKey) * sign <= 0))) continue;
      }
      if (target !== undefined) {
        const c = compare(row.key, target) * sign;
        if (c < 0 || (c === 0 && targetPrimary !== undefined && compare(primary, targetPrimary) * sign < 0)) continue;
      }
      this.key = row.key;
      this.primaryKey = primary;
      if (--left > 0) continue;
      if (this._withValue) this.value = structuredClone(this.source._value(row));
      this._ready = true;
      return this;
    }
    this.key = this.primaryKey = this.value = undefined;
    return null;
  }
  _go(run) {
    if (!this._ready) throw fail("InvalidStateError", "The cursor is being iterated or has iterated past its end.");
    this.source._tx._request(this.source, run, this.request);
    this._ready = false;
  }
  continue(key) {
    const target = key === undefined ? undefined : toKey(key);
    this._go(() => this._advance(target, undefined, 1));
  }
  continuePrimaryKey(key, primary) {
    const a = toKey(key);
    const b = toKey(primary);
    this._go(() => this._advance(a, b, 1));
  }
  advance(count) {
    this._go(() => this._advance(undefined, undefined, count));
  }
  update(value) {
    const store = this.source.objectStore ?? this.source;
    return store._data.keyPath === null ? store.put(value, this.primaryKey) : store.put(value);
  }
  delete() {
    return (this.source.objectStore ?? this.source).delete(this.primaryKey);
  }
}

export class IDBDatabase extends EventTarget {
  constructor(realm, database) {
    super();
    this._realm = realm;
    this._database = database;
    this.name = database.name;
    this.version = database.version;
    this._closing = false;
    this._upgrade = null;
    this.onabort = this.onclose = this.onerror = this.onversionchange = null;
    database.connections.add(this);
  }
  get objectStoreNames() {
    return names(this._database.stores.keys());
  }
  createObjectStore(name, options) {
    const tx = this._upgrading();
    const { stores } = this._database;
    if (stores.has(name)) throw fail("ConstraintError", "An object store with the specified name already exists.");
    const store = new Store(String(name), options?.keyPath ?? null, options?.autoIncrement === true);
    stores.set(store.name, store);
    tx._scope.add(store.name);
    tx._undo.push(() => {
      stores.delete(store.name);
      tx._scope.delete(store.name);
    });
    return tx.objectStore(store.name);
  }
  deleteObjectStore(name) {
    const tx = this._upgrading();
    const { stores } = this._database;
    const store = stores.get(name);
    if (store === undefined) throw fail("NotFoundError", "The specified object store was not found.");
    stores.delete(name);
    tx._scope.delete(name);
    tx._handles.delete(name);
    tx._undo.push(() => {
      stores.set(name, store);
      tx._scope.add(name);
    });
  }
  _upgrading() {
    const tx = this._upgrade;
    if (tx === null) throw fail("InvalidStateError", "The database is not running a version change transaction.");
    if (tx._state !== "active") throw fail("TransactionInactiveError", "The transaction is not active.");
    return tx;
  }
  transaction(scope, mode = "readonly", options) {
    if (this._upgrade !== null) throw fail("InvalidStateError", "A version change transaction is running.");
    if (this._closing) throw fail("InvalidStateError", "The database connection is closing.");
    const wanted = new Set(typeof scope === "string" ? [scope] : scope);
    for (const name of wanted) if (!this._database.stores.has(name)) throw fail("NotFoundError", "One of the specified object stores was not found.");
    if (wanted.size === 0) throw fail("InvalidAccessError", "The storeNames parameter was empty.");
    if (mode !== "readonly" && mode !== "readwrite") throw new TypeError(`Invalid transaction mode ${mode}`);
    const tx = new IDBTransaction(this, wanted, mode, options?.durability ?? "default");
    this._database.schedule();
    return tx;
  }
  close() {
    this._closing = true;
    this._maybeClosed();
  }
  _maybeClosed() {
    if (!this._closing || this._database.transactions.some((tx) => tx.db === this)) return;
    if (this._database.connections.delete(this)) this._database.opening?.closed();
  }
}

// ---- one client's view ----
export class IDBFactory {
  constructor(realm, durable) {
    this._realm = realm;
    this._durable = durable;
  }
  cmp(a, b) {
    return compare(toKey(a), toKey(b));
  }
  databases() {
    return Promise.resolve([...this._durable.databases.values()].filter((d) => d.version > 0).map(({ name, version }) => ({ name, version })));
  }
  open(name, version) {
    if (version !== undefined && !(version >= 1)) throw new TypeError("The version must be a positive integer.");
    return this._queue(String(name), (database, request, done) => this._open(database, request, version, done));
  }
  deleteDatabase(name) {
    return this._queue(String(name), (database, request, done, job) => {
      this._others(database, null, request, job, () => {
        const old = database.version;
        database.stores = new Map();
        database.version = 0;
        request.readyState = "done";
        request._result = undefined;
        request.dispatchEvent(new IDBVersionChangeEvent("success", old, null));
        done();
      });
    });
  }
  _queue(name, run) {
    const { databases } = this._durable;
    let database = databases.get(name);
    if (database === undefined) databases.set(name, (database = new Database(this._durable, name)));
    const request = new IDBOpenDBRequest(this._realm);
    const job = { realm: this._realm, closed() {}, run: () => run(database, request, () => database.openDone(job), job) };
    database.opens.push(job);
    database.nextOpen();
    return request;
  }
  _refuse(request, error, done) {
    request.readyState = "done";
    request._result = undefined;
    request.error = error;
    request.dispatchEvent(new Event("error", { bubbles: true, cancelable: true }));
    done();
  }
  _open(database, request, wanted, done) {
    const realm = this._realm;
    if (this._durable.fault === "open") {
      if (this._durable.after === 0) {
        this._durable.struck = true;
        this._refuse(request, fail("UnknownError", "Internal error opening backing store for indexedDB.open."), done);
        return;
      }
      this._durable.after -= 1;
    }
    const version = wanted ?? Math.max(database.version, 1);
    if (database.version > version) {
      this._refuse(request, fail("VersionError", `The requested version (${version}) is less than the existing version (${database.version}).`), done);
      return;
    }
    const succeed = (connection) => {
      request.readyState = "done";
      request._result = connection;
      request.error = null;
      request.dispatchEvent(new Event("success"));
      done();
    };
    if (database.version === version) {
      succeed(new IDBDatabase(realm, database));
      return;
    }
    this._others(database, version, request, database.opening, () => {
      const connection = new IDBDatabase(realm, database);
      const old = database.version;
      database.version = connection.version = version;
      const tx = new IDBTransaction(connection, new Set(database.stores.keys()), "versionchange", "default");
      connection._upgrade = tx;
      tx._undo.push(() => {
        database.version = old;
        connection.version = old;
      });
      tx._onfinish = (committed) => {
        connection._upgrade = null;
        request.transaction = null;
        realm.task(() => {
          if (committed && !connection._closing) {
            succeed(connection);
            return;
          }
          connection.close();
          this._refuse(request, fail("AbortError", "The open was aborted."), done);
        });
      };
      request.readyState = "done";
      request._result = connection;
      request.transaction = tx;
      const threw = realm.watchErrors(() => request.dispatchEvent(new IDBVersionChangeEvent("upgradeneeded", old, version)));
      if (threw && tx._state === "active") tx._abort(fail("AbortError", "An event handler threw."));
      else database.schedule();
    });
  }
  // Asks every other connection to close, then waits for all of them.
  _others(database, version, request, job, proceed) {
    const others = [...database.connections].filter((c) => !c._closing);
    let asked = others.length;
    let blocked = false;
    const check = () => {
      if (asked > 0) return;
      if (database.connections.size === 0) {
        job.closed = () => {};
        this._realm.task(proceed);
      } else if (!blocked) {
        blocked = true;
        this._realm.task(() => {
          if (database.connections.size > 0) request.dispatchEvent(new IDBVersionChangeEvent("blocked", database.version, version));
        });
      }
    };
    job.closed = check;
    for (const connection of others) {
      const answered = () => {
        if (connection._answered === job) return;
        connection._answered = job;
        asked--;
        check();
      };
      connection._drop = answered;
      connection._realm.task(() => {
        if (!connection._closing) connection.dispatchEvent(new IDBVersionChangeEvent("versionchange", database.version, version));
        answered();
      });
    }
    check();
  }
}

// ---- the profile's durable part ----
export class DurableIndexedDB {
  constructor(random) {
    this.databases = new Map();
    this.random = random;
    this.fault = null;
    this.after = 0;
    this.slowMs = 0;
    this.struck = false; // a fault has refused or delayed something, here or in Web Storage
  }
  latency() {
    const ms = this.slowMs === 0 ? 0 : Math.floor(this.random.float() * (this.slowMs + 1));
    this.struck ||= ms > 0;
    return ms;
  }
  // A browser that has no room left still takes a transaction that only removes something.
  takeCommitFault(adds) {
    if (this.fault === null || this.fault === "open" || (this.fault === "quota" && !adds)) return null;
    if (this.after > 0) {
      this.after -= 1;
      return null;
    }
    this.struck = true;
    if (this.fault === "quota") return "quota";
    this.fault = null;
    return "abort";
  }
  // The client is gone: uncommitted work is undone and its connections and requests disappear, without events.
  crash(realm) {
    for (const database of [...this.databases.values()]) {
      database.opens = database.opens.filter((job) => job.realm !== realm);
      for (const tx of database.transactions.filter((t) => t._realm === realm).reverse()) if (tx._state !== "finished") tx._rollback();
      database.transactions = database.transactions.filter((t) => t._realm !== realm);
      for (const connection of [...database.connections]) {
        if (connection._realm !== realm) continue;
        connection._closing = true;
        database.connections.delete(connection);
        connection._drop?.();
      }
      database.schedule();
      const job = database.opening;
      if (job !== null) {
        if (job.realm === realm) database.openDone(job);
        else job.closed();
      }
    }
  }
}
