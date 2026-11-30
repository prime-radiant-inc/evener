// @vitest-environment node

// The IndexedDB adapter's half of the package's MutationOutboxStorage
// port-conformance suite: the web factory hosts the shared contracts over
// fake-indexeddb, the same contracts the native expo-sqlite adapter runs
// (mobile-native/src/mutationOutboxStorage.conformance.test.ts). One set of
// contracts, two hosts.
import {
  buildDehydratedComposerInput,
  mergeComposerCompositions,
  recoverMutationComposition,
} from "@evener/appwire-client";
import { describeMutationOutboxStorage } from "@evener/appwire-client/testing/mutationOutboxStorageConformance";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, expect, test } from "vitest";
import { setMutationClientIdentityForTests } from "./mutationClientIdentity";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";

// Each conformance instance's raw handles, so the legacy contracts can
// rewrite a record exactly as the pre-unresolvedAttempts adapter wrote it.
const legacyHandles = new WeakMap<MutationOutboxIndexedDB, { indexedDB: IDBFactory; databaseName: string }>();

describeMutationOutboxStorage({
  name: "IndexedDB",
  createStorage(options = {}) {
    // The web reads its identity from a module singleton rather than a
    // constructor option; reset it to the requested id (or to undefined) so
    // each conformance test starts from the same place.
    setMutationClientIdentityForTests(options.getOwnClientId?.());
    const indexedDB = new IDBFactory();
    const databaseName = `mutation-outbox-conformance-${crypto.randomUUID()}`;
    const storage = new MutationOutboxIndexedDB({
      indexedDB,
      databaseName,
      createMutationId: options.createMutationId,
      now: options.now,
    });
    legacyHandles.set(storage, { indexedDB, databaseName });
    return storage;
  },
  async stripAttemptCount(storage, clientMutationId) {
    const handle = legacyHandles.get(storage as MutationOutboxIndexedDB);
    if (!handle) throw new Error("conformance storage missing its raw handle");
    await new Promise<void>((resolve, reject) => {
      const open = handle.indexedDB.open(handle.databaseName);
      open.onsuccess = () => {
        const db = open.result;
        const transaction = db.transaction("outbox", "readwrite");
        const store = transaction.objectStore("outbox");
        const get = store.get(clientMutationId);
        get.onsuccess = () => {
          const next = { ...(get.result as Record<string, unknown>) };
          delete next.unresolvedAttempts;
          store.put(next);
        };
        transaction.oncomplete = () => {
          db.close();
          resolve();
        };
        transaction.onerror = () => reject(transaction.error);
      };
      open.onerror = () => reject(open.error);
    });
  },
  async stripCaptureAtEnqueue(storage, clientMutationId) {
    const handle = legacyHandles.get(storage as MutationOutboxIndexedDB);
    if (!handle) throw new Error("conformance storage missing its raw handle");
    await new Promise<void>((resolve, reject) => {
      const open = handle.indexedDB.open(handle.databaseName);
      open.onsuccess = () => {
        const db = open.result;
        const transaction = db.transaction("outbox", "readwrite");
        const store = transaction.objectStore("outbox");
        const get = store.get(clientMutationId);
        get.onsuccess = () => {
          const next = { ...(get.result as Record<string, unknown>) };
          delete next.stopEpochAtEnqueue;
          store.put(next);
        };
        transaction.oncomplete = () => {
          db.close();
          resolve();
        };
        transaction.onerror = () => reject(transaction.error);
      };
      open.onerror = () => reject(open.error);
    });
  },
});

const extraStorages: MutationOutboxIndexedDB[] = [];
afterEach(() => {
  for (const storage of extraStorages.splice(0)) storage.close();
});

function extraStorage(): MutationOutboxIndexedDB {
  let next = 0;
  const storage = new MutationOutboxIndexedDB({
    indexedDB: new IDBFactory(),
    databaseName: `mutation-outbox-extra-${crypto.randomUUID()}`,
    createMutationId: () => `extra-${++next}`,
  });
  extraStorages.push(storage);
  return storage;
}

