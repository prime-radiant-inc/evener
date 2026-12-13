import { inspectFrame } from "./frame";

interface Claim {
  runId: string;
  claimToken: string;
  snapshotRef: string;
  javascript: string;
  viewport: { width: number; height: number };
  deadlineMs: number;
}

function pause(ms: number, signal: AbortSignal) {
  if (signal.aborted) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const done = () => {
      clearTimeout(timer);
      signal.removeEventListener("abort", done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal.addEventListener("abort", done, { once: true });
  });
}

// A page only claims work for the conversation it is displaying. Never carry a
// claim to a different session, or re-run JavaScript to retry result delivery.
export async function serveInspections(sessionRef: string, signal: AbortSignal) {
  if (typeof MessageChannel === "undefined" || !globalThis.crypto?.randomUUID || !sessionRef) return;
  if (navigator.userAgent.split(/\s+/).includes("EvenerNative/1")) return;
  const clientId = crypto.randomUUID();
  const base = `/api/html-debug/${encodeURIComponent(sessionRef)}`;
  const post = (suffix: string, body: unknown, opts: Pick<RequestInit, "signal" | "keepalive">) =>
    fetch(`${base}/${suffix}`, {
      method: "POST",
      credentials: "same-origin",
      redirect: "error",
      cache: "no-store",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      ...opts,
    });
  while (!signal.aborted) {
    try {
      const res = await post("claim", { clientId }, { signal });
      if (res.status === 204) continue;
      if ([401, 403, 404, 405, 501].includes(res.status)) return;
      if (!res.ok) {
        await pause(2000, signal);
        continue;
      }
      const task: Claim = await res.json();
      if (
        typeof task.runId !== "string" ||
        typeof task.claimToken !== "string" ||
        typeof task.snapshotRef !== "string" ||
        !/^html:[a-f0-9]{64}$/.test(task.snapshotRef) ||
        typeof task.javascript !== "string" ||
        !task.viewport ||
        !Number.isSafeInteger(task.deadlineMs)
      ) {
        await pause(2000, signal);
        continue;
      }
      const remaining = Math.min(60000, task.deadlineMs - Date.now());
      const observed =
        remaining <= 0
          ? { ok: false, reason: "timeout" }
          : await inspectFrame(
              sessionRef,
              {
                displayID: task.snapshotRef.slice(5),
                javascript: task.javascript,
                viewport: task.viewport,
                timeoutMs: remaining,
              },
              signal,
            );
      const payload = { ...observed, clientId, runId: task.runId, claimToken: task.claimToken };
      if (signal.aborted) {
        void post("result", payload, { keepalive: true }).catch(() => {});
        return;
      }
      while (!signal.aborted && Date.now() < task.deadlineMs) {
        try {
          const sent = await post("result", payload, { signal });
          if (sent.ok || (sent.status >= 400 && sent.status < 500)) break;
        } catch {
          if (signal.aborted) return;
        }
        await pause(250, signal);
      }
    } catch {
      await pause(2000, signal);
    }
  }
}
