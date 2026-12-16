(() => {
  if (self === parent) return;
  const source = new TextDecoder().decode(Uint8Array.from(atob(document.body.dataset.source), (c) => c.charCodeAt(0)));
  const prefix =
    '<!doctype html><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="' +
    document.body.dataset.policy +
    '"><meta name="referrer" content="no-referrer">';
  // The author frame and the transient sentinel share one construction path,
  // so the sentinel exercises exactly the depth, sandbox and inherited policy
  // the author document would receive.
  const mount = (html) => {
    const child = document.createElement("iframe");
    child.title = "HTML snapshot";
    child.sandbox = "allow-scripts";
    child.referrerPolicy = "no-referrer";
    child.srcdoc = prefix + html;
    document.body.append(child);
    return child;
  };
  const showInert = (reason) => {
    document.body.dataset.inert = reason;
    const note = document.createElement("p");
    note.textContent = reason;
    const pre = document.createElement("pre");
    pre.textContent = source;
    document.body.replaceChildren(note, pre);
  };
  // Runs only as the opaque sentinel's inline script. CSP never emits a
  // connection-allowlist report, so an "enforce" verdict on the no-ICE-server
  // WebRTC probe is positive evidence that the inherited allowlist refused a
  // connection the author CSP cannot carry.
  const inspectBoundary = () =>
    new Promise((resolve) => {
      if (typeof RTCPeerConnection === "undefined" || typeof ReportingObserver === "undefined") return resolve(false);
      let settled = false;
      let pc;
      let timer;
      const finish = (report) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        observer.disconnect();
        if (pc) pc.close();
        resolve(!!(report && report.body && report.body.disposition === "enforce" && report.body.connection === "webrtc"));
      };
      const observer = new ReportingObserver(
        (reports) => {
          const report = reports.find((r) => r.type === "connection-allowlist");
          if (report) finish(report.toJSON());
        },
        { types: ["connection-allowlist"] },
      );
      observer.observe();
      timer = setTimeout(() => finish(null), 1000);
      try {
        pc = new RTCPeerConnection({ iceServers: [] });
        pc.createDataChannel("connection-allowlist-check");
        pc.createOffer()
          .then((offer) => pc.setLocalDescription(offer))
          .catch(() => finish(null));
      } catch {
        finish(null);
      }
    });
  // Snapshot markup enters a freshly mounted frame only after the trusted child
  // reports the inherited connection denial from its own opaque context, and
  // only from that frame. Silence keeps the timeout; a negative answer settles.
  const sentinelProvesBoundary = () =>
    new Promise((resolve) => {
      let sentinel;
      let timer;
      const finish = (proven) => {
        removeEventListener("message", onMessage);
        clearTimeout(timer);
        if (sentinel) sentinel.remove();
        resolve(proven);
      };
      const onMessage = (event) => {
        if (!sentinel || event.source !== sentinel.contentWindow || event.origin !== "null") return;
        if (typeof event.data === "boolean") finish(event.data);
      };
      addEventListener("message", onMessage);
      timer = setTimeout(() => finish(false), 2000);
      sentinel = mount("<script>(" + inspectBoundary + ")().then((p) => parent.postMessage(p, '*'))<" + "/script>");
    });
  // The author frame is opaque, so it posts its own extent; viewport echoes would loop.
  const trackSize = () => {
    let previous = { width: innerWidth, height: innerHeight, extent: 0, grew: false, changed: false };
    let pending = 0;
    const measure = () => {
      pending = 0;
      const rect = document.body.getBoundingClientRect();
      // Document coordinates keep the extent stable while a capped app scrolls.
      const next = Math.max(
        rect.bottom + scrollY + parseFloat(getComputedStyle(document.body).marginBottom),
        rect.top + scrollY + document.body.scrollHeight,
      );
      const resized = innerWidth === previous.width && innerHeight !== previous.height;
      // A height-only resize into a height the viewer applied answers that
      // hint; the first response may correct the size, and a later applied
      // height is feedback once that correction is made.
      const applied = resized && Math.abs(innerHeight - previous.extent) < 1;
      // A height-only resize is feedback when it shrinks the extent or repeats
      // the viewport delta; a mutation counts only after a growth the viewer applied.
      const echo = resized &&
        ((applied && previous.grew) ||
          (!previous.changed || previous.grew) &&
            (next < previous.extent || Math.abs(next - previous.extent - innerHeight + previous.height) < 1));
      // No in-flow content means no measurable flow; keep the initial size.
      const posted =
        Math.max(rect.height, document.body.scrollHeight) > 0 && !echo && Math.abs(next - previous.extent) >= 1;
      if (posted) parent.postMessage({ type: "snapshot-size", height: next }, "*");
      // An applied height gets at most one growth correction. Content changes
      // keep the guard until that height is applied, and the applied resize
      // ends it so a later independent resize still reports.
      const grew = posted
        ? applied && next > previous.extent
        : !resized && previous.grew && innerWidth === previous.width;
      previous = { width: innerWidth, height: innerHeight, extent: next, grew, changed: false };
    };
    const schedule = () => { pending ||= requestAnimationFrame(measure); };
    const content = () => {
      previous.changed = true;
      schedule();
    };
    new ResizeObserver(schedule).observe(document.documentElement);
    addEventListener("resize", schedule);
    const mutationOptions = { childList: true, subtree: true, characterData: true, attributes: true };
    new MutationObserver(content).observe(document.documentElement, mutationOptions);
    // Late resource loads change overflow without a mutation or root resize.
    document.addEventListener("load", content, true);
    // A CSS transition moves layout without a mutation, resize, or load.
    document.addEventListener("transitionend", content, true);
    document.addEventListener("transitioncancel", content, true);
    schedule();
  };
  sentinelProvesBoundary().then((proven) => {
    if (!proven)
      return showInert("This browser could not verify the document's connection restrictions, so the snapshot is shown as source.");
    const child = mount(source + "<script>(" + trackSize + ")()<" + "/script>");
    addEventListener("message", (event) => {
      if (event.source !== child.contentWindow || !event.data || event.data.type !== "snapshot-size") return;
      const height = event.data.height;
      if (!Number.isFinite(height) || height <= 0 || height > 1e6) return;
      frameElement?.style.setProperty("--snapshot-height", `${height}px`);
    });
  });
})();
