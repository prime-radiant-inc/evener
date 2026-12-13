(() => {
  if (self === parent) return;
  const source = new TextDecoder().decode(Uint8Array.from(atob(document.body.dataset.source), (c) => c.charCodeAt(0)));
  const child = document.createElement("iframe");
  child.title = "HTML snapshot";
  child.sandbox = "allow-scripts";
  child.referrerPolicy = "no-referrer";
  const debugMode = location.hash === "#debug";
  // Serialized only into the opaque child and only for a fresh debug instance.
  function setup() {
    const logs = [],
      errors = [];
    let truncated = false;
    function record(list, text) {
      if (list.length >= 16) {
        truncated = true;
        return;
      }
      list.push(text.slice(0, 256));
      if (text.length > 256) truncated = true;
    }
    for (const level of ["log", "info", "warn", "error", "debug"]) {
      const original = console[level].bind(console);
      console[level] = (...args) => {
        record(logs, args.map(String).join(" "));
        original(...args);
      };
    }
    addEventListener("error", (e) => record(errors, String(e.message)));
    addEventListener("unhandledrejection", (e) => record(errors, String(e.reason)));
    async function waitFor(predicate) {
      for (;;) {
        const result = await predicate();
        if (result) return result;
        await new Promise((r) => setTimeout(r, 25));
      }
    }
    addEventListener("message", function receive(e) {
      if (e.source !== parent || !e.ports[0] || typeof e.data !== "string") return;
      removeEventListener("message", receive);
      e.stopImmediatePropagation();
      const port = e.ports[0];
      function send(result) {
        port.postMessage(JSON.stringify({ ...result, console: logs, errors, truncated }));
        port.close();
      }
      if (errors.length) {
        send({ ok: false, reason: "app_exception" });
        return;
      }
      const script = document.createElement("script");
      // The function is compiled only by the opaque child as inline script.
      let run;
      const take = (e) => {
        run = e.detail;
      };
      addEventListener("evener-debug-function", take, { once: true });
      script.textContent =
        "dispatchEvent(new CustomEvent('evener-debug-function',{detail:async function(debug){\n" + e.data + "\n}}))";
      document.documentElement.append(script);
      script.remove();
      removeEventListener("evener-debug-function", take);
      Promise.resolve()
        .then(() => run({ waitFor }))
        .then(
          (value) => {
            try {
              const json = JSON.stringify(value);
              if (!json || new TextEncoder().encode(json).length > 16384) throw Error();
              send({ ok: true, value: JSON.parse(json) });
            } catch {
              send({ ok: false, reason: "unserializable_result" });
            }
          },
          () => send({ ok: false, reason: "script_exception" }),
        );
    });
  }
  const prefix =
    '<!doctype html><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="' +
    document.body.dataset.policy +
    '"><meta name="referrer" content="no-referrer">';
  child.srcdoc = prefix + (debugMode ? "<script>(" + setup.toString() + ")()<\/script>" : "") + source;
  const loaded = new Promise((resolve) => child.addEventListener("load", resolve, { once: true }));
  document.body.append(child);
  if (debugMode)
    addEventListener("message", function receive(e) {
      if (
        e.source !== parent ||
        e.origin !== location.origin ||
        e.data?.type !== "evener:html-debug" ||
        typeof e.data.javascript !== "string" ||
        !e.ports[0]
      )
        return;
      removeEventListener("message", receive);
      const client = e.ports[0],
        run = new MessageChannel();
      run.port1.onmessage = ({ data }) => {
        run.port1.close();
        let result = { ok: false, reason: "unserializable_result" };
        if (typeof data === "string" && data.length <= 32768) {
          try {
            const v = JSON.parse(data);
            if (
              v.ok === true ||
              (v.ok === false && ["script_exception", "app_exception", "unserializable_result"].includes(v.reason))
            ) {
              const lines = (a) =>
                Array.isArray(a)
                  ? a
                      .slice(0, 16)
                      .filter((v) => typeof v === "string")
                      .map((v) => v.slice(0, 256))
                  : [];
              result = {
                ...(v.ok ? { ok: true, value: v.value } : { ok: false, reason: v.reason }),
                console: lines(v.console),
                errors: lines(v.errors),
                truncated: v.truncated === true,
              };
            }
          } catch {}
        }
        client.postMessage(result);
        client.close();
      };
      loaded.then(() => child.contentWindow.postMessage(e.data.javascript, "*", [run.port2]));
    });
})();
