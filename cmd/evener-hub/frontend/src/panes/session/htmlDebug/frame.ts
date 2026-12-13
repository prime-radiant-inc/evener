export interface Inspection {
  displayID: string;
  javascript: string;
  viewport: { width: number; height: number };
  timeoutMs: number;
}

export interface Observation {
  ok: boolean;
  value?: unknown;
  reason?: string;
  console?: string[];
  errors?: string[];
  truncated?: boolean;
}

// Forward only the tool evidence fields. Frame messages are observations, not credentials or commands.
function boundedObservation(data: Observation): Observation {
  const invalid = { ok: false, reason: "unserializable_result", truncated: true };
  if (typeof data?.ok !== "boolean") return invalid;
  const reasons = [
    "app_exception",
    "script_exception",
    "unserializable_result",
    "timeout",
    "cancelled",
    "interrupted",
    "snapshot_unavailable",
    "browser_unavailable",
  ];
  const observed: Observation = data.ok
    ? { ok: true }
    : { ok: false, reason: reasons.includes(data.reason ?? "") ? data.reason : "script_exception" };
  const encoder = new TextEncoder();
  if (data.ok) {
    if (data.value === undefined) return invalid;
    const wire = JSON.stringify(data.value);
    if (encoder.encode(wire).length > 32768) return invalid;
    observed.value = JSON.parse(wire);
  }
  let budget = 24 * 1024;
  for (const [key, limit] of [
    ["console", 100],
    ["errors", 50],
  ] as const) {
    const input = data[key];
    if (!Array.isArray(input)) continue;
    const kept: string[] = [];
    for (const line of input.slice(0, limit)) {
      if (typeof line !== "string") continue;
      const bytes = encoder.encode(line.slice(0, 1024));
      const take = Math.min(1024, bytes.length);
      // Stay on a codepoint boundary when trimming UTF-8.
      const text = new TextDecoder().decode(bytes.subarray(0, take), { stream: take < bytes.length });
      const cost = encoder.encode(JSON.stringify(text)).length + 1;
      if (cost > budget) break;
      budget -= cost;
      kept.push(text);
      if (text !== line) observed.truncated = true;
    }
    observed[key] = kept;
    if (kept.length !== input.length) observed.truncated = true;
  }
  if (data.truncated) observed.truncated = true;
  return observed;
}

// Only the trusted viewer receives this port. A visible app has no channel to this runner.
export function inspectFrame(sessionRef: string, inspection: Inspection, signal: AbortSignal): Promise<Observation> {
  const { displayID, viewport, timeoutMs } = inspection;
  if (
    !/^[0-9a-f]{64}$/.test(displayID) ||
    ![viewport.width, viewport.height].every((n) => Number.isInteger(n) && n > 0 && n <= 4000) ||
    !Number.isInteger(timeoutMs) ||
    timeoutMs < 1 ||
    timeoutMs > 60000
  )
    return Promise.resolve({ ok: false, reason: "invalid_input" });
  if (signal.aborted) return Promise.resolve({ ok: false, reason: "cancelled" });
  return new Promise((resolve) => {
    const frame = document.createElement("iframe");
    frame.title = "HTML snapshot inspection";
    frame.setAttribute("aria-hidden", "true");
    frame.tabIndex = -1;
    frame.inert = true;
    frame.referrerPolicy = "no-referrer";
    Object.assign(frame.style, {
      position: "fixed",
      left: "0",
      top: "0",
      transform: "translateX(-110%)",
      visibility: "hidden",
      pointerEvents: "none",
      border: "0",
      width: `${viewport.width}px`,
      height: `${viewport.height}px`,
    });
    const channel = new MessageChannel();
    let settled = false;
    function finish(result: Observation) {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      signal.removeEventListener("abort", cancel);
      frame.onload = null;
      frame.onerror = null;
      channel.port1.close();
      channel.port2.close();
      frame.remove();
      resolve(result);
    }
    const cancel = () => finish({ ok: false, reason: "cancelled" });
    const timer = setTimeout(() => finish({ ok: false, reason: "timeout" }), timeoutMs);
    signal.addEventListener("abort", cancel, { once: true });
    channel.port1.onmessage = ({ data }) => {
      try {
        finish(boundedObservation(data));
      } catch {
        finish({ ok: false, reason: "unserializable_result" });
      }
    };
    channel.port1.onmessageerror = () => finish({ ok: false, reason: "unserializable_result" });
    frame.onerror = () => finish({ ok: false, reason: "snapshot_unavailable" });
    frame.onload = () => {
      frame.onload = null;
      try {
        frame.contentWindow?.postMessage(
          { type: "evener:html-debug", javascript: inspection.javascript },
          location.origin,
          [channel.port2],
        );
      } catch {
        finish({ ok: false, reason: "snapshot_unavailable" });
      }
    };
    frame.src = `/api/html-displays/${encodeURIComponent(sessionRef)}/${displayID}?viewer=1#debug`;
    document.body.append(frame);
  });
}
