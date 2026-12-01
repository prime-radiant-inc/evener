// The guard seam's storage isolation: the document a measurement replaces must
// not be able to write storage after its successor's start-time clear.
//
// Every browser guard loads its fixture into a new document with
// `localStorage.clear()` registered through
// Page.addScriptToEvaluateOnNewDocument - the clear runs when the NEXT document
// starts. The outgoing document is still live at that moment, and it keeps
// writing until Chrome destroys it: the workspace's layout save is debounced
// (DockHost's saveLayout) and also flushed on unmount, so a measurement that
// begins right after a route change can deliver its predecessor's saved layout
// after that clear. The new document then boots by restoring the predecessor's
// workspace instead of an empty one (#8031: shellguard measured the split left
// by its predecessor's `/new` spawn pane as the collapsed-sidebar single-pane
// case).
import assert from "node:assert/strict";
import { test } from "node:test";

import { retireDocumentStorage } from "./browserGuardCdp.mjs";

const LAYOUT_KEY = "evener.workspace.layout.v2";

function createEntries() {
  const entries = new Map();
  return {
    entries,
    clear() {
      entries.clear();
    },
    getItem(key) {
      return entries.get(key) ?? null;
    },
  };
}

// One origin's storage, shared by every document that loads on it - which is
// what makes a predecessor's late write visible to its successor. A document
// gets its own `localStorage`/`sessionStorage` objects and its own
// Storage.prototype, and `evaluate` runs the seam's real page-side script
// against those three globals, so the test exercises the script itself rather
// than re-implementing it.
function createOrigin() {
  const localStorage = createEntries();
  const sessionStorage = createEntries();
  return {
    localStorage,
    openDocument() {
      const storagePrototype = {
        setItem(key, value) {
          localStorage.entries.set(key, value);
        },
      };
      return {
        evaluate(expression) {
          const Storage = { prototype: storagePrototype };
          new Function("localStorage", "sessionStorage", "Storage", expression)(
            localStorage,
            sessionStorage,
            Storage,
          );
        },
        // The product's debounced layout save, still armed in a document that is
        // being replaced.
        saveLayout() {
          storagePrototype.setItem(LAYOUT_KEY, "predecessor-layout");
        },
      };
    },
  };
}

function sendTo(outgoing) {
  return async (method, params) => {
    assert.equal(method, "Runtime.evaluate");
    outgoing.evaluate(params.expression);
    // `evaluate` reads `response.result.result.value`, with `exceptionDetails`
    // absent on success.
    return { result: { result: { value: undefined } } };
  };
}

test("a replaced document cannot write storage after its successor's start-time clear", async () => {
  const origin = createOrigin();
  const outgoing = origin.openDocument();
  // A live page that booted and saved its workspace layout.
  outgoing.saveLayout();
  assert.equal(origin.localStorage.entries.get(LAYOUT_KEY), "predecessor-layout");

  await retireDocumentStorage(sendTo(outgoing));

  // The successor's document-start clear, then the predecessor's still-armed
  // save arrives late - the ordering that seeds the measured page.
  origin.localStorage.clear();
  outgoing.saveLayout();

  assert.equal(
    origin.localStorage.entries.has(LAYOUT_KEY),
    false,
    "the successor must boot with empty storage, not the predecessor's saved layout",
  );
});

test("retiring storage clears what the predecessor had already saved", async () => {
  const origin = createOrigin();
  const outgoing = origin.openDocument();
  outgoing.saveLayout();

  await retireDocumentStorage(sendTo(outgoing));

  assert.equal(origin.localStorage.entries.size, 0);
});
