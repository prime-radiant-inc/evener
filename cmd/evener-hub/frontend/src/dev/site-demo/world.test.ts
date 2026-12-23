import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { CACHING, createDemoClient, WAITING } from "./world";

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
});

async function answer(client: ReturnType<typeof createDemoClient>, option: number) {
  const { thread } = await client.request("thread/read", { includeTurns: true, ref: WAITING });
  const asked = thread.turns?.[0]?.items?.find((item) => item.toolName === "ask_user");
  const { questions } = JSON.parse(asked?.argumentsJson ?? "{}");
  await client.request("turn/start", {
    ref: WAITING,
    threadId: thread.id,
    clientMutationId: `answer-${option}`,
    expectedInstanceId: thread.evener.instanceId ?? "",
    input: [{ type: "text", text: questions[0].options[option].label }],
  });
}

const read = async (client: ReturnType<typeof createDemoClient>, ref = WAITING) =>
  (await client.request("thread/read", { includeTurns: true, ref })).thread;

async function stop(client: ReturnType<typeof createDemoClient>, ref: string) {
  const { id, evener } = await read(client, ref);
  await client.request("turn/interrupt", {
    ref,
    threadId: id,
    clientMutationId: "stop",
    expectedInstanceId: evener.instanceId ?? "",
  } as Parameters<typeof client.request<"turn/interrupt">>[1]);
}

test.each([0, 1])("answering with option %i clears the question and plays the work to its end", async (option) => {
  const client = createDemoClient();
  expect((await read(client)).evener.askPending).toBe(true);
  await answer(client, option);
  expect(await read(client)).toMatchObject({ status: { type: "active" }, evener: { askPending: false } });

  await vi.runAllTimersAsync();
  const thread = await read(client);
  expect(thread.status.type).toBe("idle");
  const [asked, worked] = thread.turns ?? [];
  expect(worked).toMatchObject({ status: "completed" });
  expect(worked?.version).toBeGreaterThan(asked?.version ?? 0);
  expect(worked?.items?.every((item) => item.status !== "inProgress")).toBe(true);
  expect(worked?.items?.at(-1)?.type).toBe("agentMessage");
  expect(client.rejectedRequests).toEqual([]);
});

// 4s lands between steps; 5s lands while a tool call is running.
test.each([4_000, 5_000])("Stop after %i ms ends the work where it stands", async (ms) => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(ms);
  await stop(client, WAITING);
  const stopped = await read(client);
  expect(stopped.status.type).toBe("idle");
  expect(stopped.turns?.at(-1)?.status).toBe("interrupted");
  expect(stopped.turns?.at(-1)?.items?.some((item) => item.status === "inProgress")).toBe(false);

  await vi.runAllTimersAsync();
  expect(await read(client)).toEqual(stopped);
});

test("Stop settles the session that was already working", async () => {
  const client = createDemoClient();
  await stop(client, CACHING);
  const thread = await read(client, CACHING);
  expect(thread.status.type).toBe("idle");
  expect(thread.turns).toHaveLength(1);
  expect(thread.turns?.[0]?.status).toBe("interrupted");
  expect(thread.turns?.[0]?.items?.some((item) => item.status === "inProgress")).toBe(false);
});

test("Steer joins the running turn, and the work still finishes", async () => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(5_000);
  const { id, evener } = await read(client);
  await client.request("turn/steer", {
    ref: WAITING,
    threadId: id,
    clientMutationId: "steer",
    expectedInstanceId: evener.instanceId ?? "",
    input: [{ type: "text", text: "Leave the tide code alone." }],
  });
  const steered = await read(client);
  expect(steered.status.type).toBe("active");
  expect(steered.turns).toHaveLength(2);
  expect(steered.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "steer")).toBe(true);

  await vi.runAllTimersAsync();
  const done = await read(client);
  expect(done.status.type).toBe("idle");
  expect(done.turns?.at(-1)?.status).toBe("completed");
  expect(done.turns?.at(-1)?.items?.some((item) => item.status === "inProgress")).toBe(false);
  expect(done.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "steer")).toBe(true);
});

test("a surface outside the demo refuses without naming the missing method", async () => {
  const client = createDemoClient();
  const method = "evener/jobs/output";
  const refusal = await client.request(method, { ref: WAITING, jobId: "job" }).then(
    () => undefined,
    (error: Error) => error,
  );
  expect(refusal).toBeInstanceOf(Error);
  expect(refusal?.message).not.toContain(method);
});
