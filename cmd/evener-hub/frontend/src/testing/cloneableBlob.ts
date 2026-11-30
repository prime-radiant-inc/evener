// The frontend's TypeScript program has no Node types; this module runs only
// under Vitest, where node:buffer is available.
// @ts-expect-error -- see above
import { Blob as NodeBlob } from "node:buffer";

// IndexedDB stores values through the realm's structuredClone, and jsdom's own
// Blob is not structured-cloneable: it comes back from a read as a plain
// object with no bytes, so an attachment hydrated after a round trip has
// nothing to encode. Node's Blob is a real, cloneable Blob, and the browser
// clones its Blob natively, so a jsdom test that persists attachment bytes
// uses it to exercise the same storage round trip production gets.
//
// Assigned rather than stubbed through vi: suites that stage canvas or image
// decode globals call vi.unstubAllGlobals() in afterEach, and a stubbed Blob
// would be restored to jsdom's own for every later test in the file - the
// first test would pass and every one after it would read back a Blob-less
// record.
globalThis.Blob = NodeBlob as unknown as typeof Blob;

// jsdom's own URL.createObjectURL reads the internals of a jsdom Blob and
// throws for the Node Blob above. These suites only need a stable, unique URL
// per staged object, so pair the replacement with one that accepts any Blob.
// Direct assignment for the same reason as the Blob above: vi.unstubAllGlobals
// must not take it back mid-file.
let nextObjectURL = 0;
URL.createObjectURL = () => {
  nextObjectURL += 1;
  return `blob:cloneable-${nextObjectURL}`;
};
URL.revokeObjectURL = () => undefined;
