// Two tabs over one storage: each is its own copy of the module, and hears of
// the other's writes as a browser tells it, after they are in storage.
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { SPAWN_DRAFT_PREFIX, savedDrafts } from "./spawnDraftStorage";

const CWD = "/tmp/two-tabs";

interface Tab {
  form: typeof import("./spawnDrafts");
  hear: (event: StorageEvent) => void;
}

let first: Tab;
let second: Tab;
let writing: Tab | undefined;
let unheard: { by: Tab | undefined; event: StorageEvent }[] = [];

class SharedStorage extends MemoryStorage {
  override setItem(key: string, newValue: string): void {
    unheard.push({
      by: writing,
      event: new StorageEvent("storage", { key, oldValue: this.getItem(key), newValue }),
    });
    super.setItem(key, newValue);
  }
}

async function loadTab(): Promise<Tab> {
  vi.resetModules();
  const listeners: ((event: StorageEvent) => void)[] = [];
  const listen = vi.spyOn(window, "addEventListener").mockImplementation((type, listener) => {
    if (type === "storage" && typeof listener === "function") listeners.push(listener as (event: StorageEvent) => void);
  });
  const form = await import("./spawnDrafts");
  listen.mockRestore();
  return { form, hear: (event) => listeners.forEach((listener) => void listener(event)) };
}

function inTab(tab: Tab, act: () => void): void {
  writing = tab;
  act();
  writing = undefined;
}

function open(tab: Tab): void {
  inTab(tab, () => tab.form.selectSpawnDirectory(CWD));
}

function type(tab: Tab, text: string): void {
  inTab(tab, () => tab.form.updateSpawnPrompt(tab.form.selectSpawnDirectory(CWD), text));
}

/** Delivers every write, and those it causes, until the tabs are quiet. */
function settle(): void {
  let heard = 0;
  for (let next = unheard.shift(); next; next = unheard.shift()) {
    heard += 1;
    expect(heard).toBeLessThan(20);
    const { by, event } = next;
    for (const tab of [first, second]) if (tab !== by) inTab(tab, () => tab.hear(event));
  }
}

const messages = () =>
  savedDrafts()
    .map((saved) => saved.fields.prompt)
    .sort();

beforeAll(async () => {
  first = await loadTab();
  second = await loadTab();
}, 120_000);

beforeEach(() => {
  sessionStorage.clear();
  installLocalStorage(new SharedStorage());
  first.form.resetSpawnDraftsForTests();
  second.form.resetSpawnDraftsForTests();
  unheard = [];
});

afterEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

test("a tab saves its message once when another tab replaces it", () => {
  type(first, "from the first");
  open(second);
  type(second, "from the second");
  settle();
  expect(messages()).toEqual(["from the first", "from the second"]);
  type(second, "from the second, longer");
  type(first, "from the first, longer");
  settle();
  expect(messages()).toEqual(["from the first, longer", "from the second, longer"]);
});

test("two tabs that write before they hear of each other each save their message once", () => {
  type(first, "in both");
  open(second);
  type(first, "from the first");
  type(second, "from the second");
  settle();
  expect(messages()).toEqual(["from the first", "from the second"]);
});

test("late word of a write that this tab has replaced since moves nothing", () => {
  type(first, "from this tab");
  const [record] = savedDrafts();
  if (!record) throw new Error("nothing is saved");
  const theirs = { ...record, revision: "theirs", fields: { ...record.fields, prompt: "from the other tab" } };
  first.hear(
    new StorageEvent("storage", {
      key: `${SPAWN_DRAFT_PREFIX}${record.id}`,
      oldValue: JSON.stringify(record),
      newValue: JSON.stringify(theirs),
    }),
  );
  expect(savedDrafts()).toEqual([record]);
});

test("a tab that is closed leaves only the message as another tab changed it", () => {
  type(first, "half a message");
  open(second);
  first.form.resetSpawnDraftsForTests();
  type(second, "a whole message");
  settle();
  expect(messages()).toEqual(["a whole message"]);
});
