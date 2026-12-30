/**
 * MemoryStorage is an in-memory Storage for tests. Node's own experimental
 * Web Storage global is disabled in every worker (vite.config.ts passes
 * --no-experimental-webstorage), so jsdom's localStorage works and each test
 * file starts with the empty, isolated local storage its own context gives
 * it. A test installs a MemoryStorage only when it needs to subclass or spy
 * on the storage (FailingStorage, the prefs tests) or to reset the storage
 * between the tests of one file. Install it with installLocalStorage below.
 */
export class MemoryStorage implements Storage {
  private store = new Map<string, string>();
  get length(): number {
    return this.store.size;
  }
  key(index: number): string | null {
    return Array.from(this.store.keys())[index] ?? null;
  }
  getItem(key: string): string | null {
    return this.store.get(key) ?? null;
  }
  setItem(key: string, value: string): void {
    this.store.set(key, String(value));
  }
  removeItem(key: string): void {
    this.store.delete(key);
  }
  clear(): void {
    this.store.clear();
  }
}

/**
 * installLocalStorage makes `storage` the global localStorage for the rest of
 * the file. A plain `globalThis.localStorage = storage` is not enough under
 * Vitest's vmThreads pool: there the global object is the jsdom window itself,
 * whose localStorage is a getter-only accessor, so the assignment throws.
 */
export function installLocalStorage(storage: Storage): void {
  Object.defineProperty(globalThis, "localStorage", { value: storage, configurable: true, writable: true });
}