function attachment(overrides: { presentationId: string; contentSha: string }) {
  return {
    presentationId: overrides.presentationId,
    marker: 1,
    kind: "image" as const,
    name: "a.png",
    mediaType: "image/png",
    size: 4,
    contentSha: overrides.contentSha,
    blob: new Blob([new Uint8Array([1, 2, 3, 4])], { type: "image/png" }),
  };
}

function compositionIntent(contentSha = "sha-a", presentationId = "old-presentation") {
  return {
    targetRef: "ref_a",
    method: "turn/start",
    payload: {
      ref: "ref_a",
      input: [
        {
          type: "image",
          mediaType: "image/png",
          name: "a.png",
          metadata: { marker: "1", attachmentRefId: presentationId, contentSha, size: "4" },
        },
      ],
    },
    attachments: [attachment({ presentationId, contentSha })],
    optimisticDisplay: { method: "turn/start", input: [] },
    composerText: "",
  };
}

test("resend ignores an ephemeral attachment ref while detecting changed bytes", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(compositionIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });

  const replay = await storage.resendRecovery(
    original.clientMutationId,
    compositionIntent("sha-a", "new-presentation"),
  );
  expect(replay?.payload.clientMutationId).toBe(original.clientMutationId);

  const second = extraStorage();
  const first = await second.enqueueIntent(compositionIntent());
  await second.transferToRecovery(first.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });
  const changed = await second.resendRecovery(first.clientMutationId, compositionIntent("sha-b", "new-presentation"));
  expect(changed?.payload.clientMutationId).toBe(changed?.clientMutationId);
});

test("preserve compares attachment identity without its presentation id", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(compositionIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  const base = await storage.getRecovery(original.clientMutationId);
  if (!base) throw new Error("missing recovery");
  const intent = compositionIntent();

  const same = await storage.preserveRecoveryComposition(
    base,
    intent.payload.input,
    [attachment({ presentationId: "another-staging", contentSha: "sha-a" })],
    "",
  );
  expect(same?.clientMutationId).toBe(base.clientMutationId);

  const changed = await storage.preserveRecoveryComposition(
    base,
    intent.payload.input,
    [attachment({ presentationId: "another-staging", contentSha: "sha-b" })],
    "",
  );
  expect(changed?.clientMutationId).not.toBe(base.clientMutationId);
});

test("an uncertain recovery freezes the original wire attachments across edits and retains them for display", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(compositionIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });

  await storage.updateRecoveryInput(
    original.clientMutationId,
    [{ type: "text", text: "edited" }],
    [],
    "edited",
    undefined,
    undefined,
    undefined,
    0,
  );
  const recovery = (await storage.getRecovery(original.clientMutationId)) as unknown as {
    attachments: { presentationId: string }[];
    originalWireAttachments?: { presentationId: string }[];
  };
  expect(recovery.attachments).toEqual([]);
  expect(recovery.originalWireAttachments?.map((item) => item.presentationId)).toEqual(["old-presentation"]);

  await storage.settleReceipt(original.clientMutationId, "pending");
  const [accepted] = await storage.listOptimistic("ref_a");
  if (!accepted) throw new Error("the accepted copy is missing");
  expect(accepted.attachments.map((item) => item.presentationId)).toEqual(["old-presentation"]);
  expect((accepted.payload.input as { metadata?: Record<string, string> }[])[0]?.metadata).toMatchObject({
    attachmentRefId: "old-presentation",
  });
});

test("preserve recognizes the same composition under a restaged attachment ref", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(compositionIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  const base = await storage.getRecovery(original.clientMutationId);
  if (!base) throw new Error("missing recovery");

  // The resend restages the same bytes under a fresh presentation id; only the
  // staging changed, so the row still owns this composition.
  const restaged = compositionIntent("sha-a", "fresh-presentation");
  const same = await storage.preserveRecoveryComposition(
    base,
    restaged.payload.input,
    [attachment({ presentationId: "fresh-presentation", contentSha: "sha-a" })],
    "",
  );
  expect(same?.clientMutationId).toBe(base.clientMutationId);
});

