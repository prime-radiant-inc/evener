import { afterEach, expect, test, vi } from "vitest";
import { inspectFrame } from "./frame";
import { serveInspections } from "./runner";

vi.mock("./frame", () => ({ inspectFrame: vi.fn() }));
afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});
const id = "b".repeat(64);
function claim() {
  return {
    runId: "run",
    claimToken: "claim",
    snapshotRef: `html:${id}`,
    javascript: "return 1",
    viewport: { width: 390, height: 844 },
    deadlineMs: Date.now() + 15000,
  };
}
test("only executes the claim once when result delivery must be retried", async () => {
  const job = claim();
  const transport = vi
    .fn()
    .mockResolvedValueOnce(Response.json(job))
    .mockRejectedValueOnce(new TypeError())
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(new Response(null, { status: 404 }));
  vi.stubGlobal("fetch", transport);
  vi.mocked(inspectFrame).mockResolvedValue({ ok: true, value: 1 });
  const c = new AbortController();
  await serveInspections("local:s1", c.signal);
  expect(inspectFrame).toHaveBeenCalledTimes(1);
  expect(inspectFrame).toHaveBeenCalledWith(
    "local:s1",
    expect.objectContaining({ displayID: id, javascript: job.javascript, viewport: job.viewport }),
    c.signal,
  );
  expect(transport.mock.calls.map(([url]) => url)).toEqual(
    ["claim", "result", "result", "claim"].map((x) => `/api/html-debug/local%3As1/${x}`),
  );
  const bodies = transport.mock.calls.map(([, init]) => init.body as string);
  const sent = JSON.parse(bodies[1] ?? "");
  expect(sent).toEqual({
    runId: job.runId,
    claimToken: job.claimToken,
    clientId: JSON.parse(bodies[0] ?? "").clientId,
    ok: true,
    value: 1,
  });
  expect(bodies[2]).toBe(bodies[1]);
});
test("does not mount an inspection when the hub disables claims", async () => {
  const transport = vi.fn().mockResolvedValue(new Response(null, { status: 404 }));
  vi.stubGlobal("fetch", transport);
  await serveInspections("local:s1", new AbortController().signal);
  expect(transport).toHaveBeenCalledTimes(1);
  expect(inspectFrame).not.toHaveBeenCalled();
});
