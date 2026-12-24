// The Expo client host: the real app bundle evaluated once per launch on a headless Android phone.
//   node host.mjs [--dist <dir>]

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { serve, World } from "../lib/host.mjs";
import { installBrowser } from "../lib/realm.mjs";
import { act } from "./act.mjs";
import { Device, Disk, runtimeScheduler } from "./device.mjs";
import { PAGES, screen } from "./survey.mjs";
import { view } from "./view.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));

// The globals React Native has. What only a browser has stays undefined for the app, as on a phone.
const GLOBALS = (
  "Date Math performance setTimeout setInterval clearTimeout clearInterval requestAnimationFrame cancelAnimationFrame requestIdleCallback cancelIdleCallback " +
  "queueMicrotask Request Response Headers fetch Blob File FormData FileReader URL AbortSignal WeakRef FinalizationRegistry structuredClone console"
).split(" ");
const PAGE = { head: "", body: "" };
const HUB_ID = "hub-1";

// A phone already paired with the hub, as FirstRunScreen's own save leaves it, reopening on that hub.
function pair(disk, url, token) {
  if (disk.secure.has("evener.hubs")) return;
  const { origin } = new URL(url);
  disk.secure.set("evener.hubs", JSON.stringify([HUB_ID]));
  disk.secure.set(`evener.hub.${HUB_ID}`, JSON.stringify({ id: HUB_ID, name: "Hub", origin, token: token ?? "" }));
  disk.keyValues.set("evener.last-location", JSON.stringify({ hubId: HUB_ID }));
}

export function createExpoWorld(dist = process.env.DST_EXPO_DIST ?? path.join(here, "dist")) {
  const meta = JSON.parse(fs.readFileSync(path.join(dist, "app.json"), "utf8"));
  const code = fs.readFileSync(path.join(dist, "app.js"), "utf8");
  const app = vm.compileFunction(`"use strict";\n${code}`, meta.free, { filename: "app.js" });
  const kind = {
    name: "expo",
    capabilities: ["act", "view", "survey", "crash-after-tasks", "crash-after-steps"],
    pages: PAGES,
    start(realm, { url, token, options = {} }) {
      const { profile } = realm;
      if (profile.clients.size > 1) throw new Error(`a phone runs one app at a time: profile ${profile.name} is in use`);
      const disk = (profile.disk ??= new Disk(profile));
      disk.release();
      if (options.paired !== false) pair(disk, url, token);
      const device = new Device(realm, disk, options);
      realm.device = device;
      const page = installBrowser(realm, { url, token: undefined, options: { width: device.window.width, height: device.window.height }, html: PAGE, isPort: () => false });
      const global = {};
      for (const name of GLOBALS) global[name] = page[name];
      Object.assign(global, {
        WebSocket: headerSocket(page.WebSocket),
        navigator: { product: "ReactNative" },
        setImmediate: (fn, ...args) => (page.queueMicrotask(() => fn(...args)), 0),
        nativeRuntimeScheduler: runtimeScheduler(realm),
        reportError: (error) => realm.reportError(error),
        process: { env: {} },
        // React Navigation writes this one through globalThis and reads it by its bare name.
        REACT_NAVIGATION_DEVTOOLS: new WeakMap(),
        __device: device,
      });
      for (const alias of ["window", "self", "global", "globalThis"]) global[alias] = global;
      realm.task(() => {
        app.apply(
          undefined,
          meta.free.map((name) => global[name]),
        );
      });
    },
    close(realm) {
      background(realm);
    },
    visibility(realm, state) {
      switch (state) {
        case "visible":
          if (!realm.frozen && !realm.timersHeld) return;
          realm.frozen = false;
          realm.timersHeld = false;
          realm.window.document._visibility = "visible";
          realm.task(() => realm.device.setAppState("active"));
          return;
        case "hidden":
        case "frozen":
          realm.task(() => background(realm));
          return () => {
            realm.frozen = state === "frozen";
          };
        // The app asks for no network state: it learns from its socket.
        case "offline":
        case "online":
          return;
        default:
          throw new Error(`unknown visibility state ${state}`);
      }
    },
    act,
    view,
    screen,
  };
  return new World(kind);
}

// Android stops an app's JavaScript timers and frames while it is in the background; its sockets still deliver.
function background(realm) {
  realm.window.document._visibility = "hidden";
  realm.device.setAppState("background");
  realm.timersHeld = true;
}

// React Native's WebSocket takes the upgrade headers a browser cannot set; the hub's token travels in them.
function headerSocket(Socket) {
  return class WebSocket extends Socket {
    constructor(url, protocols, { headers = {} } = {}) {
      super(url, protocols ?? undefined, headers);
    }
  };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const at = process.argv.indexOf("--dist");
  serve(createExpoWorld(at > 0 ? path.resolve(process.argv[at + 1]) : undefined));
}
