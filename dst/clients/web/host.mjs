// The web client host: the real page bundle evaluated once per page load inside a virtual browser.
//   node host.mjs [--dist <dir>]

import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { openBundle } from "../lib/dist.mjs";
import { serve, World } from "../lib/host.mjs";
import * as events from "../lib/events.mjs";
import { installBrowser } from "../lib/realm.mjs";
import { act } from "./act.mjs";
import { PAGES, screen } from "./screen.mjs";
import { view } from "./view.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));

export function createWebWorld(dist = process.env.DST_WEB_DIST ?? path.join(here, "dist")) {
  const { meta, code } = openBundle(here, dist);
  const ports = new Set(meta.ports);
  const isPort = (classes) => classes.split(" ").some((c) => ports.has(c));
  // The page's global names are parameters, so one compiled function gives every page load its own module state.
  const page = vm.compileFunction(`"use strict";\n${code}`, meta.free, { filename: "app.js" });
  const own = [here, path.join(here, "../lib")].flatMap((dir) => fs.readdirSync(dir).filter((f) => f.endsWith(".mjs")).sort().map((f) => path.join(dir, f)));
  const sum = createHash("sha256").update(JSON.stringify([code, meta.html, meta.free, meta.ports]));
  for (const file of own) sum.update(`\n${path.basename(file)}\n`).update(fs.readFileSync(file));
  const kind = {
    name: "web",
    code: sum.digest("hex"),
    capabilities: ["act", "view", "survey", "crash-after-tasks", "storage-slow", "shared-profile"],
    pages: PAGES,
    start(realm, { url, token, options = {} }) {
      const window = installBrowser(realm, { url: options.path ? new URL(options.path, url).href : url, token, options, html: meta.html, isPort });
      const { document } = window;
      document.readyState = "interactive";
      realm.task(() => {
        page.apply(
          undefined,
          meta.free.map((name) => window[name]),
        );
      });
      realm.task(() => {
        document.dispatchEvent(new events.Event("DOMContentLoaded", { bubbles: true }));
        document.readyState = "complete";
        window.dispatchEvent(new events.Event("load"));
      });
    },
    close(realm) {
      const { window } = realm;
      window.document._visibility = "hidden";
      window.document.dispatchEvent(new events.Event("visibilitychange", { bubbles: true }));
      window.dispatchEvent(new events.PageTransitionEvent("pagehide", { persisted: false }));
      window.dispatchEvent(new events.Event("beforeunload", { cancelable: true }));
    },
    visibility(realm, state) {
      const { window } = realm;
      const { document, navigator } = window;
      const show = (hidden) => {
        if (document.hidden === hidden) return;
        document._visibility = hidden ? "hidden" : "visible";
        realm.focused = !hidden;
        realm.task(() => {
          if (hidden) window.dispatchEvent(new events.Event("blur"));
          document.dispatchEvent(new events.Event("visibilitychange", { bubbles: true }));
          if (!hidden) window.dispatchEvent(new events.Event("focus"));
        });
      };
      const thaw = () => {
        if (!realm.frozen) return;
        realm.frozen = false;
        realm.task(() => document.dispatchEvent(new events.Event("resume")));
      };
      switch (state) {
        case "visible":
          thaw();
          show(false);
          return;
        case "hidden":
          thaw();
          show(true);
          return;
        case "frozen":
          if (realm.frozen) return;
          show(true);
          return () => {
            realm.frozen = true;
          };
        case "offline":
        case "online":
          if (navigator.onLine === (state === "online")) return;
          navigator.onLine = state === "online";
          realm.task(() => window.dispatchEvent(new events.Event(state)));
          return;
        default:
          throw new Error(`unknown visibility state ${state}`);
      }
    },
    act,
    screen,
    view,
  };
  return new World(kind);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const at = process.argv.indexOf("--dist");
  serve(createWebWorld(at > 0 ? path.resolve(process.argv[at + 1]) : undefined));
}
