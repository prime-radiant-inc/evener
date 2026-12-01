import { expect, test } from "vitest";
import { CHILD, createEditorialClient, PARENT, QUESTION, RESUMED } from "./fixture";

test.each([
  [CHILD, "local:editorial-grandchild", "Grandchild report: evidence authored by the independent grandchild."],
  [
    "local:editorial-grandchild",
    "local:editorial-great-grandchild",
    "Great-grandchild report: deeper independent evidence.",
  ],
])("nested transcript %s opens exact distinct %s with truthful ancestry", async (parentRef, ref, text) => {
  const client = createEditorialClient();
  const owner = await client.request("thread/read", { includeTurns: true, ref: parentRef });
  const child = await client.request("thread/read", { includeTurns: true, ref });
  expect(child.thread.evener).toMatchObject({ ref, parentRef, kind: "subagent" });
  expect(child.thread.id).not.toBe(owner.thread.id);
  expect(child.thread.turns?.[0]?.items?.[0]?.text).toBe(text);
  const delegate = owner.thread.evener.diagnostics?.delegates?.find((row) => row.transcriptRef === ref);
  expect(delegate).toMatchObject({
    ownerSessionId: parentRef.slice(6),
    rootSessionId: PARENT.slice(6),
    childSessionId: ref.slice(6),
  });
  const invocation = owner.thread.turns?.[0]?.items?.find((item) => item.toolName === "delegate");
  expect(JSON.parse(invocation?.output ?? "{}")).toMatchObject({
    transcript_ref: ref,
    delegate_id: delegate?.delegateId,
  });
  const location = await client.request("evener/navigation/read", {
    resource: "location",
    ref,
    representationVersion: 3,
  });
  expect(location.data).toMatchObject({ metadata: { ref, top_level_ref: PARENT, top_level: false } });
  expect(client.rejectedRequests).toEqual([]);
});

test("distinct child reads and owner projections never derive current lifecycle from receipts", async () => {
  const client = createEditorialClient();
  const parent = await client.request("thread/read", { includeTurns: true, ref: PARENT });
  const child = await client.request("thread/read", { includeTurns: true, ref: CHILD });
  const resumed = await client.request("thread/read", { includeTurns: true, ref: RESUMED });
  expect(child.thread.evener.parentRef).toBe(PARENT);
  expect(child.thread.id).not.toBe(parent.thread.id);
  expect(child.thread.turns?.[0]?.items?.[0]?.text).toBe(
    "Child report: independent transcript, not the parent snapshot.",
  );
  expect(resumed.thread.turns?.[0]?.items?.[0]?.text).toContain("Previous report:");
  const projections = parent.thread.evener.diagnostics?.delegates;
  expect(projections).toEqual(
    expect.arrayContaining([
      expect.objectContaining({
        delegateId: "dlg_editorial_report",
        ownerSessionId: "editorial-parent",
        status: "idle",
        outcome: "completed",
        resumable: true,
      }),
      expect.objectContaining({
        delegateId: "dlg_editorial_resumed",
        ownerSessionId: "editorial-parent",
        status: "running",
        outcome: "completed",
        terminal: false,
      }),
    ]),
  );
  const items = parent.thread.turns?.[0]?.items ?? [];
  expect(JSON.parse(items.find((item) => item.id === "reported")?.output ?? "{}").status).toBe("running");
  expect(JSON.parse(items.find((item) => item.id === "resumed")?.output ?? "{}").status).toBe("completed");
  expect(projections?.some((row) => row.delegateId === "dlg_editorial_unknown")).toBe(false);
  expect(items.find((item) => item.id === "failure")).toMatchObject({ status: "failed" });
  expect(items.find((item) => item.id === "active")).toMatchObject({ status: "inProgress" });
  const native = items.find((item) => item.id === "long")?.output ?? "";
  expect(native.split("\n")).toHaveLength(160);
  expect(native).toContain("160\tconst fixtureLine160");
  // The long line must survive read_file's 8,000-char retention budget whole
  // (@evener/appwire-client's TOOL_BODY_MAX_CHARS): a sample over that budget drops its head -
  // most of the long line included - before the fold ever runs, and the
  // documented "Show 60 earlier lines" count (160 - 100) no longer matches
  // what renders (docs/web-ui/editorial-preview.md and
  // scripts/editorial-preview-browser.mjs).
  expect(native.length).toBeLessThanOrEqual(8000);
});

test("fixture answer is reflected once, clears attention, and publishes real notifications", async () => {
  const client = createEditorialClient();
  const notifications: string[] = [];
  client.onNotification((notification) => notifications.push(notification.method));
  const snapshot = await client.request("thread/read", { includeTurns: true, ref: QUESTION, subscribe: true });
  const params = {
    ref: QUESTION,
    clientMutationId: "test-answer",
    expectedInstanceId: snapshot.thread.evener.instanceId ?? "",
    input: [{ type: "text", text: "Tool evidence" }],
  };
  const result = await client.request("turn/steer", params);
  expect(result.receipt).toMatchObject({
    clientMutationId: "test-answer",
    disposition: "applied",
    projectionState: "reflected",
  });
  expect((await client.request("turn/steer", params)).receipt.disposition).toBe("replayed");
  const after = await client.request("thread/read", { includeTurns: true, ref: QUESTION });
  expect(after.thread.evener.askPending).toBe(false);
  expect(after.thread.turns).toHaveLength(2);
  expect(after.thread.turns?.[1]?.items).toEqual(
    expect.arrayContaining([
      expect.objectContaining({ text: "Fixture acknowledged: Tool evidence" }),
      expect.objectContaining({ clientMutationId: "test-answer" }),
    ]),
  );
  expect(notifications.filter((method) => method === "history/updated")).toHaveLength(1);
  const manifest = await client.request("evener/navigation/read", { resource: "manifest", representationVersion: 3 });
  expect(manifest.data).toMatchObject({ metadata: { attentionSummary: { needsYou: 0 } } });
  const section = await client.request("evener/navigation/read", {
    resource: "section",
    section: "needs_you",
    representationVersion: 3,
  });
  expect(section.data).toMatchObject({ entities: [] });
  await client.request("thread/unsubscribe", { ref: QUESTION });
  expect(client.rejectedRequests).toEqual([]);
});

test("unexpected requests and unknown refs fail loudly; client instances do not share mutations", async () => {
  const client = createEditorialClient();
  await expect(client.request("thread/read", { includeTurns: true, ref: "local:not-a-fixture" })).rejects.toThrow(
    "Unknown fixture thread",
  );
  await expect(client.request("evener/auth/test", { provider: "fixture-provider" })).rejects.toThrow(
    "no handler scripted",
  );
  expect(client.rejectedRequests).toHaveLength(2);
  const other = createEditorialClient();
  expect((await other.request("thread/read", { includeTurns: true, ref: QUESTION })).thread.evener.askPending).toBe(
    true,
  );
  expect(other.rejectedRequests).toEqual([]);
});