const inlinePngSha =
  "27864cc5219a951a7a6e52b8c8dddf6981d098da1658d96258c870b2c88dfbcb51841aea172a28bafa6a79731165584677066045c959ed0f9929688d04defc29";

// The legacy row's own attachment: the bytes live in a Blob, the payload
// carries the same three bytes inline. Its own function keeps the spread in
// the resend below required (an indexed array read is optional under
// noUncheckedIndexedAccess).
function legacyInlineAttachment() {
  return {
    presentationId: "old-presentation",
    marker: 1,
    kind: "image" as const,
    name: "a.png",
    mediaType: "image/png",
    size: 3,
    contentSha: inlinePngSha,
    blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
  };
}

// A legacy record's payload carries the bytes inline; a v6 resend names them
// through metadata. Both describe one composition when the bytes agree.
function legacyInlineIntent() {
  return {
    targetRef: "ref_a",
    method: "turn/start" as const,
    payload: {
      ref: "ref_a",
      input: [
        {
          type: "image" as const,
          mediaType: "image/png",
          name: "a.png",
          data: "AQID",
          metadata: { marker: "1" },
        },
      ],
    },
    attachments: [legacyInlineAttachment()],
    optimisticDisplay: { method: "turn/start" as const, input: [] },
    composerText: "",
  };
}

function dehydratedResendIntent(contentSha = inlinePngSha, presentationId = "fresh-presentation") {
  return {
    ...legacyInlineIntent(),
    payload: {
      ref: "ref_a",
      input: [
        {
          type: "image" as const,
          mediaType: "image/png",
          name: "a.png",
          metadata: { marker: "1", attachmentRefId: presentationId, contentSha, size: "3" },
        },
      ],
    },
    attachments: [
      {
        ...legacyInlineAttachment(),
        presentationId,
        contentSha,
      },
    ],
  };
}

test("a v6 resend of a legacy inline wire payload inherits its wire identity", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(legacyInlineIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });

  const replay = await storage.resendRecovery(original.clientMutationId, dehydratedResendIntent());
  expect(replay?.payload.clientMutationId).toBe(original.clientMutationId);

  const second = extraStorage();
  const first = await second.enqueueIntent(legacyInlineIntent());
  await second.transferToRecovery(first.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });
  const changed = await second.resendRecovery(
    first.clientMutationId,
    dehydratedResendIntent("sha-different", "fresh-presentation"),
  );
  expect(changed?.payload.clientMutationId).toBe(changed?.clientMutationId);
});

test("a v6 resend of a markerless v5 inline image payload replays its frozen wire payload under its original id", async () => {
  const markerlessV5 = {
    ...legacyInlineIntent(),
    payload: {
      ref: "ref_a",
      input: [
        {
          type: "image" as const,
          mediaType: "image/png",
          name: "a.png",
          data: "AQID",
        },
      ],
    },
  };
  const storage = extraStorage();
  const original = await storage.enqueueIntent(markerlessV5);
  await storage.transferToRecovery(original.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });

  const replay = await storage.resendRecovery(original.clientMutationId, {
    ...dehydratedResendIntent(),
    method: "turn/queue",
  });
  expect(replay?.payload.clientMutationId).toBe(original.clientMutationId);
  expect(replay?.method).toBe("turn/start");
  expect(replay?.payload.input).toEqual(markerlessV5.payload.input);

  // Editing the bytes still mints a fresh mutation identity.
  const second = extraStorage();
  const first = await second.enqueueIntent(markerlessV5);
  await second.transferToRecovery(first.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });
  const edited = await second.resendRecovery(
    first.clientMutationId,
    dehydratedResendIntent("sha-different", "fresh-presentation"),
  );
  expect(edited?.payload.clientMutationId).toBe(edited?.clientMutationId);
  expect(edited?.clientMutationId).not.toBe(first.clientMutationId);
});

