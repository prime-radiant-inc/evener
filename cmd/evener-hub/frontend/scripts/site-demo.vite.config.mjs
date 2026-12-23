// Builds the website's demo: the browser workspace with a scripted hub, as a
// static bundle served from /demo/. docs-site/scripts/build-demo.mjs runs it and
// passes the output directory.
import path from "node:path";
import { fileURLToPath } from "node:url";
import { mergeConfig } from "vite";
import base from "../vite.config.ts";

const frontend = fileURLToPath(new URL("../", import.meta.url));
const page = "site-demo.html";

const config = mergeConfig(base, {
  base: "/demo/",
  build: { rollupOptions: { input: path.join(frontend, page) } },
  plugins: [
    {
      name: "site-demo-index",
      enforce: "post",
      generateBundle: {
        order: "post",
        handler(_options, bundle) {
          bundle[page].fileName = "index.html";
        },
      },
    },
  ],
});
// The placeholder belongs to the hub's embedded dist, which this build never writes.
config.plugins = config.plugins.flat().filter((plugin) => plugin?.name !== "restore-dist-placeholder");
export default config;
