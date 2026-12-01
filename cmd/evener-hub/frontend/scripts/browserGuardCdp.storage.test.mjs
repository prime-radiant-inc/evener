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

// One origin's localStorage, which every document loading on that origin reads
// and writes - the sharing that makes a predecessor's late write visible to its
// successor. A document models the two page-side things the seam touches:
// local (session or window) storage and the Storage.prototype.setItem stub.
function createOrigin() {
  const entries = new Map();
  return {
    entries,
    openDocument() {
      const storagePrototype = {
        setItem(key, value) {
          entries.set(key, value);
        },
      };
      const localStorage = {
        clear() {
          entries.clear();
        },
        getItem(key) {
          return entries.get(key) ?? null;
        },
      };
      return {
        // `retireDocumentStorage`'s page-side evaluation, in this fake's terms.
        evaluate(expression) {
          if (expression.includes("localStorage.clear()")) localStorage.clear();
          if (expression.includes("Storage.prototype.setItem")) storagePrototype.setItem = () => {};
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
  assert.equal(origin.entries.get(LAYOUT_KEY), "predecessor-layout");

  await retireDocumentStorage(sendTo(outgoing));

  // The successor's document-start clear, then the predecessor's still-armed
  // save arrives late - the ordering that seeds the measured page.
  origin.entries.clear();
  outgoing.saveLayout();

  assert.equal(
    origin.entries.has(LAYOUT_KEY),
    false,
    "the successor must boot with empty storage, not the predecessor's saved layout",
  );
});

test("retiring storage clears what the predecessor had already saved", async () => {
  const origin = createOrigin();
  const outgoing = origin.openDocument();
  outgoing.saveLayout();

  await retireDocumentStorage(sendTo(outgoing));

  assert.equal(origin.entries.size, 0);
});