test("preserve recognizes a legacy inline composition against a dehydrated resend", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(legacyInlineIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected");
  const base = await storage.getRecovery(original.clientMutationId);
  if (!base) throw new Error("missing recovery");

  // The base payload carries the three bytes inline; the resend names them
  // through metadata. Same bytes, same composition, so the stale row is the
  // composition's one owner.
  const same = await storage.preserveRecoveryComposition(
    base,
    dehydratedResendIntent().payload.input,
    [{ ...legacyInlineAttachment(), presentationId: "fresh-presentation" }],
    "",
  );
  expect(same?.clientMutationId).toBe(base.clientMutationId);

  // Different bytes are different work and mint a fresh owner.
  const changed = await storage.preserveRecoveryComposition(
    base,
    dehydratedResendIntent("sha-different", "fresh-presentation").payload.input,
    [{ ...legacyInlineAttachment(), presentationId: "fresh-presentation", contentSha: "sha-different" }],
    "",
  );
  expect(changed?.clientMutationId).not.toBe(base.clientMutationId);
});

test("a resend rewrites attachmentRefId to the fresh presentation ids it stages", async () => {
  const storage = extraStorage();
  const original = await storage.enqueueIntent(compositionIntent());
  await storage.transferToRecovery(original.clientMutationId, "rejected");

  const replay = await storage.resendRecovery(original.clientMutationId, compositionIntent());
  if (!replay) throw new Error("missing resend");
  const presentationId = replay.attachments[0]?.presentationId;
  expect(presentationId).toBeDefined();
  expect(presentationId).not.toBe("old-presentation");
  const input = replay.payload.input as Array<{ metadata?: { attachmentRefId?: string } }>;
  expect(input[0]?.metadata?.attachmentRefId).toBe(presentationId);
});

test("editing and resending a delivery-uncertain message with a marker gap keeps its original wire clientMutationId", async () => {
  const storage = extraStorage();
  const staged = {
    presentationId: "gap-presentation",
    marker: 2,
    kind: "file" as const,
    name: "notes.pdf",
    mediaType: "application/pdf",
    size: 3,
    contentSha: "sha-gap",
    blob: new Blob([new Uint8Array([1, 2, 3])], { type: "application/pdf" }),
  };
  const originalInput = buildDehydratedComposerInput("see [file 2]", [
    {
      marker: staged.marker,
      kind: staged.kind,
      name: staged.name,
      mediaType: staged.mediaType,
      size: staged.size,
      contentSha: staged.contentSha,
      attachmentRefId: staged.presentationId,
    },
  ]);
  const original = await storage.enqueueIntent({
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: originalInput },
    attachments: [staged],
    optimisticDisplay: { method: "turn/start", input: originalInput },
    composerText: "see [file 2]",
  });
  await storage.transferToRecovery(original.clientMutationId, "rejected", undefined, {
    wireDeliveryUncertain: true,
  });
  const recovery = await storage.getRecovery(original.clientMutationId);
  if (!recovery) throw new Error("missing recovery");

  // Edit into an empty composer and send unchanged: marker 2 stays 2, so the
  // wire payload inherits the original clientMutationId for deduplication.
  const merged = mergeComposerCompositions(
    { text: "", attachments: [], skillNames: [], commandNames: [] },
    recoverMutationComposition(recovery),
  );
  const resendAttachments = merged.attachments.map((item) => ({
    ...staged,
    presentationId: "fresh-gap-presentation",
    marker: item.marker,
  }));
  const resendInput = buildDehydratedComposerInput(
    merged.text,
    resendAttachments.map((item) => ({
      marker: item.marker,
      kind: item.kind,
      name: item.name,
      mediaType: item.mediaType,
      size: item.size,
      contentSha: item.contentSha,
      attachmentRefId: item.presentationId,
    })),
  );
  const replay = await storage.resendRecovery(original.clientMutationId, {
    targetRef: "ref_a",
    method: "turn/start",
    payload: { ref: "ref_a", input: resendInput },
    attachments: resendAttachments,
    optimisticDisplay: { method: "turn/start", input: resendInput },
    composerText: merged.text,
  });
  expect(replay?.payload.clientMutationId).toBe(original.clientMutationId);
});
