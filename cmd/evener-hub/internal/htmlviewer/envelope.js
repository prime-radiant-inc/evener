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
    let width = innerWidth, height = innerHeight, extent = 0, pending, fresh, corrected;
    const measure = () => {
      const rect = document.body.getBoundingClientRect();
      // Document coordinates keep the extent stable while a capped app scrolls.
      const next = Math.max(
        rect.bottom + scrollY + parseFloat(getComputedStyle(document.body).marginBottom),
        rect.top + scrollY + document.body.scrollHeight,
      );
      // One height-only correction is allowed until a width change or stable post; after it only a shrink from the applied size is feedback, as is any CSS-only shrink or follow.
      const echo = innerWidth === width && innerHeight !== height && (!fresh ? next < extent || Math.abs(next - extent - innerHeight + height) < 1 : corrected && next < extent && Math.abs(extent - innerHeight) < 1);
      // No in-flow content means no measurable flow; keep the initial size.
      const posted = Math.max(rect.height, document.body.scrollHeight) > 0 && !echo && Math.abs(next - extent) >= 1;
      if (posted) parent.postMessage({ type: "snapshot-size", height: next }, "*");
      corrected = posted ? innerWidth === width && innerHeight !== height : corrected && innerWidth === width;
      width = innerWidth, height = innerHeight, extent = next, fresh = false;
    };
    const schedule = () => (pending ||= requestAnimationFrame(() => { pending = 0; measure(); }));
    const content = () => { fresh = true; schedule(); };
    new ResizeObserver(schedule).observe(document.documentElement);
    addEventListener("resize", schedule);
    new MutationObserver(content).observe(document.documentElement, {
      childList: true,
      subtree: true,
      characterData: true,
      attributes: true,
    });
    // Late resource loads change overflow without a mutation or root resize.
    document.addEventListener("load", content, true);
    schedule();
  };
  // Only a positive finite hint from the mounted author frame applies.
  const adoptSize = (child) => {
    addEventListener("message", (event) => {
      if (event.source !== child.contentWindow || !event.data || event.data.type !== "snapshot-size") return;
      const height = event.data.height;
      if (!Number.isFinite(height) || height <= 0 || height > 1e6) return;
      frameElement?.style.setProperty("--snapshot-height", `${height}px`);
    });
  };
  sentinelProvesBoundary().then((proven) => {
    if (!proven)
      return showInert("This browser could not verify the document's connection restrictions, so the snapshot is shown as source.");
    adoptSize(mount(source + "<script>(" + trackSize + ")()<" + "/script>"));
  });
})();
