import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { createDemoClient, WAITING } from "./world";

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

const read = async (client: ReturnType<typeof createDemoClient>) =>
  (await client.request("thread/read", { includeTurns: true, ref: WAITING })).thread;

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

test("Stop ends the work where it stands", async () => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(4_000);
  await client.request("turn/interrupt", {
    ref: WAITING,
    threadId: "ferry-times",
    clientMutationId: "stop",
    expectedInstanceId: "instance-ferry-times",
  } as Parameters<typeof client.request<"turn/interrupt">>[1]);
  const stopped = await read(client);
  expect(stopped.status.type).toBe("idle");
  expect(stopped.turns?.at(-1)?.status).toBe("interrupted");

  await vi.runAllTimersAsync();
  expect(await read(client)).toEqual(stopped);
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
